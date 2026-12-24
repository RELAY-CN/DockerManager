package control

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"

	bolt "go.etcd.io/bbolt"
)

func TestClusterEditOnlyChangesFutureScheduling(t *testing.T) {
	s, _ := fixture(t)
	first, _ := nodeFixture(t, s, 2)
	second, _ := nodeFixture(t, s, 2)
	cfg := HTTPConfig{AdminToken: strings.Repeat("a", 32), ServiceToken: strings.Repeat("s", 32), PublicURL: "https://panel.example"}
	h, err := Handler(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	c, err := s.CreateCluster(Cluster{Name: "A", Members: []Member{{NodeID: first.ID, Weight: 1}}})
	if err != nil {
		t.Fatal(err)
	}
	spec := specFixture(first)
	spec.NodeID, spec.ClusterID = "", c.ID
	old, err := s.CreateWorkload("old", spec)
	if err != nil || old.NodeID != first.ID {
		t.Fatal(old, err)
	}
	edit := func(id, token string, body any) int {
		data, _ := json.Marshal(body)
		req := httptest.NewRequest("PUT", "/api/v1/clusters/"+id, bytes.NewReader(data))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+token)
		resp := httptest.NewRecorder()
		h.ServeHTTP(resp, req)
		return resp.Code
	}
	member := Member{NodeID: second.ID, Weight: 3, Priority: -2}
	body := map[string]any{"name": "B", "members": []Member{member}}
	if got := edit(c.ID, cfg.AdminToken, body); got != 400 {
		t.Fatalf("missing revision: got %d", got)
	}
	body["expectedRevision"] = 1
	if got := edit(c.ID, cfg.ServiceToken, body); got != 401 {
		t.Fatalf("service edit: got %d", got)
	}
	for _, invalid := range [][]Member{nil, {member, member}, {{NodeID: first.ID}}, {{NodeID: first.ID, Weight: 1, Priority: 1001}}} {
		body["members"] = invalid
		if got := edit(c.ID, cfg.AdminToken, body); got != 400 {
			t.Fatalf("invalid members: got %d", got)
		}
	}
	body["members"] = []Member{member}
	results := make(chan int, 2)
	for range 2 {
		go func() { results <- edit(c.ID, cfg.AdminToken, body) }()
	}
	a, b := <-results, <-results
	if !(a == 200 && b == 409 || a == 409 && b == 200) {
		t.Fatalf("concurrent edits: got %d, %d", a, b)
	}
	groups, err := s.Clusters()
	if err != nil || len(groups) != 1 || groups[0].Name != "B" || len(groups[0].Members) != 1 || groups[0].Members[0] != member {
		t.Fatal(groups, err)
	}
	if again, err := s.CreateWorkload("old", spec); err != nil || again.ID != old.ID || again.NodeID != first.ID {
		t.Fatal(again, err)
	}
	if next, err := s.CreateWorkload("new", spec); err != nil || next.NodeID != second.ID {
		t.Fatal(next, err)
	}
	// 升级前的记录没有 revision，首次编辑必须显式传 0。
	if err := s.store.db.Update(func(tx *bolt.Tx) error {
		return put(tx, "clusters", "legacy", map[string]any{"id": "legacy", "name": "A", "members": c.Members})
	}); err != nil {
		t.Fatal(err)
	}
	body["expectedRevision"] = 0
	if edit("legacy", cfg.AdminToken, body) != 200 || edit("legacy", cfg.AdminToken, body) != 409 {
		t.Fatal("legacy cluster update did not enforce the initial revision")
	}
}
