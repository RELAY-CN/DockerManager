package main

import "testing"

func TestListenPolicy(t *testing.T) {
	cases := []struct {
		addr         string
		tls, allow   bool
		wantAccepted bool
	}{
		{"127.0.0.1:8080", false, false, true},
		{"[::1]:8080", false, false, true},
		{"localhost:8080", false, false, true},
		{"0.0.0.0:8080", false, false, false},
		{":8080", false, false, false},
		{"10.0.0.5:8080", false, false, false},
		{"0.0.0.0:8443", true, false, true},
		{"0.0.0.0:8080", false, true, true},
		{"bad-address", true, true, false},
	}
	for _, c := range cases {
		if err := listenPolicy(c.addr, c.tls, c.allow); (err == nil) != c.wantAccepted {
			t.Errorf("listenPolicy(%q, tls=%v, allow=%v) = %v", c.addr, c.tls, c.allow, err)
		}
	}
}

func TestTLSFilesMustBePaired(t *testing.T) {
	if on, err := tlsFiles("", ""); on || err != nil {
		t.Fatal("empty pair must disable TLS without error")
	}
	if on, err := tlsFiles("c.pem", "k.pem"); !on || err != nil {
		t.Fatal("complete pair must enable TLS")
	}
	if _, err := tlsFiles("c.pem", ""); err == nil {
		t.Fatal("half-configured TLS must fail")
	}
}
