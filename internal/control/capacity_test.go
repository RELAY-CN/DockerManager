package control

import (
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
)

func TestMigrationCapacityIgnoresTerminalRecords(t *testing.T) {
	done := Migration{State: MigrationCompleted}
	failed := Migration{State: MigrationFailedRequiresReconciliation}
	active := Migration{}
	if err := migrationCapacity([]Migration{done, failed, failed, done, active}); err != nil {
		t.Fatalf("terminal records must not consume capacity: %v", err)
	}
	if err := migrationCapacity([]Migration{active, failed, active}); statusOf(err) != 429 {
		t.Fatalf("expected 429 at capacity, got %v", err)
	}
}

func TestClientIPForwardedHeaders(t *testing.T) {
	a := &httpAPI{config: HTTPConfig{TrustedProxies: []netip.Prefix{
		netip.MustParsePrefix("10.0.0.0/8"),
	}}}
	cases := []struct {
		name, remote, xff, want string
	}{
		{"untrusted peer ignores header", "203.0.113.5:1234", "198.51.100.1", "203.0.113.5"},
		{"trusted peer uses client", "10.0.0.2:1234", "198.51.100.1", "198.51.100.1"},
		{"rightmost untrusted hop wins", "10.0.0.2:1234", "1.1.1.1, 198.51.100.1, 10.0.0.3", "198.51.100.1"},
		{"malformed chain falls back", "10.0.0.2:1234", "198.51.100.1, bogus", "10.0.0.2"},
		{"all trusted falls back", "10.0.0.2:1234", "10.0.0.9", "10.0.0.2"},
		{"no header", "10.0.0.2:1234", "", "10.0.0.2"},
		{"mapped ipv4 peer", "[::ffff:10.0.0.2]:1234", "198.51.100.1", "198.51.100.1"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := httptest.NewRequest("POST", "/api/v1/session", nil)
			r.RemoteAddr = c.remote
			if c.xff != "" {
				r.Header.Set("X-Forwarded-For", c.xff)
			}
			if got := a.clientIP(r); got != c.want {
				t.Fatalf("got %q want %q", got, c.want)
			}
		})
	}
}

func TestSpecRequiresImageDigest(t *testing.T) {
	digest := "@sha256:" + strings.Repeat("a", 64)
	for image, ok := range map[string]bool{
		"registry.example.com/game" + digest:      true,
		"registry.example.com:5000/game" + digest: true,
		"alpine:3.21":              false,
		"alpine":                   false,
		"alpine:3.21@sha256:short": false,
	} {
		if imageName.MatchString(image) != ok {
			t.Errorf("image %q accepted=%v, want %v", image, !ok, ok)
		}
	}
}
