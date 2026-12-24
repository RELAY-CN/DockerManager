package control

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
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
	// TrustedProxies 列出可信反向代理的网段。仅当直连地址位于其中时，
	// 登录限流才采用 X-Forwarded-For 中最右侧的非可信地址；为空时只用直连地址。
	TrustedProxies []netip.Prefix
}

// ParseTrustedProxies 解析逗号分隔的 CIDR 列表，空字符串返回 nil。
func ParseTrustedProxies(value string) ([]netip.Prefix, error) {
	var result []netip.Prefix
	for _, item := range strings.Split(value, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		prefix, err := netip.ParsePrefix(item)
		if err != nil {
			return nil, fmt.Errorf("DM_TRUSTED_PROXIES: %w", err)
		}
		result = append(result, prefix.Masked())
	}
	return result, nil
}

const (
	sessionLifetime  = 8 * time.Hour
	maxAdminSessions = 1024
)

type httpAPI struct {
	service   *Service
	epoch     string
	nonces    nonceCache
	config    HTTPConfig
	origin    string
	secure    bool
	loginMu   sync.Mutex
	attempts  map[string]loginAttempt
	sessionMu sync.Mutex
	sessions  map[string]time.Time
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
	a := &httpAPI{service: s, config: c, origin: u.Scheme + "://" + host, secure: u.Scheme == "https", attempts: map[string]loginAttempt{}, sessions: make(map[string]time.Time)}
	a.epoch = randomID()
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
		if cookie, err := r.Cookie("dm_session"); err == nil {
			a.sessionMu.Lock()
			delete(a.sessions, digest(cookie.Value))
			a.sessionMu.Unlock()
		}
		a.setSessionCookie(w, "", -1)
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
	a.route(mux, "POST /api/v1/nodes/{id}/rotate-credential", "admin", 200, func(w http.ResponseWriter, r *http.Request) (any, error) {
		token, err := s.rotateNodeCredential(r.PathValue("id"))
		return map[string]string{"token": token}, err
	})
	mux.HandleFunc("GET /api/v1/agent/challenge", func(w http.ResponseWriter, r *http.Request) {
		if !a.nodeTLS(r) {
			a.respond(w, 403, nil, errNodeTLS)
			return
		}
		w.Header().Set("X-DM-Epoch", a.epoch)
		a.respond(w, 200, map[string]bool{"ok": true}, nil)
	})
	a.route(mux, "PATCH /api/v1/nodes/{id}", "admin", 200, func(w http.ResponseWriter, r *http.Request) (any, error) {
		var body nodePatch
		if e := decode(w, r, &body); e != nil {
			return nil, e
		}
		return s.patchNode(r.PathValue("id"), body)
	})
	a.route(mux, "GET /api/v1/clusters", "service", 200, func(w http.ResponseWriter, r *http.Request) (any, error) { return s.Clusters() })
	a.route(mux, "POST /api/v1/clusters", "admin", 201, func(w http.ResponseWriter, r *http.Request) (any, error) {
		var c Cluster
		if e := decode(w, r, &c); e != nil {
			return nil, e
		}
		return s.CreateCluster(c)
	})
	a.route(mux, "PUT /api/v1/clusters/{id}", "admin", 200, func(w http.ResponseWriter, r *http.Request) (any, error) {
		var body struct {
			Name             string   `json:"name"`
			Members          []Member `json:"members"`
			ExpectedRevision *uint64  `json:"expectedRevision"`
		}
		if e := decode(w, r, &body); e != nil {
			return nil, e
		}
		if body.ExpectedRevision == nil {
			return nil, invalid("expectedRevision is required")
		}
		return s.saveCluster(Cluster{ID: r.PathValue("id"), Name: body.Name, Members: body.Members}, body.ExpectedRevision)
	})
	a.route(mux, "GET /api/v1/workloads", "service", 200, func(w http.ResponseWriter, r *http.Request) (any, error) { return s.Workloads("") })
	a.route(mux, "GET /api/v1/workloads/{id}", "service", 200, func(w http.ResponseWriter, r *http.Request) (any, error) { return s.WorkloadDetail(r.PathValue("id")) })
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
	// 扩展控制接口只接受业务服务凭证；管理员会话不能代替后端调用。
	a.routeServiceOnly(mux, "GET /api/v1/workloads/{id}/commands/{commandId}", 200, func(w http.ResponseWriter, r *http.Request) (any, error) {
		command, err := s.Command(r.PathValue("commandId"))
		if err == nil && command.WorkloadID != r.PathValue("id") {
			return nil, errNotFound
		}
		return command, err
	})
	a.routeServiceOnly(mux, "POST /api/v1/workloads/{id}/commands", 202, func(w http.ResponseWriter, r *http.Request) (any, error) {
		var body CommandRequest
		if e := decode(w, r, &body); e != nil {
			return nil, e
		}
		if body.WorkloadID != "" && body.WorkloadID != r.PathValue("id") {
			return nil, invalid("workloadId does not match path")
		}
		body.WorkloadID = r.PathValue("id")
		return s.EnqueueWorkloadCommand(body)
	})
	a.routeServiceOnly(mux, "POST /api/v1/workloads/{id}/migrations", 202, func(w http.ResponseWriter, r *http.Request) (any, error) {
		var body MigrationRequest
		if e := decode(w, r, &body); e != nil {
			return nil, e
		}
		body.WorkloadID = r.PathValue("id")
		return s.StartMigration(body)
	})
	a.routeServiceOnly(mux, "GET /api/v1/migrations/{id}", 200, func(w http.ResponseWriter, r *http.Request) (any, error) { return s.GetMigration(r.PathValue("id")) })
	a.routeServiceOnly(mux, "GET /api/v1/workloads/{id}/migrations", 200, func(w http.ResponseWriter, r *http.Request) (any, error) {
		return s.WorkloadMigrations(r.PathValue("id"))
	})
	a.routeServiceOnly(mux, "POST /api/v1/migrations/{id}/retry", 202, func(w http.ResponseWriter, r *http.Request) (any, error) { return s.RetryMigration(r.PathValue("id")) })
	a.route(mux, "GET /api/v1/agent/migrations", "node", 200, func(w http.ResponseWriter, r *http.Request) (any, error) {
		return s.MigrationAssignments(r.Header.Get("X-Authenticated-Node"))
	})
	a.route(mux, "GET /api/v1/agent/migrations/{id}", "node", 200, func(w http.ResponseWriter, r *http.Request) (any, error) {
		m, err := s.Migration(r.PathValue("id"))
		if err != nil {
			return nil, err
		}
		node := r.Header.Get("X-Authenticated-Node")
		if node != m.SourceNodeID && node != m.TargetNodeID {
			return nil, errNotFound
		}
		return m, nil
	})
	a.route(mux, "POST /api/v1/agent/migrations/{id}/archive", "node", 200, func(w http.ResponseWriter, r *http.Request) (any, error) {
		var body MigrationChunk
		if err := decode(w, r, &body); err != nil {
			return nil, err
		}
		err := s.PutMigrationChunk(r.PathValue("id"), r.Header.Get("X-Authenticated-Node"), body)
		return map[string]bool{"ok": err == nil}, err
	})
	a.route(mux, "GET /api/v1/agent/migrations/{id}/archive", "node", 200, func(w http.ResponseWriter, r *http.Request) (any, error) {
		offset, err := strconv.ParseInt(r.URL.Query().Get("offset"), 10, 64)
		if err != nil {
			return nil, invalid("invalid archive offset")
		}
		return s.GetMigrationChunk(r.PathValue("id"), r.Header.Get("X-Authenticated-Node"), offset)
	})
	a.route(mux, "POST /api/v1/agent/migrations/{id}/complete", "node", 200, func(w http.ResponseWriter, r *http.Request) (any, error) {
		if err := http.NewResponseController(w).SetWriteDeadline(time.Now().Add(5 * time.Minute)); err != nil && !errors.Is(err, http.ErrNotSupported) {
			return nil, err
		}
		var body struct {
			Size   int64  `json:"size"`
			SHA256 string `json:"sha256"`
		}
		if err := decode(w, r, &body); err != nil {
			return nil, err
		}
		return s.CompleteMigrationStep(r.PathValue("id"), r.Header.Get("X-Authenticated-Node"), body.Size, body.SHA256)
	})
	a.route(mux, "POST /api/v1/agent/migrations/{id}/fail", "node", 200, func(w http.ResponseWriter, r *http.Request) (any, error) {
		var body struct {
			Error string `json:"error"`
		}
		if err := decode(w, r, &body); err != nil {
			return nil, err
		}
		err := s.FailMigration(r.PathValue("id"), r.Header.Get("X-Authenticated-Node"), body.Error)
		return map[string]bool{"ok": err == nil}, err
	})
	a.backupRoutes(mux, s)
	for _, path := range []string{"POST /api/v1/agent/register", "POST /api/v1/agent/heartbeat"} {
		a.route(mux, path, "node", 200, func(w http.ResponseWriter, r *http.Request) (any, error) {
			var body struct {
				Ready              bool           `json:"ready"`
				EngineID           string         `json:"engineId,omitempty"`
				ResourceReports    bool           `json:"resourceReports"`
				MigrationSupported bool           `json:"migrationSupported"`
				PowerActions       bool           `json:"powerActions"`
				Metrics            []AgentMetrics `json:"metrics"`
			}
			if e := decode(w, r, &body); e != nil {
				return nil, e
			}
			id := r.Header.Get("X-Authenticated-Node")
			storage := storageFromHeaders(r)
			var n Node
			var err error
			if r.URL.Path == "/api/v1/agent/register" {
				if body.Metrics != nil {
					return nil, invalid("metrics require a heartbeat")
				}
				n, err = s.register(id, body.EngineID, body.Ready, body.ResourceReports, body.MigrationSupported, body.PowerActions, storage)
			} else {
				n, err = s.heartbeat(id, body.Ready, body.ResourceReports, body.MigrationSupported, body.PowerActions, storage, body.Metrics)
			}
			return struct {
				Node
				MetricsSupported bool `json:"metricsSupported"`
			}{n, true}, err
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
	a.route(mux, "GET /api/v1/agent/commands/next", "node", 200, func(w http.ResponseWriter, r *http.Request) (any, error) {
		return s.ClaimCommand(r.Header.Get("X-Authenticated-Node"))
	})
	a.route(mux, "POST /api/v1/agent/commands/{id}/complete", "node", 200, func(w http.ResponseWriter, r *http.Request) (any, error) {
		var body struct {
			Success bool   `json:"success"`
			Error   string `json:"error"`
			Result  []byte `json:"result"`
		}
		if e := decode(w, r, &body); e != nil {
			return nil, e
		}
		return s.CompleteCommandForNode(r.PathValue("id"), r.Header.Get("X-Authenticated-Node"), body.Success, body.Error, body.Result)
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
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBytes)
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
func (a *httpAPI) setSessionCookie(w http.ResponseWriter, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{Name: "dm_session", Value: value, Path: "/api/v1", MaxAge: maxAge, HttpOnly: true, Secure: a.secure, SameSite: http.SameSiteStrictMode})
}

func (a *httpAPI) newSession() (string, error) {
	a.sessionMu.Lock()
	defer a.sessionMu.Unlock()
	now := a.service.now()
	for key, expires := range a.sessions {
		if !expires.After(now) {
			delete(a.sessions, key)
		}
	}
	// 单活主控只保留有效会话。满额时保留其他设备的登录状态。
	if len(a.sessions) >= maxAdminSessions {
		return "", &apiError{429, "too many active administrator sessions"}
	}
	value := randomID()
	a.sessions[digest(value)] = now.Add(sessionLifetime)
	return value, nil
}

func (a *httpAPI) sessionValid(r *http.Request) bool {
	c, e := r.Cookie("dm_session")
	if e != nil {
		return false
	}
	a.sessionMu.Lock()
	defer a.sessionMu.Unlock()
	return a.sessions[digest(c.Value)].After(a.service.now())
}

func (a *httpAPI) trustedProxy(addr netip.Addr) bool {
	for _, prefix := range a.config.TrustedProxies {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

// clientIP 返回登录限流使用的客户端地址。直连方不可信时忽略转发头，
// 防止伪造；转发链格式错误时回退到直连地址，而不是让所有请求共用计数。
func (a *httpAPI) clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	peer, err := netip.ParseAddr(host)
	if err != nil || !a.trustedProxy(peer.Unmap()) {
		return host
	}
	hops := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	for i := len(hops) - 1; i >= 0; i-- {
		addr, err := netip.ParseAddr(strings.TrimSpace(hops[i]))
		if err != nil {
			return host
		}
		if addr = addr.Unmap(); !a.trustedProxy(addr) {
			return addr.String()
		}
	}
	return host
}

func (a *httpAPI) login(w http.ResponseWriter, r *http.Request) {
	if !a.validOrigin(r) {
		a.respond(w, 403, nil, errors.New("untrusted origin"))
		return
	}
	host := a.clientIP(r)
	a.loginMu.Lock()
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
	value, err := a.newSession()
	if err != nil {
		a.respond(w, statusOf(err), nil, err)
		return
	}
	a.setSessionCookie(w, value, int(sessionLifetime/time.Second))
	a.respond(w, 200, map[string]bool{"ok": true}, nil)
}

func (a *httpAPI) route(mux *http.ServeMux, pattern, role string, success int, fn endpoint) {
	mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		r.Header.Del("X-Authenticated-Node")
		r.Header.Del("X-Request-Scope")
		if role == "node" {
			id, e := a.authenticateNode(w, r)
			if e != nil {
				a.respond(w, statusOf(e), nil, e)
				return
			}
			r.Header.Set("X-Authenticated-Node", id)
		} else {
			token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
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

func (a *httpAPI) routeServiceOnly(mux *http.ServeMux, pattern string, success int, fn endpoint) {
	mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !tokenEquals(token, a.config.ServiceToken) {
			a.respond(w, 401, nil, errors.New("service authentication required"))
			return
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
