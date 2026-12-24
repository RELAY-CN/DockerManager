// Package control 实现单活控制面的事务调度与期望状态接口。
package control

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"regexp"
	"strings"
	"time"
)

const heartbeatTTL = 45 * time.Second

// Node 是管理员配置的可调度主机；容量应扣除系统与非受管容器开销。
type Node struct {
	ID                 string    `json:"id"`
	EngineID           string    `json:"engineId,omitempty"`
	Name               string    `json:"name"`
	PublicHost         string    `json:"publicHost"`
	CPUMillis          int64     `json:"cpuMillis"`
	MemoryMiB          int64     `json:"memoryMiB"`
	MaxWorkloads       int       `json:"maxWorkloads"`
	PortStart          int       `json:"portStart"`
	PortEnd            int       `json:"portEnd"`
	Enabled            bool      `json:"enabled"`
	Ready              bool      `json:"ready"`
	ResourceReports    bool      `json:"resourceReports"`
	MigrationSupported bool      `json:"migrationSupported"`
	BackupSupported    bool      `json:"backupSupported"`
	DiskMiB            int64     `json:"diskMiB"`
	UsedDisk           int64     `json:"usedDiskMiB"`
	PowerActions       bool      `json:"powerActions"`
	LastSeen           time.Time `json:"lastSeen"`
	UsedCPU            int64     `json:"usedCpuMillis"`
	UsedMemory         int64     `json:"usedMemoryMiB"`
	UsedSlots          int       `json:"usedSlots"`
}

// NodeCapacity 在节点列表中展示实时端口余量，包括端口用尽时的零值。
type NodeCapacity struct {
	Node
	FreePorts          int  `json:"freePorts"`
	SamePortSupported  bool `json:"samePortSupported"`
	CredentialRequired bool `json:"credentialRequired"`
}

// Member 定义集群内的优先级与同优先级的正权重。
type Member struct {
	NodeID   string `json:"nodeId"`
	Priority int    `json:"priority"`
	Weight   int    `json:"weight"`
}

// Cluster 是逻辑调度池，同一节点可以属于多个池。
type Cluster struct {
	ID       string   `json:"id"`
	Revision uint64   `json:"revision"`
	Name     string   `json:"name"`
	Members  []Member `json:"members"`
}

// Port 分别描述容器端口和控制面分配的主机端口。
type Port struct {
	ContainerPort int    `json:"containerPort"`
	Protocol      string `json:"protocol"`
	HostPort      int    `json:"hostPort"`
	// SamePort 仅用于主端口。创建时不传端口号，分配和迁移后保留标志与解析后的两个端口。
	SamePort bool `json:"samePort,omitempty"`
}

// Spec 是受信任服务调用方的创建快照，禁止任意宿主挂载与特权配置。
type Spec struct {
	Name        string            `json:"name"`
	NodeID      string            `json:"nodeId,omitempty"`
	ClusterID   string            `json:"clusterId,omitempty"`
	Image       string            `json:"image"`
	Command     []string          `json:"command,omitempty"`
	Env         map[string]string `json:"env,omitempty"`
	CPUMillis   int64             `json:"cpuMillis"`
	MemoryMiB   int64             `json:"memoryMiB"`
	DataPath    string            `json:"dataPath"`
	Ports       []Port            `json:"ports,omitempty"`
	BackupLimit int               `json:"backupLimit,omitempty"`
	DiskMiB     int64             `json:"diskMiB,omitempty"`
}

// Workload 区分受理意图和节点观察，删除确认前仍占用资源。
type Workload struct {
	ID               string `json:"id"`
	Spec             Spec   `json:"spec"`
	NodeID           string `json:"nodeId"`
	PublicHost       string `json:"publicHost"`
	DesiredState     string `json:"desiredState"`
	ObservedState    string `json:"observedState"`
	Revision         uint64 `json:"revision"`
	ObservedRevision uint64 `json:"observedRevision"`
	// RestartRevision 等于 Revision 时，节点在保持运行的前提下重启一次容器。
	RestartRevision uint64 `json:"restartRevision,omitempty"`
	// ForceStopRevision 等于 Revision 时，节点以零等待停止容器。
	ForceStopRevision uint64     `json:"forceStopRevision,omitempty"`
	Error             string     `json:"error,omitempty"`
	CreatedAt         time.Time  `json:"createdAt"`
	ObservedAt        time.Time  `json:"observedAt"`
	Resources         *Resources `json:"resources,omitempty"`
}

// WorkloadMetrics 只保留节点最新一次已校验样本，不属于持久化工作负载规格。
type WorkloadMetrics struct {
	revision       uint64
	CPUPercent     float64   `json:"cpuPercent"`
	MemoryBytes    int64     `json:"memoryBytes"`
	NetworkRxBytes int64     `json:"networkRxBytes"`
	NetworkTxBytes int64     `json:"networkTxBytes"`
	SampledAt      time.Time `json:"sampledAt"`
}

// AgentMetrics 用指针区分未上报的计数和实际的零读数。
type AgentMetrics struct {
	WorkloadID     string   `json:"workloadId"`
	Revision       uint64   `json:"revision"`
	CPUPercent     *float64 `json:"cpuPercent"`
	MemoryBytes    *int64   `json:"memoryBytes"`
	NetworkRxBytes *int64   `json:"networkRxBytes"`
	NetworkTxBytes *int64   `json:"networkTxBytes"`
}

func (m AgentMetrics) valid() bool {
	const maxMetricBytes = int64(1 << 60)
	validBytes := func(n *int64) bool { return n != nil && *n >= 0 && *n <= maxMetricBytes }
	return workloadID.MatchString(m.WorkloadID) && m.Revision > 0 &&
		m.CPUPercent != nil && *m.CPUPercent >= 0 && *m.CPUPercent <= 102400 &&
		validBytes(m.MemoryBytes) && validBytes(m.NetworkRxBytes) && validBytes(m.NetworkTxBytes)
}

// WorkloadDetail 仅为单实例详情附带仍然有效的采样。
type WorkloadDetail struct {
	Workload
	Metrics *WorkloadMetrics `json:"metrics,omitempty"`
}

func (w Workload) confirmedRunning() bool {
	return w.DesiredState == "running" && w.ObservedState == "running" && w.ObservedRevision == w.Revision
}

// Resources 是只允许增加的资源目标，原始 Spec 保持不变以核对容器归属。
type Resources struct {
	CPUMillis int64 `json:"cpuMillis"`
	MemoryMiB int64 `json:"memoryMiB"`
}

func (w Workload) resources() Resources {
	if w.Resources != nil {
		return *w.Resources
	}
	return Resources{CPUMillis: w.Spec.CPUMillis, MemoryMiB: w.Spec.MemoryMiB}
}

// Report 是节点对指定工作负载修订的执行回执。
type Report struct {
	DiskMiB   int64      `json:"diskMiB,omitempty"`
	Revision  uint64     `json:"revision"`
	State     string     `json:"state"`
	Error     string     `json:"error,omitempty"`
	Resources *Resources `json:"resources,omitempty"`
}

type apiError struct {
	Status  int
	Message string
}

func (e *apiError) Error() string   { return e.Message }
func invalid(message string) error  { return &apiError{400, message} }
func conflict(message string) error { return &apiError{409, message} }

var errNotFound = &apiError{404, "resource not found"}

func randomID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b[:])
}
func digest(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])
}

var envKey = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
var workloadID = regexp.MustCompile(`^[a-f0-9]{32}$`)

// imageName 只接受固定 OCI sha256 digest，防止 tag 被重新指向后在节点上运行未审核的镜像。
var imageName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._/:-]{0,400}@sha256:[a-f0-9]{64}$`)
var dataPath = regexp.MustCompile(`^/(?:[A-Za-z0-9_-]+/)*[A-Za-z0-9_-]+$`)

var hostLabel = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?$`)

func validPublicHost(host string) bool {
	if ip := net.ParseIP(host); ip != nil {
		return !ip.IsUnspecified() && !ip.IsMulticast()
	}
	if len(host) > 253 || strings.Trim(host, "0123456789.") == "" {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if !hostLabel.MatchString(label) {
			return false
		}
	}
	return true
}

func validateNode(n Node) error {
	if strings.TrimSpace(n.Name) == "" || len(n.Name) > 100 {
		return invalid("name must contain 1..100 characters")
	}
	if !validPublicHost(n.PublicHost) {
		return invalid("publicHost must be a host name or IP without a scheme or port")
	}
	if n.CPUMillis < 100 || n.CPUMillis > 1_024_000 || n.MemoryMiB < 64 || n.MemoryMiB > 16_777_216 || n.MaxWorkloads < 1 || n.MaxWorkloads > 1000 {
		return invalid("invalid node capacity")
	}
	if n.PortStart < 1024 || n.PortEnd > 65535 || n.PortStart > n.PortEnd {
		return invalid("invalid port range (1024..65535)")
	}
	return nil
}

func validateSpec(s *Spec) error {
	if s.DiskMiB < 0 || s.DiskMiB > 16_777_216 {
		return invalid("invalid data volume quota")
	}
	if s.BackupLimit < 0 || s.BackupLimit > 20 {
		return invalid("backupLimit must be between 0 and 20")
	}
	if strings.TrimSpace(s.Name) == "" || len(s.Name) > 100 {
		return invalid("name must contain 1..100 characters")
	}
	if (s.NodeID == "") == (s.ClusterID == "") {
		return invalid("provide exactly one of nodeId or clusterId")
	}
	if !imageName.MatchString(s.Image) {
		return invalid("invalid image reference")
	}
	if s.CPUMillis < 100 || s.CPUMillis > 1_024_000 || s.MemoryMiB < 64 || s.MemoryMiB > 16_777_216 {
		return invalid("invalid workload resources")
	}
	if !dataPath.MatchString(s.DataPath) {
		return invalid("dataPath must be a dedicated absolute container directory")
	}
	for _, reserved := range []string{"/proc", "/sys", "/dev", "/etc"} {
		if s.DataPath == reserved || strings.HasPrefix(s.DataPath, reserved+"/") {
			return invalid("dataPath overlaps a system directory")
		}
	}
	if len(s.Ports) > 16 || len(s.Env) > 100 || len(s.Command) > 100 {
		return invalid("too many ports, environment variables or arguments")
	}
	for key, value := range s.Env {
		if !envKey.MatchString(key) || len(value) > 8192 || strings.ContainsRune(value, 0) {
			return invalid("invalid environment variable")
		}
	}
	for _, arg := range s.Command {
		if len(arg) > 8192 || strings.ContainsRune(arg, 0) {
			return invalid("invalid command argument")
		}
	}
	seen := map[string]bool{}
	for i := range s.Ports {
		p := &s.Ports[i]
		if p.Protocol == "" {
			p.Protocol = "tcp"
		}
		if (p.Protocol != "tcp" && p.Protocol != "udp") || p.HostPort != 0 {
			return invalid("ports require tcp/udp and no hostPort")
		}
		if p.SamePort {
			if _, set := s.Env["SERVER_PORT"]; i != 0 || p.ContainerPort != 0 || set || len(s.Env) >= 100 {
				return invalid("samePort requires the first port, no containerPort and a free SERVER_PORT environment slot")
			}
			continue
		}
		if p.ContainerPort < 1 || p.ContainerPort > 65535 {
			return invalid("invalid containerPort")
		}
		key := fmt.Sprintf("%d/%s", p.ContainerPort, p.Protocol)
		if seen[key] {
			return invalid("duplicate container port")
		}
		seen[key] = true
	}
	encoded, err := json.Marshal(s)
	if err != nil {
		return err
	}
	if len(encoded) > 1<<20 {
		return invalid("encoded specification exceeds 1 MiB")
	}
	return nil
}

func statusOf(err error) int {
	var e *apiError
	if errors.As(err, &e) {
		return e.Status
	}
	return 500
}
