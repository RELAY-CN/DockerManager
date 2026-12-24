package control

import (
	"bytes"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	bolt "go.etcd.io/bbolt"
)

func serveNode(h http.Handler, r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func signNodeTest(t *testing.T, h http.Handler, r *http.Request, token string, data []byte, now time.Time) {
	t.Helper()
	parts := strings.Split(token, "_")
	if len(parts) != 3 || parts[0] != "dm2" {
		t.Fatal("expected a per-node signing credential")
	}
	seed, err := hex.DecodeString(parts[2])
	if err != nil || len(seed) != ed25519.SeedSize {
		t.Fatal("invalid credential seed")
	}
	discovery := serveNode(h, httptest.NewRequest("GET", "https://panel.example/api/v1/agent/challenge", nil))
	epoch := discovery.Header().Get("X-DM-Epoch")
	if discovery.Code != 200 || len(epoch) != 32 {
		t.Fatal("missing server challenge", discovery.Code)
	}
	prefix := "DM2 " + strings.Join([]string{parts[1], epoch, strconv.FormatInt(now.Unix(), 10), randomID()}, ":")
	message := strings.Join([]string{prefix, r.Method, r.URL.RequestURI(), r.Header.Get("Content-Type"),
		r.Header.Get("X-DM-Backups"), r.Header.Get("X-DM-Disk-MiB"), digest(string(data))}, "\n")
	signature := ed25519.Sign(ed25519.NewKeyFromSeed(seed), []byte(message))
	r.Header.Set("Authorization", prefix+":"+hex.EncodeToString(signature))
}

func TestNodeRequestsRequireTLSAndSingleUseSignature(t *testing.T) {
	s, _ := fixture(t)
	_, token := nodeFixture(t, s, 2)
	cfg := HTTPConfig{AdminToken: randomID(), ServiceToken: randomID(), PublicURL: "https://panel.example"}
	cfg.TrustedProxies, _ = ParseTrustedProxies("127.0.0.1/32,192.0.2.0/24")
	h, err := Handler(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	const path = "/api/v1/agent/workloads"
	const base = "https://panel.example"
	r := httptest.NewRequest("GET", path, nil)
	r.Header.Set("Authorization", "Bearer "+token)
	if got := serveNode(h, r).Code; got != 403 {
		t.Fatal("HTTP", got)
	}
	r = httptest.NewRequest("GET", base+path, nil)
	r.Header.Set("Authorization", "Bearer "+token)
	if got := serveNode(h, r).Code; got != 401 {
		t.Fatal("Bearer", got)
	}
	now := time.Now()
	s.now = func() time.Time { return now }
	signed := func(at time.Time) *http.Request {
		req := httptest.NewRequest("GET", base+path, nil)
		signNodeTest(t, h, req, token, nil, at)
		return req
	}
	for _, seconds := range []int{-31, 31} {
		if got := serveNode(h, signed(now.Add(time.Duration(seconds)*time.Second))).Code; got != 401 {
			t.Fatal("timestamp outside the window", got)
		}
	}
	r = signed(now)
	r.TLS = nil
	r.Header.Set("X-Forwarded-Proto", "https")
	if got := serveNode(h, r).Code; got != 403 {
		t.Fatal("remote proxy", got)
	}
	r.RemoteAddr = "127.0.0.1:9000"
	r.Header.Add("X-Forwarded-Proto", "https")
	if got := serveNode(h, r).Code; got != 403 {
		t.Fatal("duplicate proto", got)
	}
	r.Header.Set("X-Forwarded-Proto", "https")
	if got := serveNode(h, r).Code; got != 200 {
		t.Fatal("local TLS proxy", got)
	}

	r = signed(now.Add(30 * time.Second))
	results := make(chan int, 16)
	for range cap(results) {
		go func() { results <- serveNode(h, r.Clone(r.Context())).Code }()
	}
	accepted := 0
	for range cap(results) {
		switch code := <-results; code {
		case 200:
			accepted++
		case 401:
		default:
			t.Fatal("unexpected result", code)
		}
	}
	if accepted != 1 {
		t.Fatal("concurrent accept count", accepted)
	}
	now = now.Add(60 * time.Second)
	if got := serveNode(h, r).Code; got != 401 {
		t.Fatal("duplicate within window", got)
	}
	old := signed(now)
	restarted, err := Handler(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if got := serveNode(restarted, old).Code; got != 401 {
		t.Fatal("previous process epoch", got)
	}
}

func TestNonceWindowCapacityExpiryAndClockRollback(t *testing.T) {
	var cache nonceCache
	const now = 1000
	const end = now + 2*nodeSkewSeconds
	for i := range maxNodeNonces {
		if err := cache.consume("a", strconv.Itoa(i), now+nodeSkewSeconds, now); err != nil {
			t.Fatal(i, err)
		}
	}
	if err := cache.consume("b", "0", now, now); err != nil {
		t.Fatal("another node should be independent", err)
	}
	if err := cache.consume("a", "extra", end, end); statusOf(err) != 429 {
		t.Fatal("must retain entries through the last valid second", err)
	}
	if err := cache.consume("a", "0", now+nodeSkewSeconds, end); err != errNodeAuth {
		t.Fatal("full window lost an accepted nonce", err)
	}
	if err := cache.consume("a", "extra", end+1, end+1); err != nil {
		t.Fatal("expired entries still counted", err)
	}
	if err := cache.consume("a", "0", now+nodeSkewSeconds, now); err != errNodeAuth {
		t.Fatal("clock rollback reopened an expired window", err)
	}
}

func TestNodeSignatureCoversRequest(t *testing.T) {
	s, _ := fixture(t)
	_, token := nodeFixture(t, s, 2)
	h, err := Handler(s, HTTPConfig{AdminToken: randomID(), ServiceToken: randomID(), PublicURL: "https://panel.example"})
	if err != nil {
		t.Fatal(err)
	}
	const path = "https://panel.example/api/v1/agent/heartbeat"
	body := []byte(`{"ready":true}`)
	r := httptest.NewRequest("POST", path, bytes.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("X-DM-Backups", "1")
	signNodeTest(t, h, r, token, body, s.now())
	for _, field := range []string{"url", "body", "large", "Content-Type", "X-DM-Backups", "X-DM-Disk-MiB"} {
		req := httptest.NewRequest("POST", path, bytes.NewReader(body))
		req.Header = r.Header.Clone()
		want := 401
		switch field {
		case "url":
			req.URL.RawQuery = "offset=1"
		case "body":
			req.Body = http.NoBody
		case "large":
			req.Body = httptest.NewRequest("POST", path, bytes.NewReader(make([]byte, (1<<20)+1))).Body
			want = 413
		default:
			req.Header.Set(field, "2")
		}
		if got := serveNode(h, req).Code; got != want {
			t.Fatal(field, got)
		}
	}
	w := serveNode(h, r)
	if w.Code != 200 || w.Header().Get("X-DM-Nonce") != strings.Split(r.Header.Get("Authorization"), ":")[3] {
		t.Fatal("valid signed heartbeat", w.Code)
	}
}

func TestNodeCredentialUpgradeAndRotation(t *testing.T) {
	s, path := fixture(t)
	n, token := nodeFixture(t, s, 2)
	workload, err := s.CreateWorkload("order", specFixture(n))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.db.Update(func(tx *bolt.Tx) error {
		if err := tx.Bucket([]byte("credentials")).Delete([]byte(n.ID)); err != nil {
			return err
		}
		return put(tx, "credentials", digest(token), n.ID)
	}); err != nil {
		t.Fatal(err)
	}
	s.store.Close()
	store, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	s = NewService(store)
	if _, err := s.CreateWorkload("second", specFixture(n)); statusOf(err) != 409 {
		t.Fatal("legacy readiness", err)
	}
	cfg := HTTPConfig{AdminToken: randomID(), ServiceToken: randomID(), PublicURL: "https://panel.example"}
	h, err := Handler(s, cfg)
	if err != nil {
		t.Fatal(err)
	}
	rotate := func(auth string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "https://panel.example/api/v1/nodes/"+n.ID+"/rotate-credential", nil)
		r.Header.Set("Authorization", "Bearer "+auth)
		return serveNode(h, r)
	}
	if got := rotate(cfg.ServiceToken).Code; got != 401 {
		t.Fatal("service rotation", got)
	}
	issue := func() string {
		w := rotate(cfg.AdminToken)
		var result struct{ Token string }
		if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &result) != nil || !strings.HasPrefix(result.Token, "dm2_"+n.ID+"_") {
			t.Fatal("credential issue failed", w.Code)
		}
		return result.Token
	}
	check := func(key string, want int) {
		req := httptest.NewRequest("GET", "https://panel.example/api/v1/agent/workloads", nil)
		signNodeTest(t, h, req, key, nil, s.now())
		w := serveNode(h, req)
		if w.Code != want || want == 200 && !strings.Contains(w.Body.String(), workload.ID) {
			t.Fatal("credential check", want, w.Code)
		}
	}
	current := issue()
	check(current, 200)
	next := issue()
	check(current, 401)
	check(next, 200)
	nodes, err := s.Nodes()
	if err != nil || len(nodes) != 1 || nodes[0].Ready || nodes[0].EngineID != "engine-"+n.ID || nodes[0].UsedSlots != 1 {
		t.Fatal(nodes, err)
	}
	if _, err := s.EnableNode(n.ID, false); err != nil {
		t.Fatal(err)
	}
	check(next, 401)
	check(issue(), 401)
}
