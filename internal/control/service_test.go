package control

import (
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestSamePortAndNodeNetwork(t *testing.T) {
	s, _ := fixture(t)
	n, _ := nodeFixture(t, s, 3)
	spec := specFixture(n)
	spec.Env = map[string]string{"MODE": "test"}
	spec.Ports = []Port{{SamePort: true}, {ContainerPort: 25000}}
	w, err := s.CreateWorkload("mixed", spec)
	if err != nil {
		t.Fatal(err)
	}
	dynamic, fixed := w.Spec.Ports[0], w.Spec.Ports[1]
	if dynamic.HostPort != 25001 || dynamic.ContainerPort != 25001 || fixed.ContainerPort != 25000 || fixed.HostPort != 25000 ||
		w.Spec.Env["SERVER_PORT"] != "25001" || w.Spec.Env["MODE"] != "test" || len(spec.Env) != 1 || spec.Ports[0].ContainerPort != 0 {
		t.Fatalf("invalid mappings or mutated input: %+v %+v", w.Spec, spec)
	}
	if replay, err := s.CreateWorkload("mixed", spec); err != nil || replay.ID != w.ID {
		t.Fatal(replay, err)
	}
	for _, ports := range [][]Port{
		{{SamePort: true, ContainerPort: 5123}}, {{SamePort: true, HostPort: 11111}},
		{{ContainerPort: 5123}, {SamePort: true}}, {{SamePort: true}, {SamePort: true}},
	} {
		spec.Ports = ports
		if err := validateSpec(&spec); statusOf(err) != 400 {
			t.Fatalf("invalid mapping allowed: %+v", ports)
		}
	}
	spec.Ports = []Port{{SamePort: true}}
	spec.Env["SERVER_PORT"] = "5123"
	if err := validateSpec(&spec); statusOf(err) != 400 {
		t.Fatal("accepted conflicting SERVER_PORT")
	}
	for _, host := range []string{"0.0.0.0", "::", "a..b", "bad\thost", "https://game", "game:80", "-game", "999.1.1.1"} {
		n.PublicHost = host
		if err := validateNode(n); statusOf(err) != 400 {
			t.Errorf("accepted invalid host %q", host)
		}
	}
}

func fixture(t *testing.T) (*Service, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "state.db")
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	service := NewService(store)
	return service, path
}
func nodeFixture(t *testing.T, s *Service, slots int) (Node, string) {
	t.Helper()
	n, token, err := s.CreateNode(Node{Name: "test", PublicHost: "node.example", CPUMillis: 4000, MemoryMiB: 4096, MaxWorkloads: slots, PortStart: 25000, PortEnd: 25010, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Register(n.ID, "engine-"+n.ID, true, true, true, true); err != nil {
		t.Fatal(err)
	}
	return n, token
}
func specFixture(n Node) Spec {
	return Spec{Name: "game", NodeID: n.ID, Image: "alpine@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", CPUMillis: 1000, MemoryMiB: 512, DataPath: "/data", Ports: []Port{{ContainerPort: 25565, Protocol: "tcp"}}}
}

func TestReservationIsAtomicAndSurvivesRestart(t *testing.T) {
	s, path := fixture(t)
	n, _ := nodeFixture(t, s, 1)
	spec := specFixture(n)
	var wg sync.WaitGroup
	results := make(chan error, 20)
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, e := s.CreateWorkload(fmt.Sprintf("request-%d", i), spec)
			results <- e
		}(i)
	}
	wg.Wait()
	close(results)
	success := 0
	for e := range results {
		if e == nil {
			success++
		} else if statusOf(e) != 409 {
			t.Fatal(e)
		}
	}
	if success != 1 {
		t.Fatalf("expected 1 reservation, got %d", success)
	}
	s.store.Close()
	reopened, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	s = NewService(reopened)
	items, err := s.Workloads("")
	if err != nil || len(items) != 1 {
		t.Fatalf("expected persisted workload: %v %v", items, err)
	}
	if _, err = s.CreateWorkload("after-restart", spec); statusOf(err) != 409 {
		t.Fatalf("expected capacity conflict, got %v", err)
	}
}

func TestIdempotencyAndReports(t *testing.T) {
	s, _ := fixture(t)
	n, _ := nodeFixture(t, s, 2)
	other, _ := nodeFixture(t, s, 1)
	spec := specFixture(n)
	w, err := s.CreateWorkload("order-1", spec)
	if err != nil {
		t.Fatal(err)
	}
	replay, err := s.CreateWorkload("order-1", spec)
	if err != nil || replay.ID != w.ID {
		t.Fatalf("expected original workload, got %v %v", replay, err)
	}
	spec.MemoryMiB = 1024
	if _, err = s.CreateWorkload("order-1", spec); statusOf(err) != 409 {
		t.Fatalf("expected changed-body conflict, got %v", err)
	}
	if _, err = s.Report(other.ID, w.ID, Report{Revision: 1, State: "running"}); statusOf(err) != 404 {
		t.Fatalf("expected node isolation, got %v", err)
	}
	if _, err = s.Report(n.ID, w.ID, Report{Revision: 1, State: "deleted"}); statusOf(err) != 409 {
		t.Fatalf("expected desired-state conflict, got %v", err)
	}
	if _, err = s.Report(n.ID, w.ID, Report{Revision: 1, State: "running"}); err != nil {
		t.Fatal(err)
	}
	w, err = s.SetState("delete-1", w.ID, "deleted")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Report(n.ID, w.ID, Report{Revision: 1, State: "running"}); statusOf(err) != 409 {
		t.Fatalf("expected stale conflict, got %v", err)
	}
	if _, err = s.Report(n.ID, w.ID, Report{Revision: w.Revision, State: "deleted"}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.CreateWorkload("order-2", spec); err != nil {
		t.Fatal(err)
	}
}

func TestSchedulingPriorityWeightsAndStaleHeartbeat(t *testing.T) {
	s, _ := fixture(t)
	low, _ := nodeFixture(t, s, 10)
	high, _ := nodeFixture(t, s, 10)
	c, err := s.CreateCluster(Cluster{Name: "pool", Members: []Member{{NodeID: low.ID, Priority: 0, Weight: 100}, {NodeID: high.ID, Priority: 1, Weight: 1}}})
	if err != nil {
		t.Fatal(err)
	}
	spec := specFixture(low)
	spec.NodeID = ""
	spec.ClusterID = c.ID
	w, err := s.CreateWorkload("prefer-high", spec)
	if err != nil || w.NodeID != high.ID {
		t.Fatalf("expected high priority, got %s %v", w.NodeID, err)
	}
	s.now = func() time.Time { return time.Now().Add(time.Minute) }
	if _, err = s.CreateWorkload("expired", spec); statusOf(err) != 409 {
		t.Fatalf("expected stale rejection, got %v", err)
	}
	for _, tc := range []struct {
		draw int64
		want string
	}{{0, low.ID}, {1, high.ID}, {3, high.ID}} {
		picked := weighted([]candidate{{node: low, weight: 1}, {node: high, weight: 3}}, tc.draw)
		if picked.node.ID != tc.want {
			t.Fatalf("draw %d expected %s got %s", tc.draw, tc.want, picked.node.ID)
		}
	}
}

func TestClusterSharesCapacityAndKeepsAssignedWorkloads(t *testing.T) {
	s, _ := fixture(t)
	first, _ := nodeFixture(t, s, 1)
	second, _ := nodeFixture(t, s, 1)
	reserve, _ := nodeFixture(t, s, 1)
	primary := []Member{{NodeID: first.ID, Priority: 10, Weight: 1}, {NodeID: second.ID, Priority: 10, Weight: 3}}
	shared, err := s.CreateCluster(Cluster{Name: "shared", Members: primary})
	if err != nil {
		t.Fatal(err)
	}
	pool, err := s.CreateCluster(Cluster{Name: "pool", Members: append(primary, Member{NodeID: reserve.ID, Priority: 9, Weight: 10000})})
	if err != nil {
		t.Fatal(err)
	}
	spec := specFixture(first)
	spec.NodeID, spec.ClusterID = "", pool.ID
	one, err := s.CreateWorkload("one", spec)
	if err != nil || (one.NodeID != first.ID && one.NodeID != second.ID) {
		t.Fatalf("expected a high priority node, got %s, %v", one.NodeID, err)
	}
	// 不依赖首次随机结果，另一组只能使用剩余的高优先级节点。
	other := spec
	other.ClusterID = shared.ID
	two, err := s.CreateWorkload("two", other)
	if err != nil || two.NodeID == one.NodeID || (two.NodeID != first.ID && two.NodeID != second.ID) {
		t.Fatalf("expected the other shared node, got %s, %v", two.NodeID, err)
	}
	three, err := s.CreateWorkload("three", spec)
	if err != nil || three.NodeID != reserve.ID {
		t.Fatalf("expected lower priority after both slots filled, got %s, %v", three.NodeID, err)
	}
	if _, err := s.CreateWorkload("four", spec); statusOf(err) != 409 {
		t.Fatalf("expected all groups full, got %v", err)
	}
	if again, err := s.CreateWorkload("one", spec); err != nil || again.ID != one.ID || again.NodeID != one.NodeID {
		t.Fatalf("order retry changed allocation: %+v, %v", again, err)
	}
}
