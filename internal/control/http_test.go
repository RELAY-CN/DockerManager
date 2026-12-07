package control

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHTTPAuthenticationAndLifecycle(t *testing.T) {
	s, _ := fixture(t)
	admin := strings.Repeat("a", 32)
	service := strings.Repeat("s", 32)
	h, err := Handler(s, HTTPConfig{AdminToken: admin, ServiceToken: service, PublicURL: "http://localhost:8080"})
	if err != nil {
		t.Fatal(err)
	}
	request := func(method, path, token string, body any) *httptest.ResponseRecorder {
		b, _ := json.Marshal(body)
		r := httptest.NewRequest(method, path, bytes.NewReader(b))
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Idempotency-Key", "http-order")
		if token != "" {
			r.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	if r := request("GET", "/api/v1/nodes", "", nil); r.Code != 401 {
		t.Fatalf("expected 401 got %d", r.Code)
	}
	if r := request("POST", "/api/v1/nodes", service, Node{}); r.Code != 401 {
		t.Fatalf("service must not administer nodes: %d", r.Code)
	}
	n, token := nodeFixture(t, s, 2)
	if r := request("GET", "/api/v1/workloads", token, nil); r.Code != 401 {
		t.Fatalf("node must not access service API: %d", r.Code)
	}
	r := request("POST", "/api/v1/workloads", service, specFixture(n))
	if r.Code != 202 {
		t.Fatalf("expected 202 got %d %s", r.Code, r.Body.String())
	}
	var created Workload
	if err = json.Unmarshal(r.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	r = request("GET", "/api/v1/agent/workloads", token, nil)
	if r.Code != 200 || !strings.Contains(r.Body.String(), created.ID) {
		t.Fatalf("expected assigned workload: %d %s", r.Code, r.Body.String())
	}
	r = request("POST", "/api/v1/agent/workloads/"+created.ID+"/report", token, Report{Revision: 1, State: "running"})
	if r.Code != 200 {
		t.Fatalf("expected report accepted: %d %s", r.Code, r.Body.String())
	}
	r = request("GET", "/api/v1/workloads/"+created.ID, service, nil)
	var result Workload
	json.Unmarshal(r.Body.Bytes(), &result)
	if result.ObservedState != "running" {
		t.Fatal("expected reported running state")
	}
	_, otherToken := nodeFixture(t, s, 2)
	if r = request("GET", "/api/v1/agent/workloads/"+created.ID, otherToken, nil); r.Code != 404 {
		t.Fatal("node read another node's workload")
	}
	if r = request("POST", "/api/v1/workloads/cancel-creation", token, map[string]string{}); r.Code != 401 {
		t.Fatal("node cancelled service creation")
	}
	if r = request("POST", "/api/v1/workloads/cancel-creation", admin, map[string]string{}); r.Code != 200 {
		t.Fatal(r.Body.String())
	}
	current, _ := s.Workload(created.ID)
	if current.DesiredState != "running" {
		t.Fatal("admin key crossed service scope")
	}
	if r = request("POST", "/api/v1/workloads/cancel-creation", service, map[string]string{}); r.Code != 200 {
		t.Fatal(r.Body.String())
	}
	if r = request("POST", "/api/v1/workloads", service, specFixture(n)); r.Code != 409 {
		t.Fatal("cancelled create replay accepted")
	}
}

func TestSessionOriginAndStrictJSON(t *testing.T) {
	s, _ := fixture(t)
	admin := strings.Repeat("a", 32)
	h, err := Handler(s, HTTPConfig{AdminToken: admin, ServiceToken: strings.Repeat("s", 32), PublicURL: "https://PANEL.example:443/"})
	if err != nil {
		t.Fatal(err)
	}
	login := func(origin string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/api/v1/session", strings.NewReader(`{"token":"`+admin+`"}`))
		r.Header.Set("Origin", origin)
		r.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	if w := login("https://evil.example"); w.Code != 403 {
		t.Fatal("cross-origin login accepted")
	}
	w := login("https://panel.example")
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	cookies := w.Result().Cookies()
	if len(cookies) != 1 || !cookies[0].HttpOnly || !cookies[0].Secure || cookies[0].SameSite != http.SameSiteStrictMode {
		t.Fatal("unsafe session cookie")
	}
	r := httptest.NewRequest("POST", "/api/v1/clusters", strings.NewReader(`{}`))
	r.AddCookie(cookies[0])
	r.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 403 {
		t.Fatalf("expected write origin check, got %d", w.Code)
	}
	r = httptest.NewRequest("POST", "/api/v1/workloads", strings.NewReader(`{"privileged":true}`))
	r.Header.Set("Authorization", "Bearer "+admin)
	r.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 400 {
		t.Fatalf("expected unknown field rejected, got %d", w.Code)
	}
}
