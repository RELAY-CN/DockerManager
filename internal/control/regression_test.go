package control

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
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
	n, _ := nodeFixture(t, s, 10)
	for i := 0; i < 5; i++ {
		spec := specFixture(n)
		spec.CPUMillis = 100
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
	for {
		page, err := s.AgentPage(n.ID, after)
		if err != nil {
			t.Fatal(err)
		}
		encoded, _ := json.Marshal(page)
		if len(encoded) >= 16<<20 {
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
	if len(seen) != 5 {
		t.Fatalf("expected 5 across pages, got %d", len(seen))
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
	if _, err := s.Register(other.ID, "engine-"+n.ID, true); statusOf(err) != 409 {
		t.Fatalf("expected duplicate engine rejected: %v", err)
	}
}
