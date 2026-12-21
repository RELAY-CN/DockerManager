package control

import (
	"crypto/rand"
	"encoding/json"
	"maps"
	"math/big"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	bolt "go.etcd.io/bbolt"
)

// Service 在存储事务内保持调度、资源与幂等记录一致，可并发调用。
type Service struct {
	store              *Store
	now                func() time.Time
	archiveCleanupMu   sync.Mutex
	nextArchiveCleanup time.Time
	metricsMu          sync.RWMutex
	metrics            map[string]map[string]WorkloadMetrics
}

// NewService 创建服务；存储由调用方持有并在退出时关闭。
func NewService(store *Store) *Service {
	return &Service{store: store, now: time.Now, metrics: make(map[string]map[string]WorkloadMetrics)}
}

// CreateNode 创建节点库存并返回只展示一次的注册凭证。
func (s *Service) CreateNode(n Node) (Node, string, error) {
	if err := validateNode(n); err != nil {
		return Node{}, "", err
	}
	n.ID = randomID()
	n.EngineID = ""
	n.Ready = false
	n.ResourceReports = false
	n.MigrationSupported = false
	n.BackupSupported = false
	n.DiskMiB, n.UsedDisk = 0, 0
	n.PowerActions = false
	n.LastSeen = time.Time{}
	n.UsedCPU = 0
	n.UsedMemory = 0
	n.UsedSlots = 0
	token := randomID() + randomID()
	err := s.store.db.Update(func(tx *bolt.Tx) error {
		if e := put(tx, "nodes", n.ID, n); e != nil {
			return e
		}
		return put(tx, "credentials", digest(token), n.ID)
	})
	return n, token, err
}

// Register 绑定稳定 Engine ID，拒绝同一 Docker 主机重复登记为多个容量池。
func (s *Service) Register(id, engineID string, ready, resourceReports, migrationSupported, powerActions bool) (Node, error) {
	return s.register(id, engineID, ready, resourceReports, migrationSupported, powerActions, storageCapabilities{})
}

func (s *Service) register(id, engineID string, ready, resourceReports, migrationSupported, powerActions bool, storage storageCapabilities) (Node, error) {
	if engineID == "" || len(engineID) > 200 {
		return Node{}, invalid("engineId is required")
	}
	var n Node
	err := s.store.db.Update(func(tx *bolt.Tx) error {
		var e error
		n, e = get[Node](tx, "nodes", id)
		if e != nil {
			return e
		}
		if !n.Enabled {
			return &apiError{403, "node disabled"}
		}
		if n.EngineID != "" && n.EngineID != engineID {
			return conflict("node is already bound to another Docker Engine")
		}
		nodes, e := all[Node](tx, "nodes")
		if e != nil {
			return e
		}
		for _, other := range nodes {
			if other.ID != id && other.EngineID == engineID {
				return conflict("Docker Engine already belongs to another node")
			}
		}
		n.EngineID = engineID
		n.DiskMiB = storage.disk
		n.BackupSupported = storage.backups
		n.Ready = ready
		n.ResourceReports = resourceReports
		n.MigrationSupported = migrationSupported
		n.PowerActions = powerActions
		n.LastSeen = s.now().UTC()
		s.replaceMetrics(id, nil)
		return put(tx, "nodes", id, n)
	})
	return n, err
}

// AuthNode 根据独立节点凭证解析身份，禁用节点的凭证立即失效。
func (s *Service) AuthNode(token string) (string, error) {
	var id string
	err := s.store.db.View(func(tx *bolt.Tx) error {
		value, e := get[string](tx, "credentials", digest(token))
		if e != nil {
			return &apiError{401, "invalid node credential"}
		}
		n, e := get[Node](tx, "nodes", value)
		if e != nil || !n.Enabled {
			return &apiError{401, "node is disabled or unknown"}
		}
		id = n.ID
		return nil
	})
	return id, err
}

// Heartbeat 使用主控接收时间更新节点状态，避免信任节点时钟。
func (s *Service) Heartbeat(id string, ready, resourceReports, migrationSupported, powerActions bool, samples ...AgentMetrics) (Node, error) {
	return s.heartbeat(id, ready, resourceReports, migrationSupported, powerActions, storageCapabilities{}, samples)
}

func (s *Service) heartbeat(id string, ready, resourceReports, migrationSupported, powerActions bool, storage storageCapabilities, samples []AgentMetrics) (Node, error) {
	if len(samples) > 1000 {
		return Node{}, invalid("too many workload metrics")
	}
	seen := make(map[string]bool, len(samples))
	for _, sample := range samples {
		if !sample.valid() || seen[sample.WorkloadID] {
			return Node{}, invalid("invalid or duplicate workload metrics")
		}
		seen[sample.WorkloadID] = true
	}
	var n Node
	err := s.store.db.Update(func(tx *bolt.Tx) error {
		var e error
		n, e = get[Node](tx, "nodes", id)
		if e != nil {
			return e
		}
		if !n.Enabled {
			return &apiError{403, "node disabled"}
		}
		if n.EngineID == "" {
			return conflict("node must register before sending heartbeats")
		}
		n.LastSeen = s.now().UTC()
		n.Ready = ready
		n.DiskMiB = storage.disk
		n.BackupSupported = storage.backups
		n.ResourceReports = resourceReports
		n.MigrationSupported = migrationSupported
		n.PowerActions = powerActions
		snapshot := make(map[string]WorkloadMetrics, len(samples))
		if ready {
			for _, sample := range samples {
				w, err := get[Workload](tx, "workloads", sample.WorkloadID)
				if err == errNotFound {
					continue
				}
				if err != nil {
					return err
				}
				if w.NodeID == id && w.Revision == sample.Revision && w.confirmedRunning() {
					snapshot[w.ID] = WorkloadMetrics{
						revision: w.Revision, SampledAt: n.LastSeen,
						CPUPercent: *sample.CPUPercent, MemoryBytes: *sample.MemoryBytes,
						NetworkRxBytes: *sample.NetworkRxBytes, NetworkTxBytes: *sample.NetworkTxBytes,
					}
				}
			}
		}
		// 由写事务串行发布，读取时再与已提交的心跳时间匹配，失败的写入不能展示。
		s.replaceMetrics(id, snapshot)
		return put(tx, "nodes", id, n)
	})
	return n, err
}

func (s *Service) replaceMetrics(id string, snapshot map[string]WorkloadMetrics) {
	s.metricsMu.Lock()
	defer s.metricsMu.Unlock()
	if len(snapshot) == 0 {
		delete(s.metrics, id)
	} else {
		s.metrics[id] = snapshot
	}
}

// EnableNode 设置管理开关；禁用不删除已有容器，重新启用需新的心跳。
func (s *Service) EnableNode(id string, enabled bool) (Node, error) {
	return s.patchNode(id, nodePatch{Enabled: &enabled})
}

type nodePatch struct {
	Enabled    *bool   `json:"enabled"`
	PublicHost *string `json:"publicHost"`
	PortStart  *int    `json:"portStart"`
	PortEnd    *int    `json:"portEnd"`
}

func (s *Service) patchNode(id string, patch nodePatch) (Node, error) {
	if patch == (nodePatch{}) {
		return Node{}, invalid("provide enabled, publicHost, portStart or portEnd")
	}
	var n Node
	err := s.store.db.Update(func(tx *bolt.Tx) error {
		var e error
		n, e = get[Node](tx, "nodes", id)
		if e != nil {
			return e
		}
		if patch.PublicHost != nil || patch.PortStart != nil || patch.PortEnd != nil {
			if err := updateNetwork(tx, &n, patch); err != nil {
				return err
			}
		}
		if patch.Enabled != nil {
			n.Enabled = *patch.Enabled
			n.Ready = false
			s.replaceMetrics(id, nil)
		}
		return put(tx, "nodes", id, n)
	})
	return n, err
}

func updateNetwork(tx *bolt.Tx, n *Node, patch nodePatch) error {
	previous := *n
	if patch.PublicHost != nil {
		n.PublicHost = *patch.PublicHost
	}
	if patch.PortStart != nil {
		n.PortStart = *patch.PortStart
	}
	if patch.PortEnd != nil {
		n.PortEnd = *patch.PortEnd
	}
	if err := validateNode(*n); err != nil {
		return err
	}
	if n.PortStart > previous.PortStart || n.PortEnd < previous.PortEnd {
		ws, err := allocatedWorkloads(tx)
		if err != nil {
			return err
		}
		for port := range reservations(ws)[n.ID].ports {
			if port < n.PortStart || port > n.PortEnd {
				return conflict("port range excludes reserved host port " + strconv.Itoa(port))
			}
		}
	}
	if n.PublicHost == previous.PublicHost {
		return nil
	}
	// 只更新正式实例的连接信息，不触碰容器规格、修订和迁移预留。
	ws, err := all[Workload](tx, "workloads")
	if err != nil {
		return err
	}
	for _, w := range ws {
		if w.NodeID == n.ID && w.ObservedState != "deleted" {
			w.PublicHost = n.PublicHost
			if err := put(tx, "workloads", w.ID, w); err != nil {
				return err
			}
		}
	}
	return nil
}

// Nodes 返回含当前预留量与有效在线状态的节点列表。
func (s *Service) Nodes() ([]NodeCapacity, error) {
	nodes := []NodeCapacity{}
	err := s.store.db.View(func(tx *bolt.Tx) error {
		inventory, e := all[Node](tx, "nodes")
		if e != nil {
			return e
		}
		ws, e := allocatedWorkloads(tx)
		if e != nil {
			return e
		}
		usage := reservations(ws)
		for _, n := range inventory {
			n.Ready = n.Enabled && n.Ready && s.now().Sub(n.LastSeen) <= heartbeatTTL
			u := usage[n.ID]
			n.UsedCPU, n.UsedMemory, n.UsedSlots = u.cpu, u.memory, u.slots
			n.UsedDisk = u.disk
			nodes = append(nodes, NodeCapacity{Node: n, FreePorts: n.PortEnd - n.PortStart + 1 - len(u.ports), SamePortSupported: true})
		}
		return nil
	})
	return nodes, err
}

type reservation struct {
	cpu, memory, disk int64
	slots             int
	ports             map[int]bool
}

// 列表预检和实际分配共享同一份预留规则，包括尚未切换的迁移目标。
func reservations(workloads []Workload) map[string]reservation {
	usage := make(map[string]reservation)
	for _, w := range workloads {
		if w.ObservedState == "deleted" {
			continue
		}
		u := usage[w.NodeID]
		u.cpu += w.resources().CPUMillis
		u.memory += w.resources().MemoryMiB
		u.disk += w.Spec.DiskMiB
		u.slots++
		if u.ports == nil {
			u.ports = make(map[int]bool)
		}
		for _, p := range w.Spec.Ports {
			u.ports[p.HostPort] = true
		}
		usage[w.NodeID] = u
	}
	return usage
}

// CreateCluster 验证成员引用、正权重与唯一性后创建调度池。
func (s *Service) CreateCluster(c Cluster) (Cluster, error) {
	if strings.TrimSpace(c.Name) == "" || len(c.Name) > 100 || len(c.Members) == 0 || len(c.Members) > 100 {
		return Cluster{}, invalid("cluster requires a name and 1..100 members")
	}
	c.ID = randomID()
	err := s.store.db.Update(func(tx *bolt.Tx) error {
		seen := map[string]bool{}
		for _, m := range c.Members {
			if seen[m.NodeID] || m.Weight < 1 || m.Weight > 10000 || m.Priority < -1000 || m.Priority > 1000 {
				return invalid("invalid or duplicate cluster member")
			}
			if _, e := get[Node](tx, "nodes", m.NodeID); e != nil {
				return e
			}
			seen[m.NodeID] = true
		}
		return put(tx, "clusters", c.ID, c)
	})
	return c, err
}

// Clusters 返回逻辑调度池。
func (s *Service) Clusters() ([]Cluster, error) {
	var out []Cluster
	err := s.store.db.View(func(tx *bolt.Tx) error { var e error; out, e = all[Cluster](tx, "clusters"); return e })
	return out, err
}

type requestRecord struct {
	Hash       string `json:"hash"`
	WorkloadID string `json:"workloadId"`
	Cancelled  bool   `json:"cancelled,omitempty"`
	Rejected   string `json:"rejected,omitempty"`
}

func requestHash(v any) string { b, _ := json.Marshal(v); return digest(string(b)) }
func requestKey(route, key string) (string, error) {
	if len(key) < 1 || len(key) > 200 || strings.TrimSpace(key) != key {
		return "", invalid("Idempotency-Key must contain 1..200 characters")
	}
	return digest(route + "\x00" + key), nil
}

func replay(tx *bolt.Tx, key, hash string) (Workload, bool, error) {
	if tx.Bucket([]byte("requests")).Get([]byte(key)) == nil {
		return Workload{}, false, nil
	}
	r, e := get[requestRecord](tx, "requests", key)
	if e != nil {
		return Workload{}, true, e
	}
	if r.Cancelled {
		return Workload{}, true, conflict("creation was cancelled")
	}
	if r.Hash != hash {
		return Workload{}, true, conflict("idempotency key was used with a different request")
	}
	if r.Rejected != "" {
		return Workload{}, true, &apiError{422, r.Rejected}
	}
	w, e := get[Workload](tx, "workloads", r.WorkloadID)
	return w, true, e
}

// CreateWorkload 原子执行幂等校验、选点、端口与资源预留。
func (s *Service) CreateWorkload(key string, spec Spec) (Workload, error) {
	// 端口赋值必须留在请求副本内，调用方可能并发重放同一规格。
	spec.Ports = append([]Port(nil), spec.Ports...)
	if err := validateSpec(&spec); err != nil {
		return Workload{}, err
	}
	k, err := requestKey("create", key)
	if err != nil {
		return Workload{}, err
	}
	hash := requestHash(spec)
	var w Workload
	err = s.store.db.Update(func(tx *bolt.Tx) error {
		old, ok, e := replay(tx, k, hash)
		if ok || e != nil {
			w = old
			return e
		}
		n, ports, e := s.schedule(tx, spec)
		if e != nil {
			return e
		}
		spec.assignPorts(ports)
		w = Workload{ID: randomID(), Spec: spec, NodeID: n.ID, PublicHost: n.PublicHost, DesiredState: "running", ObservedState: "pending", Revision: 1, CreatedAt: s.now().UTC()}
		if e = put(tx, "workloads", w.ID, w); e != nil {
			return e
		}
		return put(tx, "requests", k, requestRecord{Hash: hash, WorkloadID: w.ID})
	})
	return w, err
}

type candidate struct {
	node     Node
	weight   int64
	priority int
	ports    []Port
}

func (spec *Spec) assignPorts(ports []Port) {
	spec.Ports = ports
	if len(ports) == 0 || !ports[0].SamePort {
		return
	}
	// 迁移时重新注入目标端口，不改写源实例或幂等请求中的环境变量。
	env := make(map[string]string, len(spec.Env)+1)
	maps.Copy(env, spec.Env)
	env["SERVER_PORT"] = strconv.Itoa(ports[0].ContainerPort)
	spec.Env = env
}

func allocatePorts(n Node, reserved map[int]bool, requested []Port) ([]Port, bool) {
	ports := append([]Port(nil), requested...)
	next := n.PortStart
	primary := 0
	for i, p := range ports {
		if p.SamePort {
			// 同号主端口不能覆盖同协议的固定容器端口。跳过的宿主端口仍可供后续映射使用。
			blocked := make(map[int]bool)
			for _, other := range ports[1:] {
				if other.Protocol == p.Protocol {
					blocked[other.ContainerPort] = true
				}
			}
			primary = n.PortStart
			for primary <= n.PortEnd && (reserved[primary] || blocked[primary]) {
				primary++
			}
			if primary > n.PortEnd {
				return nil, false
			}
			ports[i].HostPort, ports[i].ContainerPort = primary, primary
			continue
		}
		for next <= n.PortEnd && (reserved[next] || next == primary) {
			next++
		}
		if next > n.PortEnd {
			return nil, false
		}
		ports[i].HostPort = next
		next++
	}
	return ports, true
}

func weighted(items []candidate, draw int64) candidate {
	for _, c := range items {
		if draw < c.weight {
			return c
		}
		draw -= c.weight
	}
	panic("invalid scheduling draw")
}

func (s *Service) schedule(tx *bolt.Tx, spec Spec) (Node, []Port, error) {
	members := []Member{{NodeID: spec.NodeID, Weight: 1}}
	if spec.ClusterID != "" {
		c, e := get[Cluster](tx, "clusters", spec.ClusterID)
		if e != nil {
			return Node{}, nil, e
		}
		members = c.Members
	}
	workloads, err := allocatedWorkloads(tx)
	if err != nil {
		return Node{}, nil, err
	}
	options := []candidate{}
	usage := reservations(workloads)
	priority := -1001
	var total int64
	for _, m := range members {
		n, e := get[Node](tx, "nodes", m.NodeID)
		if e != nil {
			return Node{}, nil, e
		}
		if !n.Enabled || !n.Ready || !n.ResourceReports || s.now().Sub(n.LastSeen) > heartbeatTTL || m.Priority < priority {
			continue
		}
		u := usage[n.ID]
		if spec.BackupLimit > 0 && !n.BackupSupported || spec.DiskMiB > 0 && n.DiskMiB-u.disk < spec.DiskMiB {
			continue
		}
		if n.CPUMillis-u.cpu < spec.CPUMillis || n.MemoryMiB-u.memory < spec.MemoryMiB || n.MaxWorkloads <= u.slots {
			continue
		}
		ports, fits := allocatePorts(n, u.ports, spec.Ports)
		if !fits {
			continue
		}
		if m.Priority > priority {
			priority = m.Priority
			options = nil
			total = 0
		}
		options = append(options, candidate{node: n, weight: int64(m.Weight), priority: m.Priority, ports: ports})
		total += int64(m.Weight)
	}
	if len(options) == 0 {
		return Node{}, nil, conflict("no ready node has the required capabilities and capacity")
	}
	draw, err := rand.Int(rand.Reader, big.NewInt(total))
	if err != nil {
		return Node{}, nil, err
	}
	selected := weighted(options, draw.Int64())
	return selected.node, selected.ports, nil
}

// Workloads 返回全部工作负载，或节点自身仍需收敛的工作负载。
func (s *Service) Workloads(nodeID string) ([]Workload, error) {
	out := []Workload{}
	err := s.store.db.View(func(tx *bolt.Tx) error {
		values, e := all[Workload](tx, "workloads")
		if e != nil {
			return e
		}
		for _, w := range values {
			if nodeID == "" || (w.NodeID == nodeID && w.ObservedState != "deleted") {
				out = append(out, w)
			}
		}
		return nil
	})
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out, err
}

// Workload 根据稳定标识读取工作负载，404 与存储故障保持区别。
func (s *Service) Workload(id string) (Workload, error) {
	var w Workload
	err := s.store.db.View(func(tx *bolt.Tx) error { var e error; w, e = get[Workload](tx, "workloads", id); return e })
	return w, err
}

const metricsTTL = 30 * time.Second

// WorkloadDetail 仅向业务服务暴露与已确认运行修订一致的临时采样。
func (s *Service) WorkloadDetail(id string) (WorkloadDetail, error) {
	var result WorkloadDetail
	err := s.store.db.View(func(tx *bolt.Tx) error {
		w, err := get[Workload](tx, "workloads", id)
		if err != nil {
			return err
		}
		result.Workload = w
		if !w.confirmedRunning() {
			return nil
		}
		s.metricsMu.RLock()
		sample, ok := s.metrics[w.NodeID][id]
		s.metricsMu.RUnlock()
		if !ok || sample.revision != w.Revision || s.now().Sub(sample.SampledAt) > metricsTTL {
			return nil
		}
		n, err := get[Node](tx, "nodes", w.NodeID)
		if err != nil {
			return err
		}
		if n.Enabled && n.Ready && sample.SampledAt.Equal(n.LastSeen) {
			result.Metrics = &sample
		}
		return nil
	})
	return result, err
}

// SetState 幂等设置期望状态；删除可抢占失败或未确认的操作以便人工回收。
// SetState 写入期望电源状态。restart 与 kill 是一次性动作：restart 保持运行并要求节点重启一次，
// kill 以零等待停止。二者要求节点声明 powerActions，否则旧 Agent 会把新修订误报为已执行。
func (s *Service) SetState(key, id, state string) (Workload, error) {
	switch state {
	case "running", "stopped", "deleted", "restart", "kill":
	default:
		return Workload{}, invalid("state must be running, stopped, deleted, restart or kill")
	}
	k, err := requestKey("state/"+id, key)
	if err != nil {
		return Workload{}, err
	}
	hash := digest(state)
	var w Workload
	err = s.store.db.Update(func(tx *bolt.Tx) error {
		old, ok, e := replay(tx, k, hash)
		if ok || e != nil {
			w = old
			return e
		}
		w, e = get[Workload](tx, "workloads", id)
		if e != nil {
			return e
		}
		if e := workloadLocked(tx, id); e != nil {
			return e
		}
		if w.DesiredState == "deleted" && state != "deleted" {
			return conflict("deleted workloads cannot be revived")
		}
		if state == "restart" || state == "kill" {
			n, e := get[Node](tx, "nodes", w.NodeID)
			if e != nil {
				return e
			}
			if !n.PowerActions {
				return conflict("node agent does not support restart or kill; upgrade the agent")
			}
		}
		changed := false
		switch state {
		case "restart":
			if w.DesiredState != "running" || w.ObservedRevision != w.Revision || w.ObservedState != "running" {
				return conflict("restart requires a confirmed running workload")
			}
			w.Revision++
			w.RestartRevision = w.Revision
			changed = true
		case "kill":
			// 已确认停止时无需新修订；正在优雅停止时递增修订以抢占进行中的执行。
			if !(w.DesiredState == "stopped" && w.ObservedRevision == w.Revision && w.ObservedState == "stopped") {
				w.DesiredState = "stopped"
				w.Revision++
				w.ForceStopRevision = w.Revision
				changed = true
			}
		default:
			if w.DesiredState != state {
				// 停止与删除可抢占尚未确认的创建/升级，运行必须等待上一修订收敛。
				if state == "running" && (w.ObservedRevision != w.Revision || w.ObservedState == "error") {
					return conflict("wait for the current operation to finish")
				}
				w.DesiredState = state
				w.Revision++
				changed = true
			}
		}
		if changed {
			w.Error = ""
			if e = put(tx, "workloads", id, w); e != nil {
				return e
			}
		}
		return put(tx, "requests", k, requestRecord{Hash: hash, WorkloadID: id})
	})
	return w, err
}

// Report 拒绝跨节点和旧修订回执，只有确认删除才释放预留。
func (s *Service) Report(nodeID, id string, r Report) (Workload, error) {
	if len(r.Error) > 2000 || (r.State != "running" && r.State != "stopped" && r.State != "deleted" && r.State != "error") || (r.State == "error" && r.Error == "") {
		return Workload{}, invalid("invalid observation")
	}
	var w Workload
	err := s.store.db.Update(func(tx *bolt.Tx) error {
		n, e := get[Node](tx, "nodes", nodeID)
		if e != nil || !n.Enabled {
			return &apiError{403, "node disabled or unknown"}
		}
		w, e = get[Workload](tx, "workloads", id)
		if e != nil {
			return e
		}
		if w.NodeID != nodeID {
			return errNotFound
		}
		if w.Revision != r.Revision || (r.State != "error" && r.State != w.DesiredState) || (w.ObservedState == "deleted" && r.State != "deleted") {
			return conflict("observation does not match current desired revision")
		}
		// 旧 Agent 会忽略资源目标，缺少实际额度回执时不能确认付费升级。
		if r.State == "running" && r.DiskMiB != w.Spec.DiskMiB {
			return conflict("observation does not confirm data volume quota")
		}
		if w.Resources != nil && r.State != "error" && r.State != "deleted" && (r.Resources == nil || *r.Resources != *w.Resources) {
			return conflict("observation does not confirm requested resources")
		}
		w.ObservedState = r.State
		w.ObservedRevision = r.Revision
		w.ObservedAt = s.now().UTC()
		w.Error = r.Error
		if err := completeMigrationReport(tx, w); err != nil {
			return err
		}
		// 同一修订也可能从故障恢复。恢复运行后必须等待新心跳，不能复用故障前的样本。
		if !w.confirmedRunning() {
			s.metricsMu.Lock()
			delete(s.metrics[nodeID], id)
			s.metricsMu.Unlock()
		}
		return put(tx, "workloads", id, w)
	})
	return w, err
}

// WorkloadPage 按条数和已编码字节双重限流，普通规格无需每两项发一次请求。
type WorkloadPage struct {
	Items []Workload `json:"items"`
	Next  string     `json:"next,omitempty"`
}

// AgentPage 在同一读事务内检查节点开关并按稳定 ID 游标读取。
func (s *Service) AgentPage(nodeID, after string) (WorkloadPage, error) {
	page := WorkloadPage{Items: []Workload{}}
	err := s.store.db.View(func(tx *bolt.Tx) error {
		n, e := get[Node](tx, "nodes", nodeID)
		if e != nil || !n.Enabled {
			return &apiError{403, "node disabled or unknown"}
		}
		cursor := tx.Bucket([]byte("workloads")).Cursor()
		pageBytes := 0
		key, value := cursor.First()
		if after != "" {
			key, value = cursor.Seek([]byte(after))
			if string(key) == after {
				key, value = cursor.Next()
			}
		}
		for ; key != nil; key, value = cursor.Next() {
			var w Workload
			if e = json.Unmarshal(value, &w); e != nil {
				return e
			}
			if w.NodeID != nodeID || w.ObservedState == "deleted" {
				continue
			}
			if len(page.Items) >= 100 || (len(page.Items) > 0 && pageBytes+len(value) > 8<<20) {
				page.Next = page.Items[len(page.Items)-1].ID
				break
			}
			page.Items = append(page.Items, w)
			pageBytes += len(value)
		}
		return nil
	})
	return page, err
}
