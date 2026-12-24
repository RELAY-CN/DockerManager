package control

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestMetricsHeartbeatAndReservation(t *testing.T) {
	s, _ := fixture(t)
	now := time.Now().UTC()
	s.now = func() time.Time { return now }
	n, token := nodeFixture(t, s, 2)
	other, otherToken := nodeFixture(t, s, 2)
	w, err := s.CreateWorkload("create", specFixture(n))
	if err != nil {
		t.Fatal(err)
	}
	cfg := HTTPConfig{AdminToken: strings.Repeat("a", 32), ServiceToken: strings.Repeat("s", 32), PublicURL: "http://localhost"}
	h, err := Handler(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	request := func(method, path, credential string, body any, want int) []byte {
		t.Helper()
		data, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(method, "https://panel.example/api/v1/"+path, bytes.NewReader(data))
		req.Header.Set("Content-Type", "application/json")
		if strings.HasPrefix(path, "agent/") {
			signNodeTest(t, h, req, credential, data, s.now())
		} else {
			req.Header.Set("Authorization", "Bearer "+credential)
		}
		resp := httptest.NewRecorder()
		h.ServeHTTP(resp, req)
		if resp.Code != want {
			t.Fatalf("%s: want %d, got %d %s", path, want, resp.Code, resp.Body.String())
		}
		return resp.Body.Bytes()
	}
	assertMetrics := func(want bool) {
		t.Helper()
		var result struct {
			Metrics *struct {
				CPUPercent                                  float64
				MemoryBytes, NetworkRxBytes, NetworkTxBytes int64
				SampledAt                                   time.Time
			}
		}
		if err := json.Unmarshal(request("GET", "workloads/"+w.ID, cfg.ServiceToken, nil, 200), &result); err != nil {
			t.Fatal(err)
		}
		got := result.Metrics
		if (got != nil) != want || got != nil && (got.CPUPercent != 120.5 || got.MemoryBytes != 2048 ||
			got.NetworkRxBytes != 0 || got.NetworkTxBytes != 42 || !got.SampledAt.Equal(now)) {
			t.Fatalf("want metrics %v, got %+v", want, got)
		}
	}
	body := map[string]any{"ready": true, "resourceReports": true, "migrationSupported": true, "powerActions": true}
	const heartbeat = "agent/heartbeat"
	if !bytes.Contains(request("POST", heartbeat, token, body, 200), []byte(`"metricsSupported":true`)) {
		t.Fatal("no metrics negotiation on legacy heartbeat")
	}
	sample := map[string]any{"workloadId": w.ID, "revision": 1, "cpuPercent": 120.5, "memoryBytes": 2048, "networkRxBytes": 0, "networkTxBytes": 42}
	body["metrics"] = []any{sample}
	for _, key := range []string{"cpuPercent", "memoryBytes", "networkRxBytes", "networkTxBytes"} {
		value := sample[key]
		delete(sample, key)
		request("POST", heartbeat, token, body, 400)
		sample[key] = nil
		request("POST", heartbeat, token, body, 400)
		sample[key] = value
	}
	request("POST", heartbeat, token, body, 200)
	assertMetrics(false)
	if _, err = s.Report(n.ID, w.ID, Report{Revision: 1, State: "running"}); err != nil {
		t.Fatal(err)
	}
	request("POST", heartbeat, otherToken, body, 200)
	assertMetrics(false)
	request("POST", heartbeat, token, body, 200)
	assertMetrics(true)
	body["metrics"] = []any{sample, sample}
	request("POST", heartbeat, token, body, 400)
	delete(body, "metrics")
	body["engineId"] = "engine-" + n.ID
	if !bytes.Contains(request("POST", "agent/register", token, body, 200), []byte(`"metricsSupported":true`)) {
		t.Fatal("no metrics negotiation on registration")
	}
	assertMetrics(false)
	delete(body, "engineId")
	body["metrics"] = []any{sample}
	request("POST", heartbeat, token, body, 200)
	assertMetrics(true)
	for _, path := range []string{"agent/workloads", "agent/workloads/" + w.ID} {
		if bytes.Contains(request("GET", path, token, nil, 200), []byte(`"metrics"`)) {
			t.Fatalf("unexpected metrics on %s", path)
		}
	}
	now = now.Add(31 * time.Second)
	assertMetrics(false)
	request("POST", heartbeat, token, body, 200)
	assertMetrics(true)
	delete(body, "metrics")
	request("POST", heartbeat, token, body, 200)
	assertMetrics(false)
	body["metrics"] = []any{sample}
	sample["memoryBytes"] = -1
	request("POST", heartbeat, token, body, 400)
	sample["memoryBytes"] = 2048
	request("POST", heartbeat, token, body, 200)
	assertMetrics(true)
	for _, report := range []Report{{Revision: 1, State: "error", Error: "unavailable"}, {Revision: 1, State: "running"}} {
		if _, err = s.Report(n.ID, w.ID, report); err != nil {
			t.Fatal(err)
		}
		assertMetrics(false)
	}
	request("POST", heartbeat, token, body, 200)
	assertMetrics(true)
	if _, err = s.SetState("restart", w.ID, "restart"); err != nil {
		t.Fatal(err)
	}
	assertMetrics(false)
	if _, err = s.Report(n.ID, w.ID, Report{Revision: 2, State: "running"}); err != nil {
		t.Fatal(err)
	}
	assertMetrics(false)
	request("POST", heartbeat, token, body, 200)
	assertMetrics(false)
	sample["revision"] = 2
	request("POST", heartbeat, token, body, 200)
	assertMetrics(true)
	if _, err = s.StartMigration(MigrationRequest{WorkloadID: w.ID, SourceNodeID: n.ID, TargetNodeID: other.ID, Revision: 2, RequestID: "move"}); err != nil {
		t.Fatal(err)
	}
	assertMetrics(false)
	var nodes []struct{ FreePorts int }
	if err = json.Unmarshal(request("GET", "nodes", cfg.ServiceToken, nil, 200), &nodes); err != nil || len(nodes) != 2 || nodes[0].FreePorts != 10 || nodes[1].FreePorts != 10 {
		t.Fatalf("expected one port reserved on both nodes, got %+v, %v", nodes, err)
	}
}

func TestMetricsConcurrentReadsAndDisable(t *testing.T) {
	s, _ := fixture(t)
	n, _ := nodeFixture(t, s, 1)
	w, err := s.CreateWorkload("create", specFixture(n))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Report(n.ID, w.ID, Report{Revision: 1, State: "running"}); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cpu, memory, zero := float64(i), int64(i), int64(0)
			sample := AgentMetrics{WorkloadID: w.ID, Revision: 1, CPUPercent: &cpu, MemoryBytes: &memory, NetworkRxBytes: &zero, NetworkTxBytes: &zero}
			if _, err := s.Heartbeat(n.ID, true, true, true, true, sample); err != nil {
				t.Error(err)
			}
			detail, err := s.WorkloadDetail(w.ID)
			if err != nil || (detail.Metrics != nil && detail.Metrics.CPUPercent != float64(detail.Metrics.MemoryBytes)) {
				t.Errorf("inconsistent snapshot: %+v %v", detail.Metrics, err)
			}
		}()
	}
	wg.Wait()
	if detail, err := s.WorkloadDetail(w.ID); err != nil || detail.Metrics == nil {
		t.Fatalf("lost last heartbeat: %v", err)
	}
	if _, err = s.EnableNode(n.ID, false); err != nil {
		t.Fatal(err)
	}
	if detail, err := s.WorkloadDetail(w.ID); err != nil || detail.Metrics != nil {
		t.Fatalf("disabled node: %+v %v", detail.Metrics, err)
	}
}

func TestExhaustedPortsAreExplicitUntilDeletionConfirmed(t *testing.T) {
	s, _ := fixture(t)
	n, _ := nodeFixture(t, s, 2)
	spec := specFixture(n)
	for len(spec.Ports) < 11 {
		spec.Ports = append(spec.Ports, Port{ContainerPort: 9000 + len(spec.Ports), Protocol: "tcp"})
	}
	w, err := s.CreateWorkload("create", spec)
	if err != nil {
		t.Fatal(err)
	}
	w, err = s.SetState("delete", w.ID, "deleted")
	if err != nil {
		t.Fatal(err)
	}
	nodes, err := s.Nodes()
	if err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(nodes)
	if err != nil || !bytes.Contains(data, []byte(`"freePorts":0`)) {
		t.Fatalf("missing zero: %s %v", data, err)
	}
	if _, err = s.CreateWorkload("other", specFixture(n)); statusOf(err) != 409 {
		t.Fatalf("port reused: %v", err)
	}
	if _, err = s.Report(n.ID, w.ID, Report{Revision: w.Revision, State: "deleted"}); err != nil {
		t.Fatal(err)
	}
	if nodes, err = s.Nodes(); err != nil || nodes[0].FreePorts != 11 {
		t.Fatalf("ports not released: %+v %v", nodes, err)
	}
}
