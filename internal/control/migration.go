package control

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	bolt "go.etcd.io/bbolt"
)

const migrationChunkSize = 256 << 10
const maxMigrationBytes int64 = 10 << 30

var migrationFilesMu sync.Mutex

func migrationRecords(tx *bolt.Tx) ([]Migration, error) {
	if tx.Bucket([]byte(migrationsBucket)) == nil {
		return nil, nil
	}
	return all[Migration](tx, migrationsBucket)
}

// 失败但结果不明时继续锁定，禁止源端重启与目标形成双写。
func workloadLocked(tx *bolt.Tx, workloadID string) error {
	if tx.Bucket([]byte("backupActive")).Get([]byte(workloadID)) != nil {
		return conflict("workload backup or restore still in progress")
	}
	records, err := migrationRecords(tx)
	if err != nil {
		return err
	}
	for _, m := range records {
		if m.WorkloadID == workloadID && m.State != MigrationCompleted {
			return conflict("workload migration requires completion or reconciliation")
		}
	}
	return nil
}

// 目标预留纳入所有容量计算；切换事务将它替换为正式分配。
func allocatedWorkloads(tx *bolt.Tx) ([]Workload, error) {
	workloads, err := all[Workload](tx, "workloads")
	if err != nil {
		return nil, err
	}
	records, err := migrationRecords(tx)
	if err != nil {
		return nil, err
	}
	for _, m := range records {
		if m.State != MigrationCompleted && m.State != MigrationCutover {
			w, err := get[Workload](tx, "workloads", m.WorkloadID)
			if err != nil {
				return nil, err
			}
			if w.NodeID == m.TargetNodeID {
				continue
			}
			reservation := m.Target
			reservation.ID = "migration:" + m.ID
			workloads = append(workloads, reservation)
		}
	}
	return workloads, nil
}

// maxActiveMigrations 限制同时推进的迁移数，控制集群导出与传输负载。
const maxActiveMigrations = 2

// migrationCapacity 只统计仍在推进的迁移。等待人工处理的失败记录继续由
// workloadLocked 锁定所属实例，但不占用集群名额，避免少量失败阻塞全部迁移。
func migrationCapacity(records []Migration) error {
	active := 0
	for _, m := range records {
		if m.State != MigrationCompleted && m.State != MigrationFailedRequiresReconciliation {
			active++
		}
	}
	if active >= maxActiveMigrations {
		return &apiError{429, fmt.Sprintf("at most %d migrations may be active", maxActiveMigrations)}
	}
	return nil
}

func (s *Service) StartMigration(r MigrationRequest) (Migration, error) {
	if err := validateMigrationRequest(r); err != nil {
		return Migration{}, err
	}
	var result Migration
	err := s.store.db.Update(func(tx *bolt.Tx) error {
		if err := ensureExtensionBuckets(tx); err != nil {
			return err
		}
		records, err := migrationRecords(tx)
		if err != nil {
			return err
		}
		for _, m := range records {
			if m.RequestID == r.RequestID {
				if m.WorkloadID != r.WorkloadID || m.SourceNodeID != r.SourceNodeID || m.TargetNodeID != r.TargetNodeID || m.Revision != r.Revision {
					return conflict("migration requestId already used")
				}
				result = m
				return nil
			}
		}
		if err := migrationCapacity(records); err != nil {
			return err
		}
		if err := workloadLocked(tx, r.WorkloadID); err != nil {
			return err
		}
		w, err := get[Workload](tx, "workloads", r.WorkloadID)
		if err != nil {
			return err
		}
		if w.NodeID != r.SourceNodeID || w.Revision != r.Revision || w.DesiredState == "deleted" || w.ObservedRevision != w.Revision || w.ObservedState != w.DesiredState {
			return conflict("workload is not ready for migration")
		}
		// 历史实例可能只有 tag。目标必须重新创建容器，在预留资源和停源之前拒绝。
		if !imageName.MatchString(w.Spec.Image) {
			return conflict("migration requires an image pinned by SHA-256 digest")
		}
		sourceNode, err := get[Node](tx, "nodes", w.NodeID)
		if err != nil {
			return err
		}
		targetNode, err := get[Node](tx, "nodes", r.TargetNodeID)
		if err != nil {
			return err
		}
		if sourceNode.EngineID == "" || targetNode.EngineID == "" || sourceNode.EngineID == targetNode.EngineID {
			return conflict("migration requires distinct registered Docker engines")
		}
		for _, n := range []Node{sourceNode, targetNode} {
			if !n.Enabled || !n.Ready || !n.MigrationSupported || s.now().Sub(n.LastSeen) > heartbeatTTL {
				return conflict("migration requires two online migration-capable nodes")
			}
		}
		spec := w.Spec
		spec.NodeID, spec.ClusterID = r.TargetNodeID, ""
		spec.CPUMillis, spec.MemoryMiB = w.resources().CPUMillis, w.resources().MemoryMiB
		node, ports, err := s.schedule(tx, spec)
		if err != nil {
			return err
		}
		target := w
		target.NodeID, target.PublicHost = node.ID, node.PublicHost
		// 只重新解析目标端口，Resources 继续表达已购买的升级额度。
		target.Spec.assignPorts(ports)
		target.Revision, target.ObservedRevision, target.ObservedState = w.Revision+2, 0, "pending"
		target.Error = ""
		stamp := s.now().UTC()
		result = Migration{ID: randomID(), WorkloadID: w.ID, SourceNodeID: w.NodeID, TargetNodeID: node.ID, Revision: w.Revision, RequestID: r.RequestID,
			State: MigrationSourceStopping, Version: 1, CreatedAt: stamp, UpdatedAt: stamp, SourceRetained: true, Source: w, Target: target}
		w.DesiredState, w.Revision, w.Error = "stopped", w.Revision+1, ""
		if err := put(tx, "workloads", w.ID, w); err != nil {
			return err
		}
		return put(tx, migrationsBucket, result.ID, result)
	})
	return result, err
}

func (s *Service) MigrationAssignments(nodeID string) ([]Migration, error) {
	s.cleanupMigrationArchives()
	result := []Migration{}
	err := s.store.db.Update(func(tx *bolt.Tx) error {
		records, err := migrationRecords(tx)
		if err != nil {
			return err
		}
		for _, m := range records {
			if m.State != MigrationSourceStopping && m.State != MigrationExporting && m.State != MigrationImporting {
				continue
			}
			w, err := get[Workload](tx, "workloads", m.WorkloadID)
			if err != nil {
				return err
			}
			if m.State == MigrationSourceStopping && w.NodeID == m.SourceNodeID && w.DesiredState == "stopped" && w.ObservedRevision == w.Revision && w.ObservedState == "stopped" {
				m.State, m.Source, m.UpdatedAt = MigrationExporting, w, s.now().UTC()
				m.Version++
				if err := put(tx, migrationsBucket, m.ID, m); err != nil {
					return err
				}
			}
			if (m.State == MigrationExporting && nodeID == m.SourceNodeID) || (m.State == MigrationImporting && nodeID == m.TargetNodeID) {
				result = append(result, m)
			}
		}
		return nil
	})
	return result, err
}

func (s *Service) WorkloadMigrations(id string) ([]Migration, error) {
	result := []Migration{}
	err := s.store.db.View(func(tx *bolt.Tx) error {
		records, err := migrationRecords(tx)
		if err != nil {
			return err
		}
		for _, m := range records {
			if m.WorkloadID == id {
				result = append(result, m)
			}
		}
		return nil
	})
	return result, err
}

func (s *Service) RetryMigration(id string) (Migration, error) {
	var m Migration
	err := s.store.db.Update(func(tx *bolt.Tx) error {
		var err error
		m, err = get[Migration](tx, migrationsBucket, id)
		if err != nil {
			return err
		}
		if m.State != MigrationFailedRequiresReconciliation {
			return conflict("only a failed migration can be retried")
		}
		records, err := migrationRecords(tx)
		if err != nil {
			return err
		}
		// 重试使失败记录重新进入推进状态，必须与新建迁移共享同一名额。
		if err := migrationCapacity(records); err != nil {
			return err
		}
		w, err := get[Workload](tx, "workloads", m.WorkloadID)
		if err != nil {
			return err
		}
		switch {
		case w.NodeID == m.TargetNodeID:
			m.State = MigrationCutover
		case m.ArchiveSize > 0:
			m.State = MigrationImporting
		case m.Source.Revision == m.Revision:
			// 源快照仍是迁移前的修订，必须等停机确认后再分派导出。
			m.State = MigrationSourceStopping
		default:
			m.State = MigrationExporting
		}
		m.Error = ""
		m.Version++
		m.UpdatedAt = s.now().UTC()
		return put(tx, migrationsBucket, id, m)
	})
	return m, err
}

func (s *Service) migrationArchive(id string) string {
	return filepath.Join(filepath.Dir(s.store.db.Path()), "migration-data", id+".tar")
}

type MigrationChunk struct {
	Offset int64  `json:"offset"`
	Data   []byte `json:"data"`
	Size   int64  `json:"size"`
}

func (s *Service) PutMigrationChunk(id, nodeID string, c MigrationChunk) error {
	migrationFilesMu.Lock()
	defer migrationFilesMu.Unlock()
	m, err := s.Migration(id)
	if err != nil {
		return err
	}
	if m.SourceNodeID != nodeID {
		return errNotFound
	}
	if m.State != MigrationExporting {
		return conflict("migration is not exporting")
	}
	return writeArchiveChunk(s.migrationArchive(id), c)
}

func writeArchiveChunk(name string, c MigrationChunk) error {
	if c.Offset < 0 || len(c.Data) == 0 || len(c.Data) > migrationChunkSize || c.Offset > maxMigrationBytes-int64(len(c.Data)) {
		return invalid("invalid migration chunk")
	}
	if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
		return err
	}
	f, err := os.OpenFile(name, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if info.Size() < c.Offset {
		return conflict("archive offset mismatch")
	}
	// ENOSPC 可能只落下一段前缀；重放验证重叠字节后补写，同步完整重复块。
	if overlap := min(info.Size()-c.Offset, int64(len(c.Data))); overlap > 0 {
		old := make([]byte, overlap)
		if _, err := f.ReadAt(old, c.Offset); err != nil {
			return err
		}
		if !bytes.Equal(old, c.Data[:overlap]) {
			return conflict("archive chunk conflicts with stored bytes")
		}
	}
	if _, err = f.WriteAt(c.Data, c.Offset); err != nil {
		return err
	}
	return f.Sync()
}

func (s *Service) GetMigrationChunk(id, nodeID string, offset int64) (MigrationChunk, error) {
	m, err := s.Migration(id)
	if err != nil {
		return MigrationChunk{}, err
	}
	if m.TargetNodeID != nodeID {
		return MigrationChunk{}, errNotFound
	}
	if m.State != MigrationImporting || offset < 0 || offset >= m.ArchiveSize {
		return MigrationChunk{}, conflict("invalid migration download")
	}
	return readArchiveChunk(s.migrationArchive(id), offset, m.ArchiveSize)
}

func readArchiveChunk(name string, offset, size int64) (MigrationChunk, error) {
	f, err := os.Open(name)
	if err != nil {
		return MigrationChunk{}, err
	}
	defer f.Close()
	b := make([]byte, min(int64(migrationChunkSize), size-offset))
	n, err := f.ReadAt(b, offset)
	if err != nil && err != io.EOF {
		return MigrationChunk{}, err
	}
	return MigrationChunk{Offset: offset, Data: b[:n], Size: size}, nil
}

// 源节点必须先移除停机容器并保留卷，再提交归档摘要；目标完成恢复后才允许切换。
func (s *Service) CompleteMigrationStep(id, nodeID string, size int64, checksum string) (Migration, error) {
	migrationFilesMu.Lock()
	defer migrationFilesMu.Unlock()
	m, err := s.Migration(id)
	if err != nil {
		return m, err
	}
	source := nodeID == m.SourceNodeID
	if !source && nodeID != m.TargetNodeID {
		return m, errNotFound
	}
	if source && m.ArchiveSize > 0 && size == m.ArchiveSize && checksum == m.SHA256 {
		return m, nil
	}
	if !source && (m.State == MigrationCutover || m.State == MigrationCompleted) && size == m.ArchiveSize && checksum == m.SHA256 {
		return m, nil
	}
	if source {
		if m.State != MigrationExporting || size < 1024 || size > maxMigrationBytes || len(checksum) != 64 {
			return m, conflict("invalid archive completion")
		}
		if e := verifyArchiveFile(s.migrationArchive(id), size, checksum); e != nil {
			return m, e
		}
	} else if m.State != MigrationImporting || checksum != m.SHA256 || size != m.ArchiveSize {
		return m, conflict("target has not verified the archive")
	}
	err = s.store.db.Update(func(tx *bolt.Tx) error {
		current, e := get[Migration](tx, migrationsBucket, id)
		if e != nil {
			return e
		}
		if current.Version != m.Version {
			return conflict("migration changed")
		}
		if source {
			m.State, m.ArchiveSize, m.SHA256 = MigrationImporting, size, checksum
		} else {
			w, e := get[Workload](tx, "workloads", m.WorkloadID)
			if e != nil {
				return e
			}
			if w.NodeID != m.SourceNodeID || w.Revision != m.Source.Revision || w.DesiredState != "stopped" {
				return conflict("source changed before cutover")
			}
			// 传输期间管理员可能修改目标节点域名，切换时以节点的最新配置为准。
			target, e := get[Node](tx, "nodes", m.TargetNodeID)
			if e != nil {
				return e
			}
			m.Target.PublicHost = target.PublicHost
			if e = put(tx, "workloads", w.ID, m.Target); e != nil {
				return e
			}
			m.State = MigrationCutover
		}
		m.Version++
		m.UpdatedAt = s.now().UTC()
		return put(tx, migrationsBucket, m.ID, m)
	})
	return m, err
}

func verifyArchiveFile(name string, size int64, checksum string) error {
	f, err := os.OpenFile(name, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		return errors.Join(err, f.Close())
	}
	hash := sha256.New()
	n, err := io.Copy(hash, io.LimitReader(f, size))
	if err != nil {
		return errors.Join(err, f.Close())
	}
	if info.Size() < size || n != size || hex.EncodeToString(hash.Sum(nil)) != checksum {
		return errors.Join(conflict("archive checksum mismatch"), f.Close())
	}
	if info.Size() > size {
		// 仅在节点回执摘要匹配后截去重试残留，避免保留旧归档尾部。
		if err = f.Truncate(size); err != nil {
			return errors.Join(err, f.Close())
		}
		if err = f.Sync(); err != nil {
			return errors.Join(err, f.Close())
		}
	}
	if err = f.Close(); err != nil {
		return err
	}
	// 先持久化目录项再提交可恢复的记录，避免断电后指向丢失的文件。
	if runtime.GOOS != "windows" {
		dir := filepath.Dir(name)
		for _, path := range []string{dir, filepath.Dir(dir)} {
			parent, err := os.Open(path)
			if err != nil {
				return err
			}
			if err = errors.Join(parent.Sync(), parent.Close()); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Service) FailMigration(id, nodeID, message string) error {
	return s.store.db.Update(func(tx *bolt.Tx) error {
		m, err := get[Migration](tx, migrationsBucket, id)
		if err != nil {
			return err
		}
		if !((m.SourceNodeID == nodeID && m.State == MigrationExporting) || (m.TargetNodeID == nodeID && m.State == MigrationImporting)) {
			return conflict("migration phase changed")
		}
		if len(message) > 2000 {
			message = message[:2000]
		}
		m.State, m.Error, m.UpdatedAt = MigrationFailedRequiresReconciliation, message, s.now().UTC()
		m.Version++
		return put(tx, migrationsBucket, id, m)
	})
}

func completeMigrationReport(tx *bolt.Tx, w Workload) error {
	records, err := migrationRecords(tx)
	if err != nil {
		return err
	}
	for _, m := range records {
		if m.WorkloadID != w.ID || w.ObservedRevision != w.Revision {
			continue
		}
		stopping := m.State == MigrationSourceStopping && w.NodeID == m.SourceNodeID
		cutover := (m.State == MigrationCutover || m.State == MigrationFailedRequiresReconciliation) && w.NodeID == m.TargetNodeID
		switch {
		case (stopping || cutover) && w.ObservedState == "error":
			m.State, m.Error = MigrationFailedRequiresReconciliation, w.Error
		case cutover && w.ObservedState == w.DesiredState:
			m.State, m.Error = MigrationCompleted, ""
		default:
			continue
		}
		m.UpdatedAt = w.ObservedAt
		m.Version++
		if err := put(tx, migrationsBucket, m.ID, m); err != nil {
			return err
		}
	}
	return nil
}

// 只清理已完成任务的主控中转归档，源节点数据卷始终保留。
func (s *Service) cleanupMigrationArchives() {
	s.archiveCleanupMu.Lock()
	defer s.archiveCleanupMu.Unlock()
	if s.now().Before(s.nextArchiveCleanup) {
		return
	}
	s.nextArchiveCleanup = s.now().Add(time.Minute)
	migrationFilesMu.Lock()
	defer migrationFilesMu.Unlock()
	entries, err := os.ReadDir(filepath.Dir(s.migrationArchive("")))
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		slog.Warn("migration archive cleanup failed", "error", err)
		return
	}
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".tar") {
			continue
		}
		id := strings.TrimSuffix(entry.Name(), ".tar")
		m, err := s.Migration(id)
		if err != nil || m.State != MigrationCompleted {
			continue
		}
		if err = os.Remove(s.migrationArchive(id)); err != nil && !errors.Is(err, os.ErrNotExist) {
			slog.Warn("migration archive cleanup failed", "migration", id, "error", err)
		}
	}
}
