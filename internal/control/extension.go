package control

import (
	"bytes"
	"encoding/json"
	"strings"
	"time"

	bolt "go.etcd.io/bbolt"
)

// CommandKind 标识主控可持久化派发的最小扩展命令集合。
type CommandKind string

const (
	CommandKindFile    CommandKind = "file"
	CommandKindConsole CommandKind = "console"
	CommandKindLogs    CommandKind = "logs"
)

type CommandStatus string

const (
	CommandQueued    CommandStatus = "queued"
	CommandClaimed   CommandStatus = "claimed"
	CommandCompleted CommandStatus = "completed"
	CommandFailed    CommandStatus = "failed"
	CommandExpired   CommandStatus = "expired"
)

// Command 至少保存执行归属、工作负载修订、幂等请求和过期时间。
type Command struct {
	ID         string        `json:"id"`
	Kind       CommandKind   `json:"kind"`
	WorkloadID string        `json:"workloadId"`
	NodeID     string        `json:"nodeId"`
	Revision   uint64        `json:"revision"`
	RequestID  string        `json:"requestId"`
	ExpiresAt  time.Time     `json:"expiresAt"`
	Payload    []byte        `json:"payload,omitempty"`
	CreatedAt  time.Time     `json:"createdAt"`
	Status     CommandStatus `json:"status"`
	ClaimedAt  *time.Time    `json:"claimedAt,omitempty"`
	FinishedAt *time.Time    `json:"finishedAt,omitempty"`
	Error      string        `json:"error,omitempty"`
	Result     []byte        `json:"result,omitempty"`
}

type CommandRequest struct {
	Kind       CommandKind `json:"kind"`
	WorkloadID string      `json:"workloadId"`
	NodeID     string      `json:"nodeId"`
	Revision   uint64      `json:"revision"`
	RequestID  string      `json:"requestId"`
	ExpiresAt  time.Time   `json:"expiresAt"`
	Payload    []byte      `json:"payload,omitempty"`
}

const (
	commandsBucket    = "extension_commands"
	commandDataBucket = "extension_command_data"
	migrationsBucket  = "extension_migrations"
	maxCommandTTL     = time.Minute
)

func ensureExtensionBuckets(tx *bolt.Tx) error {
	for _, name := range []string{commandsBucket, commandDataBucket, migrationsBucket} {
		if _, err := tx.CreateBucketIfNotExists([]byte(name)); err != nil {
			return err
		}
	}
	return nil
}

func commandRequest(value any) (CommandRequest, error) {
	switch v := value.(type) {
	case CommandRequest:
		return v, nil
	case Command:
		return CommandRequest{Kind: v.Kind, WorkloadID: v.WorkloadID, NodeID: v.NodeID, Revision: v.Revision, RequestID: v.RequestID, ExpiresAt: v.ExpiresAt, Payload: v.Payload}, nil
	default:
		return CommandRequest{}, invalid("command request is required")
	}
}

func validateCommandRequest(r CommandRequest, now time.Time) error {
	if r.Kind != CommandKindFile && r.Kind != CommandKindConsole && r.Kind != CommandKindLogs {
		return invalid("command kind must be file, console or logs")
	}
	if strings.TrimSpace(r.WorkloadID) == "" || strings.TrimSpace(r.NodeID) == "" {
		return invalid("workloadId and nodeId are required")
	}
	if strings.TrimSpace(r.RequestID) == "" || len(r.RequestID) > 200 {
		return invalid("requestId must contain 1..200 characters")
	}
	if r.Revision == 0 {
		return invalid("revision must be positive")
	}
	if r.ExpiresAt.IsZero() || !r.ExpiresAt.After(now) || r.ExpiresAt.After(now.Add(maxCommandTTL)) {
		return invalid("expiresAt must be within one minute")
	}
	if len(r.Payload) > 1<<20 {
		return invalid("command payload exceeds 1 MiB")
	}
	return nil
}

// EnqueueCommand 持久化命令并按 requestId 幂等重放。
func (s *Service) EnqueueCommand(value any) (Command, error) {
	r, err := commandRequest(value)
	if err != nil {
		return Command{}, err
	}
	return s.enqueueCommand(r, false)
}

// 元数据与大块结果分离；队列扫描不解码文件或日志内容，并以背压限制磁盘占用。
func saveCommand(tx *bolt.Tx, c Command) error {
	data := tx.Bucket([]byte(commandDataBucket))
	if err := data.Put([]byte(c.ID+"/payload"), c.Payload); err != nil {
		return err
	}
	if err := data.Put([]byte(c.ID+"/result"), c.Result); err != nil {
		return err
	}
	c.Payload, c.Result = nil, nil
	return put(tx, commandsBucket, c.ID, c)
}

func hydrateCommand(tx *bolt.Tx, c Command) Command {
	if data := tx.Bucket([]byte(commandDataBucket)); data != nil {
		if b := data.Get([]byte(c.ID + "/payload")); b != nil {
			c.Payload = append([]byte(nil), b...)
		}
		if b := data.Get([]byte(c.ID + "/result")); b != nil {
			c.Result = append([]byte(nil), b...)
		}
	}
	return c
}

func (s *Service) enqueueCommand(r CommandRequest, validateWorkload bool) (Command, error) {
	now := s.now().UTC()
	if err := validateCommandRequest(r, now); err != nil {
		return Command{}, err
	}
	var result Command
	err := s.store.db.Update(func(tx *bolt.Tx) error {
		if err := ensureExtensionBuckets(tx); err != nil {
			return err
		}
		bucket := tx.Bucket([]byte(commandsBucket))
		var stale [][]byte
		pendingNode, pendingWorkload, count, dataBytes := 0, 0, 0, 0
		var existing Command
		if err := bucket.ForEach(func(k, v []byte) error {
			var item Command
			if err := json.Unmarshal(v, &item); err != nil {
				return err
			}
			if item.RequestID == r.RequestID {
				existing = hydrateCommand(tx, item)
				if existing.Kind != r.Kind || existing.WorkloadID != r.WorkloadID || existing.NodeID != r.NodeID || existing.Revision != r.Revision || !bytes.Equal(existing.Payload, r.Payload) {
					return conflict("requestId was used with a different command")
				}
			}
			if now.After(item.ExpiresAt.Add(time.Minute)) {
				stale = append(stale, append([]byte(nil), k...))
				return nil
			}
			count++
			data := tx.Bucket([]byte(commandDataBucket))
			dataBytes += len(data.Get([]byte(item.ID+"/payload"))) + len(data.Get([]byte(item.ID+"/result")))
			if item.ExpiresAt.After(now) && (item.Status == CommandQueued || item.Status == CommandClaimed) {
				if item.NodeID == r.NodeID {
					pendingNode++
				}
				if item.WorkloadID == r.WorkloadID {
					pendingWorkload++
				}
			}
			return nil
		}); err != nil {
			return err
		}
		if existing.ID != "" {
			result = existing
			return nil
		}
		for _, key := range stale {
			if err := bucket.Delete(key); err != nil {
				return err
			}
			for _, suffix := range []string{"/payload", "/result"} {
				if err := tx.Bucket([]byte(commandDataBucket)).Delete([]byte(string(key) + suffix)); err != nil {
					return err
				}
			}
		}
		if count >= 1024 || dataBytes >= 64<<20 || pendingNode >= 32 || pendingWorkload >= 4 {
			return &apiError{429, "control queue is busy; wait before issuing another command"}
		}
		if validateWorkload {
			if err := migrationLocked(tx, r.WorkloadID); err != nil {
				return err
			}
			w, err := get[Workload](tx, "workloads", r.WorkloadID)
			if err != nil {
				return err
			}
			if w.NodeID != r.NodeID || w.Revision != r.Revision || w.DesiredState == "deleted" || w.ObservedRevision != w.Revision {
				return conflict("workload identity or revision changed")
			}
		}
		result = Command{ID: randomID(), Kind: r.Kind, WorkloadID: r.WorkloadID, NodeID: r.NodeID, Revision: r.Revision, RequestID: r.RequestID, ExpiresAt: r.ExpiresAt.UTC(), Payload: append([]byte(nil), r.Payload...), CreatedAt: now, Status: CommandQueued}
		return saveCommand(tx, result)
	})
	return result, err
}

// EnqueueWorkloadCommand 在入队前核对工作负载、节点和修订，避免把命令投递到旧容器。
func (s *Service) EnqueueWorkloadCommand(r CommandRequest) (Command, error) {
	return s.enqueueCommand(r, true)
}

func (s *Service) CompleteCommandForNode(id, nodeID string, success bool, message string, result []byte) (Command, error) {
	item, err := s.Command(id)
	if err != nil {
		return Command{}, err
	}
	if item.NodeID != nodeID {
		return Command{}, errNotFound
	}
	return s.CompleteCommandWithResult(id, success, message, result)
}

func (s *Service) QueueCommand(value any) (Command, error) { return s.EnqueueCommand(value) }

// ClaimCommand 原子领取节点队列中的最早未过期命令。
func (s *Service) ClaimCommand(nodeID string) (Command, error) {
	if strings.TrimSpace(nodeID) == "" {
		return Command{}, invalid("nodeId is required")
	}
	var result Command
	now := s.now().UTC()
	err := s.store.db.Update(func(tx *bolt.Tx) error {
		if err := ensureExtensionBuckets(tx); err != nil {
			return err
		}
		var expired []Command
		err := tx.Bucket([]byte(commandsBucket)).ForEach(func(k, v []byte) error {
			var item Command
			if err := json.Unmarshal(v, &item); err != nil {
				return err
			}
			if item.NodeID != nodeID || (item.Status != CommandQueued && item.Status != CommandClaimed) {
				return nil
			}
			if !item.ExpiresAt.After(now) {
				item.Status = CommandExpired
				item.FinishedAt = &now
				item.Error = "command expired; execution outcome may be unknown; do not replay mutations"
				expired = append(expired, item)
				return nil
			}
			if item.Status == CommandQueued && (result.ID == "" || item.CreatedAt.Before(result.CreatedAt) || (item.CreatedAt.Equal(result.CreatedAt) && item.ID < result.ID)) {
				result = item
			}
			return nil
		})
		if err != nil {
			return err
		}
		for _, item := range expired {
			if err := put(tx, commandsBucket, item.ID, item); err != nil {
				return err
			}
		}
		if result.ID == "" {
			return nil
		}
		result.Status, result.ClaimedAt = CommandClaimed, &now
		result = hydrateCommand(tx, result)
		return saveCommand(tx, result)
	})
	if err != nil {
		return Command{}, err
	}
	if result.ID == "" {
		return Command{}, errNotFound
	}
	return result, nil
}

// CompleteCommand 完成或失败一个已领取命令，状态写入同一事务避免重复确认。
func (s *Service) CompleteCommand(id string, success bool, message string) (Command, error) {
	return s.completeCommand(id, success, message, nil)
}

// CompleteCommandWithResult 持久化有限输出，避免长连接丢失后命令结果无法核对。
func (s *Service) CompleteCommandWithResult(id string, success bool, message string, result []byte) (Command, error) {
	if len(result) > 512<<10 {
		return Command{}, invalid("command result exceeds 512 KiB")
	}
	return s.completeCommand(id, success, message, result)
}

func (s *Service) completeCommand(id string, success bool, message string, resultBytes []byte) (Command, error) {
	if strings.TrimSpace(id) == "" {
		return Command{}, invalid("command id is required")
	}
	if len(message) > 2000 {
		return Command{}, invalid("command error is too long")
	}
	var command Command
	err := s.store.db.Update(func(tx *bolt.Tx) error {
		if err := ensureExtensionBuckets(tx); err != nil {
			return err
		}
		item, err := get[Command](tx, commandsBucket, id)
		if err != nil {
			return err
		}
		item = hydrateCommand(tx, item)
		status := CommandFailed
		if success {
			status = CommandCompleted
		}
		if item.Status == status && item.Error == message && bytes.Equal(item.Result, resultBytes) {
			command = item
			return nil
		}
		if item.Status != CommandClaimed {
			return conflict("command is not claimed")
		}
		stamp := s.now().UTC()
		item.FinishedAt = &stamp
		item.Error = message
		item.Result = append([]byte(nil), resultBytes...)
		item.Status = status
		command = item
		return saveCommand(tx, item)
	})
	return command, err
}

func (s *Service) Command(id string) (Command, error) {
	var result Command
	err := s.store.db.Update(func(tx *bolt.Tx) error {
		if tx.Bucket([]byte(commandsBucket)) == nil {
			return errNotFound
		}
		var err error
		result, err = get[Command](tx, commandsBucket, id)
		result = hydrateCommand(tx, result)
		if err == nil && (result.Status == CommandQueued || result.Status == CommandClaimed) && !result.ExpiresAt.After(s.now()) {
			stamp := s.now().UTC()
			result.Status, result.FinishedAt = CommandExpired, &stamp
			result.Error = "command expired; execution outcome may be unknown; do not replay mutations"
			return saveCommand(tx, result)
		}
		return err
	})
	return result, err
}

// MigrationState 是受约束的跨节点迁移阶段。
type MigrationState string

const (
	MigrationRequested                    MigrationState = "REQUESTED"
	MigrationSourceStopping               MigrationState = "SOURCE_STOPPING"
	MigrationExporting                    MigrationState = "EXPORTING"
	MigrationTransferring                 MigrationState = "TRANSFERRING"
	MigrationImporting                    MigrationState = "IMPORTING"
	MigrationTargetVerifying              MigrationState = "TARGET_VERIFYING"
	MigrationCutover                      MigrationState = "CUTOVER"
	MigrationSourceRetained               MigrationState = "SOURCE_RETAINED"
	MigrationCompleted                    MigrationState = "COMPLETED"
	MigrationFailedRequiresReconciliation MigrationState = "FAILED_REQUIRES_RECONCILIATION"
)

type MigrationRequest struct {
	WorkloadID   string `json:"workloadId"`
	SourceNodeID string `json:"sourceNodeId"`
	TargetNodeID string `json:"targetNodeId"`
	Revision     uint64 `json:"revision"`
	RequestID    string `json:"requestId"`
}

// Migration 保存当前状态版本；Version 用于拒绝并发双写。
type Migration struct {
	ID             string         `json:"id"`
	WorkloadID     string         `json:"workloadId"`
	SourceNodeID   string         `json:"sourceNodeId"`
	TargetNodeID   string         `json:"targetNodeId"`
	Revision       uint64         `json:"revision"`
	RequestID      string         `json:"requestId"`
	State          MigrationState `json:"state"`
	Version        uint64         `json:"version"`
	SourceRetained bool           `json:"sourceRetained"`
	CreatedAt      time.Time      `json:"createdAt"`
	UpdatedAt      time.Time      `json:"updatedAt"`
	Error          string         `json:"error,omitempty"`
	Target         Workload       `json:"target"`
	Source         Workload       `json:"source"`
	ArchiveSize    int64          `json:"archiveSize"`
	SHA256         string         `json:"sha256,omitempty"`
}

func validateMigrationRequest(r MigrationRequest) error {
	if strings.TrimSpace(r.WorkloadID) == "" || strings.TrimSpace(r.SourceNodeID) == "" || strings.TrimSpace(r.TargetNodeID) == "" || r.SourceNodeID == r.TargetNodeID {
		return invalid("workload and distinct source/target nodes are required")
	}
	if r.Revision == 0 || strings.TrimSpace(r.RequestID) == "" || len(r.RequestID) > 200 {
		return invalid("revision and requestId are required")
	}
	return nil
}

func (s *Service) Migration(id string) (Migration, error) {
	var result Migration
	err := s.store.db.View(func(tx *bolt.Tx) error {
		if tx.Bucket([]byte(migrationsBucket)) == nil {
			return errNotFound
		}
		var err error
		result, err = get[Migration](tx, migrationsBucket, id)
		return err
	})
	return result, err
}
func (s *Service) GetMigration(id string) (Migration, error) { return s.Migration(id) }
