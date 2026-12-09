package control

import (
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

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

func TestCredentialIsolationAndDisable(t *testing.T) {
	s, _ := fixture(t)
	n, token := nodeFixture(t, s, 1)
	id, err := s.AuthNode(token)
	if err != nil || id != n.ID {
		t.Fatal("credential must resolve its own node")
	}
	if _, err = s.AuthNode("wrong"); statusOf(err) != 401 {
		t.Fatalf("expected unauthorized, got %v", err)
	}
	if _, err = s.EnableNode(n.ID, false); err != nil {
		t.Fatal(err)
	}
	if _, err = s.AuthNode(token); statusOf(err) != 401 {
		t.Fatalf("expected revoked access, got %v", err)
	}
}
