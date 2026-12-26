package capy

import (
	"crypto/tls"
	"encoding/base64"
	"net"
	"time"
)

// dialTLS 建立 TLS 连接（实时通道用，独立于 HTTP 传输层）。
func tlsClient(raw net.Conn, host string) (net.Conn, error) {
	cfg := &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
	conn := tls.Client(raw, cfg)
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	if err := conn.Handshake(); err != nil {
		return nil, err
	}
	conn.SetDeadline(time.Time{})
	return conn, nil
}

func b64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }
