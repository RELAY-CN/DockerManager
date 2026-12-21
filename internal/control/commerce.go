package control

import bolt "go.etcd.io/bbolt"

// Cancellation 只有已阻止发行或 Agent 确认删除时才允许调用方退款。
type Cancellation struct {
	WorkloadID string `json:"workloadId,omitempty"`
	Deleted    bool   `json:"deleted"`
}

// CancelCreation 与创建共用幂等记录和写事务，阻止超时后的迟到创建。
func (s *Service) CancelCreation(key string) (Cancellation, error) {
	k, err := requestKey("create", key)
	if err != nil {
		return Cancellation{}, err
	}
	var result Cancellation
	err = s.store.db.Update(func(tx *bolt.Tx) error {
		r := requestRecord{Cancelled: true}
		if tx.Bucket([]byte("requests")).Get([]byte(k)) != nil {
			var e error
			r, e = get[requestRecord](tx, "requests", k)
			if e != nil {
				return e
			}
			r.Cancelled = true
		}
		result.WorkloadID = r.WorkloadID
		result.Deleted = r.WorkloadID == ""
		if r.WorkloadID != "" {
			if e := workloadLocked(tx, r.WorkloadID); e != nil {
				return e
			}
			w, e := get[Workload](tx, "workloads", r.WorkloadID)
			if e != nil {
				return e
			}
			if w.DesiredState != "deleted" {
				w.DesiredState = "deleted"
				w.Revision++
				w.Error = ""
				if e = put(tx, "workloads", w.ID, w); e != nil {
					return e
				}
			}
			result.Deleted = w.ObservedState == "deleted" && w.ObservedRevision == w.Revision
		}
		return put(tx, "requests", k, r)
	})
	return result, err
}

// SetResources 原子预留升级额度；禁止缩容，避免确认前提前释放实际使用的资源。
func (s *Service) SetResources(key, id string, target Resources) (Workload, error) {
	if target.CPUMillis < 100 || target.CPUMillis > 1_024_000 || target.MemoryMiB < 64 || target.MemoryMiB > 16_777_216 {
		return Workload{}, invalid("invalid workload resources")
	}
	k, err := requestKey("resources/"+id, key)
	if err != nil {
		return Workload{}, err
	}
	hash := requestHash(target)
	var w Workload
	var rejected error
	err = s.store.db.Update(func(tx *bolt.Tx) error {
		old, ok, e := replay(tx, k, hash)
		if ok || e != nil {
			w = old
			return e
		}
		// 明确未受理的升配也持久化；退款后迟到重试不能再占用资源。
		reject := func(message string) error {
			rejected = &apiError{422, message}
			return put(tx, "requests", k, requestRecord{Hash: hash, WorkloadID: id, Rejected: message})
		}
		w, e = get[Workload](tx, "workloads", id)
		if e != nil {
			return e
		}
		current := w.resources()
		if e := workloadLocked(tx, id); e != nil {
			return reject("workload migration or backup is in progress")
		}
		if w.DesiredState == "deleted" || w.ObservedRevision != w.Revision || w.ObservedState != w.DesiredState {
			return conflict("wait for the current operation to finish")
		}
		if target.CPUMillis < current.CPUMillis || target.MemoryMiB < current.MemoryMiB {
			return invalid("resource reductions are not supported")
		}
		n, e := get[Node](tx, "nodes", w.NodeID)
		if e != nil {
			return e
		}
		if !n.Enabled || !n.Ready || !n.ResourceReports || s.now().Sub(n.LastSeen) > heartbeatTTL {
			return reject("node is not ready")
		}
		allWorkloads, e := allocatedWorkloads(tx)
		if e != nil {
			return e
		}
		cpu, memory := target.CPUMillis, target.MemoryMiB
		for _, other := range allWorkloads {
			if other.ID != id && other.NodeID == w.NodeID && other.ObservedState != "deleted" {
				cpu += other.resources().CPUMillis
				memory += other.resources().MemoryMiB
			}
		}
		if cpu > n.CPUMillis || memory > n.MemoryMiB {
			return reject("insufficient node capacity for upgrade")
		}
		if target != current {
			w.Resources = &target
			w.Revision++
			w.Error = ""
			if e = put(tx, "workloads", id, w); e != nil {
				return e
			}
		}
		return put(tx, "requests", k, requestRecord{Hash: hash, WorkloadID: id})
	})
	if err == nil && rejected != nil {
		return Workload{}, rejected
	}
	return w, err
}
