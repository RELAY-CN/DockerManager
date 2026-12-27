package control

import (
	"crypto/sha256"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"time"

	bolt "go.etcd.io/bbolt"
)

type storageCapabilities struct {
	backups bool
	disk    int64
}

// 旧主控严格解析 JSON。可选能力通过请求头协商，节点降级后的首次心跳即撤销。
func storageFromHeaders(r *http.Request) storageCapabilities {
	disk, err := strconv.ParseInt(r.Header.Get("X-DM-Disk-MiB"), 10, 64)
	if err != nil || disk < 0 || disk > 1<<30 {
		disk = 0
	}
	return storageCapabilities{backups: r.Header.Get("X-DM-Backups") == "1", disk: disk}
}

type backupRequest struct {
	Action    string `json:"action"`
	BackupID  string `json:"backupId,omitempty"`
	RequestID string `json:"requestId"`
	Revision  uint64 `json:"revision"`
}

// 恢复任务自身就是切换前的存档，目标摘要独立保存。目标损坏也能单独取回原存档。
type backup struct {
	backupRequest
	DiskMiB      int64     `json:"diskMiB,omitempty"`
	ID           string    `json:"id"`
	WorkloadID   string    `json:"workloadId"`
	NodeID       string    `json:"nodeId"`
	State        string    `json:"state"`
	CreatedAt    time.Time `json:"createdAt"`
	UpdatedAt    time.Time `json:"updatedAt"`
	Size         int64     `json:"size"`
	SHA256       string    `json:"sha256,omitempty"`
	TargetSize   int64     `json:"targetSize,omitempty"`
	TargetSHA256 string    `json:"targetSha256,omitempty"`
	Error        string    `json:"error,omitempty"`
}

type backupReceipt struct {
	State  string `json:"state"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
	Error  string `json:"error"`
}

func (s *Service) backupArchive(id string) string {
	return filepath.Join(filepath.Dir(s.store.db.Path()), "backup-data", id+".tar")
}

func (s *Service) workloadBackups(id string) ([]backup, error) {
	list := []backup{}
	err := s.store.db.View(func(tx *bolt.Tx) error {
		if _, err := get[Workload](tx, "workloads", id); err != nil {
			return err
		}
		records, err := all[backup](tx, "backups")
		if err != nil {
			return err
		}
		for _, b := range records {
			if b.WorkloadID == id {
				list = append(list, b)
			}
		}
		return nil
	})
	sort.Slice(list, func(i, j int) bool { return list[i].CreatedAt.After(list[j].CreatedAt) })
	return list, err
}

func (s *Service) startBackup(id string, r backupRequest) (backup, error) {
	var b backup
	if r.Revision == 0 || (r.Action != "create" && r.Action != "restore") || (r.Action == "create" && r.BackupID != "") || (r.Action == "restore" && !workloadID.MatchString(r.BackupID)) {
		return b, invalid("invalid backup action, revision or source")
	}
	key, err := requestKey("backup/"+id, r.RequestID)
	if err != nil {
		return b, err
	}
	err = s.store.db.Update(func(tx *bolt.Tx) error {
		old, e := get[string](tx, "backupRequests", key)
		if e == nil {
			b, e = get[backup](tx, "backups", old)
			if e == errNotFound || e == nil && b.backupRequest != r {
				return conflict("backup request already used")
			}
			return e
		}
		if e != errNotFound {
			return e
		}
		if e = workloadLocked(tx, id); e != nil {
			return e
		}
		w, e := get[Workload](tx, "workloads", id)
		if e != nil {
			return e
		}
		if w.Spec.BackupLimit <= 0 || w.Revision != r.Revision || w.ObservedRevision != w.Revision || w.DesiredState != "stopped" || w.ObservedState != "stopped" {
			return conflict("backup requires a confirmed stopped workload and backup entitlement")
		}
		n, e := get[Node](tx, "nodes", w.NodeID)
		if e != nil {
			return e
		}
		now := s.now().UTC()
		if !n.Ready || !n.Enabled || !n.BackupSupported || now.Sub(n.LastSeen) > heartbeatTTL {
			return conflict("backup agent unavailable")
		}
		if tx.Bucket([]byte(commandsBucket)) != nil {
			commands, e := all[Command](tx, commandsBucket)
			if e != nil {
				return e
			}
			for _, c := range commands {
				if c.WorkloadID == id && c.ExpiresAt.After(now) && (c.Status == CommandClaimed || c.Status == CommandQueued) {
					return conflict("pending workload command")
				}
			}
		}
		active, e := all[string](tx, "backupActive")
		if e != nil {
			return e
		}
		if len(active) >= 8 {
			return &apiError{429, "backup queue full"}
		}
		for _, task := range active {
			other, e := get[backup](tx, "backups", task)
			if e != nil {
				return e
			}
			if other.NodeID == w.NodeID {
				return &apiError{429, "node is already processing a backup"}
			}
		}
		items, e := all[backup](tx, "backups")
		if e != nil {
			return e
		}
		count, records := 0, 0
		for _, item := range items {
			if item.WorkloadID != id {
				continue
			}
			records++
			if item.Action == r.Action && item.Size > 0 {
				count++
			}
		}
		// 独立留两个回退名额，满额时用户可先删除已确认不需要的旧副本。
		if records >= w.Spec.BackupLimit+10 || r.Action == "create" && count >= w.Spec.BackupLimit || r.Action == "restore" && count >= 2 {
			return conflict("backup slots full; remove an older record first")
		}
		b = backup{backupRequest: r, ID: randomID(), NodeID: w.NodeID, WorkloadID: id, DiskMiB: w.Spec.DiskMiB, State: "SAVING", CreatedAt: now, UpdatedAt: now}
		if r.Action == "restore" {
			src, e := get[backup](tx, "backups", r.BackupID)
			if e != nil {
				return e
			}
			if src.WorkloadID != id || src.Size < 1024 {
				return errNotFound
			}
			b.TargetSize, b.TargetSHA256 = src.Size, src.SHA256
		}
		if e = put(tx, "backupActive", id, b.ID); e != nil {
			return e
		}
		if e = put(tx, "backupRequests", key, b.ID); e != nil {
			return e
		}
		return put(tx, "backups", b.ID, b)
	})
	return b, err
}

func (s *Service) nodeBackup(id, node string) (backup, error) {
	var b backup
	err := s.store.db.View(func(tx *bolt.Tx) error {
		var err error
		b, err = get[backup](tx, "backups", id)
		if err == nil && b.NodeID != node {
			return errNotFound
		}
		return err
	})
	return b, err
}

func (s *Service) backupAssignments(node string) ([]backup, error) {
	result := []backup{}
	err := s.store.db.View(func(tx *bolt.Tx) error {
		ids, err := all[string](tx, "backupActive")
		if err != nil {
			return err
		}
		for _, id := range ids {
			b, err := get[backup](tx, "backups", id)
			if err != nil {
				return err
			}
			if b.NodeID == node {
				result = append(result, b)
			}
		}
		return nil
	})
	return result, err
}

// 同一归档的写入和封存互斥，避免一个大文件校验阻塞所有节点。
var backupLocks [256]sync.Mutex

func lockArchive(id string) func() {
	lock := &backupLocks[sha256.Sum256([]byte(id))[0]]
	lock.Lock()
	return lock.Unlock
}

func (s *Service) putBackupChunk(id, node string, c MigrationChunk) error {
	unlock := lockArchive(id)
	defer unlock()
	b, err := s.nodeBackup(id, node)
	if err != nil {
		return err
	}
	if b.State != "SAVING" {
		return conflict("archive sealed")
	}
	return writeArchiveChunk(s.backupArchive(b.ID), c)
}

func (s *Service) getBackupChunk(id, node string, offset int64) (MigrationChunk, error) {
	b, err := s.nodeBackup(id, node)
	if err != nil {
		return MigrationChunk{}, err
	}
	if b.State != "RESTORING" || offset < 0 || offset >= b.TargetSize {
		return MigrationChunk{}, conflict("invalid backup download")
	}
	return readArchiveChunk(s.backupArchive(b.BackupID), offset, b.TargetSize)
}

func (s *Service) finishBackup(id, node string, r backupReceipt) (backup, error) {
	unlock := lockArchive(id)
	defer unlock()
	b, err := s.nodeBackup(id, node)
	if err != nil {
		return backup{}, err
	}
	if b.State != r.State || b.State != "SAVING" && b.State != "RESTORING" {
		// 丢失响应后的重试只确认已落盘结果，恢复回执必须匹配目标卷摘要。
		if r.Error == "" {
			if b.State == "COMPLETED" && (b.Action == "create" && r.State == "SAVING" && b.Size == r.Size && b.SHA256 == r.SHA256 ||
				b.Action == "restore" && r.State == "RESTORING" && b.TargetSize == r.Size && b.TargetSHA256 == r.SHA256) ||
				b.State == "RESTORING" && b.Action == "restore" && r.State == "SAVING" && b.Size == r.Size && b.SHA256 == r.SHA256 {
				return b, nil
			}
		}
		return backup{}, conflict("backup phase changed")
	}
	switch {
	case r.Error != "":
		switch r.Error {
		case "archive_failed", "verification_failed", "workload_changed", "restore_failed":
		default:
			return backup{}, invalid("unknown backup failure")
		}
		b.State, b.Error = "FAILED", r.Error
	case b.State == "SAVING":
		if r.Size < 1024 || r.Size > maxMigrationBytes || len(r.SHA256) != 64 {
			return backup{}, invalid("invalid backup metadata")
		}
		if err = verifyArchiveFile(s.backupArchive(id), r.Size, r.SHA256); err != nil {
			return backup{}, err
		}
		b.Size, b.SHA256, b.State = r.Size, r.SHA256, "COMPLETED"
		if b.Action == "restore" {
			b.State = "RESTORING"
		}
	default:
		if b.TargetSize != r.Size || b.TargetSHA256 != r.SHA256 {
			return backup{}, conflict("restore checksum mismatch")
		}
		b.State = "COMPLETED"
	}
	b.UpdatedAt = s.now().UTC()
	err = s.store.db.Update(func(tx *bolt.Tx) error {
		active, e := get[string](tx, "backupActive", b.WorkloadID)
		if e != nil {
			return e
		}
		if active != b.ID {
			return conflict("backup assignment changed")
		}
		if b.State != "RESTORING" {
			if e = tx.Bucket([]byte("backupActive")).Delete([]byte(b.WorkloadID)); e != nil {
				return e
			}
		}
		return put(tx, "backups", b.ID, b)
	})
	if err == nil && b.State == "FAILED" && b.Size == 0 {
		// 已封存的回退副本不能随恢复失败一起清理。未完成的归档仍可随记录删除重试。
		if e := os.Remove(s.backupArchive(id)); e != nil && !errors.Is(e, os.ErrNotExist) {
			slog.Warn("incomplete backup retained", "backup", id, "error", e)
		}
	}
	return b, err
}

func (s *Service) deleteBackup(workload, id string) error {
	unlock := lockArchive(id)
	defer unlock()
	// 与选取恢复源的事务串行。重复删除视为成功，unlink 失败时保留记录供重试。
	return s.store.db.Update(func(tx *bolt.Tx) error {
		b, e := get[backup](tx, "backups", id)
		if errors.Is(e, errNotFound) {
			return nil
		}
		if e != nil {
			return e
		}
		if b.WorkloadID != workload {
			return errNotFound
		}
		if e = workloadLocked(tx, workload); e != nil {
			return e
		}
		if e = os.Remove(s.backupArchive(id)); e != nil && !errors.Is(e, os.ErrNotExist) {
			return e
		}
		return tx.Bucket([]byte("backups")).Delete([]byte(id))
	})
}

func (a *httpAPI) backupRoutes(mux *http.ServeMux, s *Service) {
	const service = "/api/v1/workloads/{id}/backups"
	const agent = "/api/v1/agent/backups"
	a.routeServiceOnly(mux, "GET "+service, 200, func(_ http.ResponseWriter, r *http.Request) (any, error) { return s.workloadBackups(r.PathValue("id")) })
	a.routeServiceOnly(mux, "POST "+service, 202, func(w http.ResponseWriter, r *http.Request) (any, error) {
		var req backupRequest
		if err := decode(w, r, &req); err != nil {
			return nil, err
		}
		return s.startBackup(r.PathValue("id"), req)
	})
	a.routeServiceOnly(mux, "DELETE "+service+"/{backup}", 200, func(_ http.ResponseWriter, r *http.Request) (any, error) {
		err := s.deleteBackup(r.PathValue("id"), r.PathValue("backup"))
		return map[string]bool{"ok": err == nil}, err
	})
	a.route(mux, "GET "+agent, "node", 200, func(_ http.ResponseWriter, r *http.Request) (any, error) {
		return s.backupAssignments(r.Header.Get("X-Authenticated-Node"))
	})
	a.route(mux, "POST "+agent+"/{id}/archive", "node", 200, func(w http.ResponseWriter, r *http.Request) (any, error) {
		var c MigrationChunk
		if err := decode(w, r, &c); err != nil {
			return nil, err
		}
		err := s.putBackupChunk(r.PathValue("id"), r.Header.Get("X-Authenticated-Node"), c)
		return map[string]bool{"ok": err == nil}, err
	})
	a.route(mux, "GET "+agent+"/{id}/archive", "node", 200, func(_ http.ResponseWriter, r *http.Request) (any, error) {
		offset, err := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
		if err != nil {
			return nil, invalid("invalid archive offset")
		}
		return s.getBackupChunk(r.PathValue("id"), r.Header.Get("X-Authenticated-Node"), offset)
	})
	a.route(mux, "POST "+agent+"/{id}/complete", "node", 200, func(w http.ResponseWriter, r *http.Request) (any, error) {
		if err := http.NewResponseController(w).SetWriteDeadline(time.Now().Add(5 * time.Minute)); err != nil && !errors.Is(err, http.ErrNotSupported) {
			return nil, err
		}
		var receipt backupReceipt
		if err := decode(w, r, &receipt); err != nil {
			return nil, err
		}
		return s.finishBackup(r.PathValue("id"), r.Header.Get("X-Authenticated-Node"), receipt)
	})
}
