package control

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

func TestStaticPanelAndAPIFallback(t *testing.T) {
	s, _ := fixture(t)
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "index.html"), []byte("panel"), 0600); err != nil {
		t.Fatal(err)
	}
	h, err := Handler(s, HTTPConfig{AdminToken: strings.Repeat("a", 32), ServiceToken: strings.Repeat("s", 32), PublicURL: "http://localhost", WebDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		path   string
		status int
	}{{"/", 200}, {"/api/v1/unknown", 404}} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", tc.path, nil))
		if w.Code != tc.status {
			t.Fatalf("%s expected %d got %d", tc.path, tc.status, w.Code)
		}
	}
}

func TestAgentPagingAndDisabledTransaction(t *testing.T) {
	s, _ := fixture(t)
	// 大规格编码在模拟器的竞态检测下可能超过心跳期限，分页测试固定节点在线时间。
	now := time.Now().UTC()
	s.now = func() time.Time { return now }
	n, _ := nodeFixture(t, s, 20)
	for i := 0; i < 12; i++ {
		spec := specFixture(n)
		spec.CPUMillis = 100
		spec.MemoryMiB = 64
		spec.Ports = nil
		spec.Env = map[string]string{}
		for j := 0; j < 20; j++ {
			spec.Env[fmt.Sprintf("KEY_%d", j)] = strings.Repeat("<&>", 2000)
		}
		if _, err := s.CreateWorkload(fmt.Sprint(i), spec); err != nil {
			t.Fatal(err)
		}
	}
	after := ""
	seen := map[string]bool{}
	pages := 0
	for {
		page, err := s.AgentPage(n.ID, after)
		if err != nil {
			t.Fatal(err)
		}
		pages++
		encoded, err := json.Marshal(page)
		if err != nil {
			t.Fatal(err)
		}
		if len(encoded) >= 8<<20 {
			t.Fatal("page exceeds Agent response bound")
		}
		for _, w := range page.Items {
			if seen[w.ID] {
				t.Fatal("duplicate page item")
			}
			seen[w.ID] = true
		}
		if page.Next == "" {
			break
		}
		after = page.Next
	}
	if len(seen) != 12 || pages < 2 {
		t.Fatalf("expected 12 items across multiple pages, got %d items in %d pages", len(seen), pages)
	}
	page, _ := s.AgentPage(n.ID, "")
	s.EnableNode(n.ID, false)
	if _, err := s.AgentPage(n.ID, ""); statusOf(err) != 403 {
		t.Fatal("disabled node could fetch")
	}
	if _, err := s.Report(n.ID, page.Items[0].ID, Report{Revision: 1, State: "running"}); statusOf(err) != 403 {
		t.Fatal("disabled node could report")
	}
}

func TestAgentPageCountLimit(t *testing.T) {
	s, _ := fixture(t)
	n, _ := nodeFixture(t, s, 1)
	// 直接构造分页数据，避免将存储读取边界测试耦合到调度容量。
	if err := s.store.db.Update(func(tx *bolt.Tx) error {
		for i := 0; i < 205; i++ {
			id := fmt.Sprintf("%032x", i)
			if err := put(tx, "workloads", id, Workload{ID: id, NodeID: n.ID, DesiredState: "running"}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	after := ""
	seen := map[string]bool{}
	for pageNumber, want := range []int{100, 100, 5} {
		page, err := s.AgentPage(n.ID, after)
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Items) != want {
			t.Fatalf("page %d expected %d items, got %d", pageNumber, want, len(page.Items))
		}
		for _, w := range page.Items {
			if seen[w.ID] {
				t.Fatal("duplicate page item")
			}
			seen[w.ID] = true
		}
		if pageNumber < 2 && page.Next != page.Items[len(page.Items)-1].ID {
			t.Fatal("continuation must resume after the last returned item")
		}
		after = page.Next
	}
	if len(seen) != 205 || after != "" {
		t.Fatalf("expected all 205 items and no continuation, got %d items and %q", len(seen), after)
	}
}

func TestRejectReservedDescendantsAndDuplicateEngine(t *testing.T) {
	s, _ := fixture(t)
	n, _ := nodeFixture(t, s, 2)
	other, _ := nodeFixture(t, s, 2)
	for _, path := range []string{"/etc/game", "/proc/game", "/sys/game", "/dev/game"} {
		spec := specFixture(n)
		spec.DataPath = path
		if _, err := s.CreateWorkload(path, spec); statusOf(err) != 400 {
			t.Fatalf("expected invalid path %s: %v", path, err)
		}
	}
	if _, err := s.Register(other.ID, "engine-"+n.ID, true, true, true, true); statusOf(err) != 409 {
		t.Fatalf("expected duplicate engine rejected: %v", err)
	}
}
