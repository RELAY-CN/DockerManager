package control

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// HTTPConfig 配置独立管理/服务凭证，以及浏览器的可信来源。
type HTTPConfig struct {
	AdminToken   string
	ServiceToken string
	PublicURL    string
	WebDir       string
}

type httpAPI struct {
	service  *Service
	config   HTTPConfig
	origin   string
	secure   bool
	loginMu  sync.Mutex
	attempts map[string]loginAttempt
}

type loginAttempt struct {
	count  int
	window time.Time
}
type endpoint func(http.ResponseWriter, *http.Request) (any, error)

// Handler 构建 API 和可选静态面板，配置错误在启动前返回。
func Handler(s *Service, c HTTPConfig) (http.Handler, error) {
	if len(c.AdminToken) < 32 || len(c.ServiceToken) < 32 || c.AdminToken == c.ServiceToken {
		return nil, errors.New("distinct DM_ADMIN_TOKEN and DM_SERVICE_TOKEN of at least 32 characters are required")
	}
	u, err := url.Parse(c.PublicURL)
	if err != nil || u.Hostname() == "" || u.User != nil || strings.ContainsAny(c.PublicURL, "?#") || (u.Path != "" && u.Path != "/") {
		return nil, errors.New("DM_PUBLIC_URL must be an absolute origin")
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && (u.Hostname() == "localhost" || u.Hostname() == "127.0.0.1" || u.Hostname() == "::1")) {
		return nil, errors.New("DM_PUBLIC_URL requires HTTPS except on loopback")
	}
	// 浏览器 Origin 会小写主机名并省略默认端口，可信配置使用相同表示。
	host := strings.ToLower(u.Host)
	if (u.Scheme == "https" && u.Port() == "443") || (u.Scheme == "http" && u.Port() == "80") {
		host = strings.ToLower(u.Hostname())
		if strings.Contains(host, ":") {
			host = "[" + host + "]"
		}
	}
	a := &httpAPI{service: s, config: c, origin: u.Scheme + "://" + host, secure: u.Scheme == "https", attempts: map[string]loginAttempt{}}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		if _, e := s.Clusters(); e != nil {
			a.respond(w, 503, nil, e)
			return
		}
		a.respond(w, 200, map[string]string{"status": "ok"}, nil)
	})
	mux.HandleFunc("POST /api/v1/session", a.login)
	mux.HandleFunc("DELETE /api/v1/session", func(w http.ResponseWriter, r *http.Request) {
		if !a.validOrigin(r) {
			a.respond(w, 403, nil, errors.New("untrusted origin"))
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "dm_session", Value: "", Path: "/api/v1", MaxAge: -1, HttpOnly: true, Secure: a.secure, SameSite: http.SameSiteStrictMode})
		a.respond(w, 200, map[string]bool{"ok": true}, nil)
	})
	a.route(mux, "GET /api/v1/nodes", "service", 200, func(w http.ResponseWriter, r *http.Request) (any, error) { return s.Nodes() })
	a.route(mux, "POST /api/v1/nodes", "admin", 201, func(w http.ResponseWriter, r *http.Request) (any, error) {
		var n Node
		if e := decode(w, r, &n); e != nil {
			return nil, e
		}
		value, token, e := s.CreateNode(n)
		if e != nil {
			return nil, e
		}
		return map[string]any{"node": value, "token": token}, nil
	})
	a.route(mux, "PATCH /api/v1/nodes/{id}", "admin", 200, func(w http.ResponseWriter, r *http.Request) (any, error) {
		var body struct {
			Enabled *bool `json:"enabled"`
		}
		if e := decode(w, r, &body); e != nil {
			return nil, e
		}
		if body.Enabled == nil {
			return nil, invalid("enabled is required")
		}
		return s.EnableNode(r.PathValue("id"), *body.Enabled)
	})
	a.route(mux, "GET /api/v1/clusters", "service", 200, func(w http.ResponseWriter, r *http.Request) (any, error) { return s.Clusters() })
	a.route(mux, "POST /api/v1/clusters", "admin", 201, func(w http.ResponseWriter, r *http.Request) (any, error) {
		var c Cluster
		if e := decode(w, r, &c); e != nil {
			return nil, e
		}
		return s.CreateCluster(c)
	})
	a.route(mux, "GET /api/v1/workloads", "service", 200, func(w http.ResponseWriter, r *http.Request) (any, error) { return s.Workloads("") })
	a.route(mux, "GET /api/v1/workloads/{id}", "service", 200, func(w http.ResponseWriter, r *http.Request) (any, error) { return s.Workload(r.PathValue("id")) })
	a.route(mux, "POST /api/v1/workloads", "service", 202, func(w http.ResponseWriter, r *http.Request) (any, error) {
		var spec Spec
		if e := decode(w, r, &spec); e != nil {
			return nil, e
		}
		return s.CreateWorkload(digest(r.Header.Get("X-Request-Scope")+":"+r.Header.Get("Idempotency-Key")), spec)
	})
	a.route(mux, "POST /api/v1/workloads/{id}/state", "service", 202, func(w http.ResponseWriter, r *http.Request) (any, error) {
		var body struct {
			State string `json:"state"`
		}
		if e := decode(w, r, &body); e != nil {
			return nil, e
		}
		return s.SetState(digest(r.Header.Get("X-Request-Scope")+":"+r.Header.Get("Idempotency-Key")), r.PathValue("id"), body.State)
	})
	a.route(mux, "POST /api/v1/workloads/cancel-creation", "service", 200, func(w http.ResponseWriter, r *http.Request) (any, error) {
		var body struct{}
		if e := decode(w, r, &body); e != nil {
			return nil, e
		}
		return s.CancelCreation(digest(r.Header.Get("X-Request-Scope") + ":" + r.Header.Get("Idempotency-Key")))
	})
	a.route(mux, "POST /api/v1/workloads/{id}/resources", "service", 202, func(w http.ResponseWriter, r *http.Request) (any, error) {
		var body Resources
		if e := decode(w, r, &body); e != nil {
			return nil, e
		}
		return s.SetResources(digest(r.Header.Get("X-Request-Scope")+":"+r.Header.Get("Idempotency-Key")), r.PathValue("id"), body)
	})
	for _, path := range []string{"POST /api/v1/agent/register", "POST /api/v1/agent/heartbeat"} {
		a.route(mux, path, "node", 200, func(w http.ResponseWriter, r *http.Request) (any, error) {
			var body struct {
				Ready           bool   `json:"ready"`
				EngineID        string `json:"engineId,omitempty"`
				ResourceReports bool   `json:"resourceReports"`
			}
			if e := decode(w, r, &body); e != nil {
				return nil, e
			}
			if r.URL.Path == "/api/v1/agent/register" {
				return s.Register(r.Header.Get("X-Authenticated-Node"), body.EngineID, body.Ready, body.ResourceReports)
			}
			return s.Heartbeat(r.Header.Get("X-Authenticated-Node"), body.Ready, body.ResourceReports)
		})
	}
	a.route(mux, "GET /api/v1/agent/workloads", "node", 200, func(w http.ResponseWriter, r *http.Request) (any, error) {
		return s.AgentPage(r.Header.Get("X-Authenticated-Node"), r.URL.Query().Get("after"))
	})
	a.route(mux, "POST /api/v1/agent/workloads/{id}/report", "node", 200, func(w http.ResponseWriter, r *http.Request) (any, error) {
		var report Report
		if e := decode(w, r, &report); e != nil {
			return nil, e
		}
		return s.Report(r.Header.Get("X-Authenticated-Node"), r.PathValue("id"), report)
	})
	a.route(mux, "GET /api/v1/agent/workloads/{id}", "node", 200, func(w http.ResponseWriter, r *http.Request) (any, error) {
		workload, err := s.Workload(r.PathValue("id"))
		if err != nil {
			return nil, err
		}
		if workload.NodeID != r.Header.Get("X-Authenticated-Node") {
			return nil, errNotFound
		}
		return workload, nil
	})
	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) { a.respond(w, 404, nil, errNotFound) })
	if c.WebDir != "" {
		mux.Handle("/", http.FileServer(http.Dir(c.WebDir)))
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; connect-src 'self'; frame-ancestors 'none'; base-uri 'self'; form-action 'self'")
		if strings.HasPrefix(r.URL.Path, "/api/") {
			w.Header().Set("Cache-Control", "no-store")
		}
		mux.ServeHTTP(w, r)
	}), nil
}

func decode(w http.ResponseWriter, r *http.Request, v any) error {
	if strings.Split(r.Header.Get("Content-Type"), ";")[0] != "application/json" {
		return &apiError{415, "Content-Type application/json is required"}
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return invalid("invalid JSON request")
	}
	var extra any
	if dec.Decode(&extra) != io.EOF {
		return invalid("request must contain one JSON value")
	}
	return nil
}

func tokenEquals(got, want string) bool {
	return len(got) == len(want) && subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}
func (a *httpAPI) validOrigin(r *http.Request) bool { return r.Header.Get("Origin") == a.origin }
func (a *httpAPI) signature(value string) string {
	m := hmac.New(sha256.New, []byte(a.config.AdminToken))
	m.Write([]byte(value))
	return hex.EncodeToString(m.Sum(nil))
}
func (a *httpAPI) sessionValid(r *http.Request) bool {
	c, e := r.Cookie("dm_session")
	if e != nil {
		return false
	}
	parts := strings.Split(c.Value, ".")
	if len(parts) != 3 {
		return false
	}
	expires, e := strconv.ParseInt(parts[0], 10, 64)
	return e == nil && expires > time.Now().Unix() && expires <= time.Now().Add(8*time.Hour).Unix() && tokenEquals(parts[2], a.signature(parts[0]+"."+parts[1]))
}

func (a *httpAPI) login(w http.ResponseWriter, r *http.Request) {
	if !a.validOrigin(r) {
		a.respond(w, 403, nil, errors.New("untrusted origin"))
		return
	}
	a.loginMu.Lock()
	host, _, _ := net.SplitHostPort(r.RemoteAddr)
	for key, value := range a.attempts {
		if time.Since(value.window) > time.Minute {
			delete(a.attempts, key)
		}
	}
	entry, exists := a.attempts[host]
	if entry.window.IsZero() {
		entry.window = time.Now()
	}
	entry.count++
	allowed := entry.count <= 20 && (exists || len(a.attempts) < 10000)
	if exists || len(a.attempts) < 10000 {
		a.attempts[host] = entry
	}
	a.loginMu.Unlock()
	if !allowed {
		w.Header().Set("Retry-After", "60")
		a.respond(w, 429, nil, errors.New("too many login attempts"))
		return
	}
	var body struct {
		Token string `json:"token"`
	}
	if e := decode(w, r, &body); e != nil {
		a.respond(w, statusOf(e), nil, e)
		return
	}
	if !tokenEquals(body.Token, a.config.AdminToken) {
		a.respond(w, 401, nil, errors.New("invalid administrator token"))
		return
	}
	value := fmt.Sprintf("%d.%s", time.Now().Add(8*time.Hour).Unix(), randomID())
	value += "." + a.signature(value)
	http.SetCookie(w, &http.Cookie{Name: "dm_session", Value: value, Path: "/api/v1", MaxAge: 8 * 3600, HttpOnly: true, Secure: a.secure, SameSite: http.SameSiteStrictMode})
	a.respond(w, 200, map[string]bool{"ok": true}, nil)
}

func (a *httpAPI) route(mux *http.ServeMux, pattern, role string, success int, fn endpoint) {
	mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		r.Header.Del("X-Authenticated-Node")
		r.Header.Del("X-Request-Scope")
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if role == "node" {
			id, e := a.service.AuthNode(token)
			if e != nil {
				a.respond(w, statusOf(e), nil, e)
				return
			}
			r.Header.Set("X-Authenticated-Node", id)
		} else {
			admin := tokenEquals(token, a.config.AdminToken)
			service := role == "service" && tokenEquals(token, a.config.ServiceToken)
			r.Header.Set("X-Request-Scope", "admin")
			if service {
				r.Header.Set("X-Request-Scope", "service")
			}
			if !admin && !service {
				if !a.sessionValid(r) {
					a.respond(w, 401, nil, errors.New("authentication required"))
					return
				}
				if r.Method != "GET" && !a.validOrigin(r) {
					a.respond(w, 403, nil, errors.New("untrusted origin"))
					return
				}
			}
		}
		if r.Method == "POST" && strings.HasPrefix(r.URL.Path, "/api/v1/workloads") {
			if _, e := requestKey("", r.Header.Get("Idempotency-Key")); e != nil {
				a.respond(w, statusOf(e), nil, e)
				return
			}
		}
		value, e := fn(w, r)
		if e != nil {
			a.respond(w, statusOf(e), nil, e)
			return
		}
		a.respond(w, success, value, nil)
	})
}

func (a *httpAPI) respond(w http.ResponseWriter, status int, value any, err error) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if err != nil {
		message := err.Error()
		if status >= 500 {
			slog.Error("control plane request failed", "error", err)
			message = "internal storage error"
		}
		value = map[string]string{"error": message}
	}
	if e := json.NewEncoder(w).Encode(value); e != nil {
		slog.Warn("response write failed", "error", e)
	}
}

// ValidateWebDir 确认发布时提供的是完整构建产物，避免静默返回空面板。
func ValidateWebDir(dir string) error {
	if dir == "" {
		return nil
	}
	_, err := os.Stat(filepath.Join(dir, "index.html"))
	return err
}
