package main

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strings"
)

// listenPolicy 校验监听地址与传输方式。非 loopback 地址必须启用 TLS，
// 除非运维显式声明由可信网络内的反向代理终结 TLS。
func listenPolicy(addr string, tlsEnabled, allowPlaintext bool) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("DM_LISTEN: %w", err)
	}
	if tlsEnabled || allowPlaintext || loopbackHost(host) {
		return nil
	}
	return errors.New("DM_LISTEN is not loopback: set DM_TLS_CERT_FILE and DM_TLS_KEY_FILE, or DM_ALLOW_PLAINTEXT_LISTEN=true when a trusted proxy terminates TLS")
}

func loopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	addr, err := netip.ParseAddr(host)
	return err == nil && addr.Unmap().IsLoopback()
}

// tlsFiles 要求证书与私钥成对配置，避免只设置一项时静默退回明文。
func tlsFiles(cert, key string) (bool, error) {
	if (cert == "") != (key == "") {
		return false, errors.New("DM_TLS_CERT_FILE and DM_TLS_KEY_FILE must be set together")
	}
	return cert != "", nil
}
