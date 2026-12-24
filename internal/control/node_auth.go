package control

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/netip"
	"strconv"
	"strings"
	"sync"

	bolt "go.etcd.io/bbolt"
)

const (
	maxRequestBytes = 1 << 20
	nodeSkewSeconds = 30
	maxNodeNonces   = 32768
)

var (
	errNodeTLS  = &apiError{403, "HTTPS required for node communication"}
	errNodeAuth = &apiError{401, "invalid or expired node signature"}
)

// 只持久化公钥。签名种子仅在创建或换发时返回给管理员。
func issueNodeCredential(tx *bolt.Tx, n Node) (string, error) {
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		return "", err
	}
	n.Ready = false
	if err := put(tx, "nodes", n.ID, n); err != nil {
		return "", err
	}
	if err := put(tx, "credentials", n.ID, public); err != nil {
		return "", err
	}
	return "dm2_" + n.ID + "_" + hex.EncodeToString(private.Seed()), nil
}

func (s *Service) rotateNodeCredential(id string) (string, error) {
	var token string
	err := s.store.db.Update(func(tx *bolt.Tx) error {
		n, err := get[Node](tx, "nodes", id)
		if err != nil {
			return err
		}
		token, err = issueNodeCredential(tx, n)
		if err == nil {
			s.replaceMetrics(id, nil)
		}
		return err
	})
	return token, err
}

func (a *httpAPI) nodeTLS(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	// 仅允许显式受信的同机反代终止 TLS，跨主机链路必须直接加密。
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	addr := peer.Addr().Unmap()
	proto := r.Header.Values("X-Forwarded-Proto")
	return err == nil && a.secure && addr.IsLoopback() && a.trustedProxy(addr) &&
		len(proto) == 1 && proto[0] == "https"
}

func (a *httpAPI) authenticateNode(w http.ResponseWriter, r *http.Request) (string, error) {
	if !a.nodeTLS(r) {
		return "", errNodeTLS
	}
	for _, name := range []string{"Authorization", "Content-Type", "X-DM-Backups", "X-DM-Disk-MiB"} {
		if len(r.Header.Values(name)) > 1 {
			return "", errNodeAuth
		}
	}
	prefix, ok := strings.CutPrefix(r.Header.Get("Authorization"), "DM2 ")
	if !ok || len(prefix) > 256 {
		return "", errNodeAuth
	}
	fields := strings.Split(prefix, ":")
	if len(fields) != 5 || !workloadID.MatchString(fields[0]) || !workloadID.MatchString(fields[3]) {
		return "", errNodeAuth
	}
	if fields[1] != a.epoch {
		// 只有确定请求尚未执行时才通知客户端按新进程的随机值重新签名。
		w.Header().Set("X-DM-Epoch", a.epoch)
		return "", errNodeAuth
	}
	id, nonce := fields[0], fields[3]
	ts, err := strconv.ParseInt(fields[2], 10, 64)
	now := a.service.now().Unix()
	if err != nil || ts < now-nodeSkewSeconds || ts > now+nodeSkewSeconds {
		return "", errNodeAuth
	}
	signature, err := hex.DecodeString(fields[4])
	if err != nil || len(signature) != ed25519.SignatureSize {
		return "", errNodeAuth
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxRequestBytes))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			return "", &apiError{413, "request body too large"}
		}
		return "", invalid("cannot read request body")
	}
	sum := sha256.Sum256(data)
	message := strings.Join([]string{"DM2 " + strings.Join(fields[:4], ":"), r.Method, r.URL.RequestURI(),
		r.Header.Get("Content-Type"), r.Header.Get("X-DM-Backups"), r.Header.Get("X-DM-Disk-MiB"), hex.EncodeToString(sum[:])}, "\n")
	err = a.service.store.db.View(func(tx *bolt.Tx) error {
		public, err := get[ed25519.PublicKey](tx, "credentials", id)
		if err == errNotFound || err == nil && len(public) != ed25519.PublicKeySize {
			return errNodeAuth
		}
		if err != nil {
			return err
		}
		if !ed25519.Verify(public, []byte(message), signature) {
			return errNodeAuth
		}
		n, err := get[Node](tx, "nodes", id)
		if err != nil {
			return err
		}
		if !n.Enabled {
			return errNodeAuth
		}
		return a.nonces.consume(id, nonce, ts, a.service.now().Unix())
	})
	if err != nil {
		return "", err
	}
	r.Body = io.NopCloser(bytes.NewReader(data))
	w.Header().Set("X-DM-Nonce", nonce)
	return id, nil
}

type nonceCache struct {
	mu    sync.Mutex
	nodes map[string]*nonceWindow
}

type nonceWindow struct {
	latest int64
	used   map[string]struct{}
	queue  []nonceEntry
}

type nonceEntry struct {
	value   string
	expires int64
}

// 单活主控重启会更换 epoch。按接收时间保留双倍窗口，涵盖快钟和时钟回拨。
func (c *nonceCache) consume(id, nonce string, timestamp, now int64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.nodes == nil {
		c.nodes = make(map[string]*nonceWindow)
	}
	n := c.nodes[id]
	if n == nil {
		n = &nonceWindow{used: make(map[string]struct{})}
		c.nodes[id] = n
	}
	now = max(now, n.latest)
	if timestamp < now-nodeSkewSeconds || timestamp > now+nodeSkewSeconds {
		return errNodeAuth
	}
	n.latest = now
	for len(n.queue) > 0 && n.queue[0].expires < now {
		delete(n.used, n.queue[0].value)
		n.queue = n.queue[1:]
	}
	if _, duplicate := n.used[nonce]; duplicate {
		return errNodeAuth
	}
	if len(n.used) >= maxNodeNonces {
		return &apiError{429, "too many signed requests for this node"}
	}
	n.used[nonce] = struct{}{}
	n.queue = append(n.queue, nonceEntry{nonce, now + 2*nodeSkewSeconds})
	return nil
}
