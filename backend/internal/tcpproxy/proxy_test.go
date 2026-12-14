package tcpproxy

import (
	"bufio"
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestProxyURLValidation(t *testing.T) {
	for _, raw := range []string{"", "  ", "http://localhost", "https://user:p%40ss@proxy.example:443/", "socks5://127.0.0.1:1080", "socks5h://[::1]:1080"} {
		if _, err := New(raw); err != nil {
			t.Errorf("rejected valid URL %q: %v", raw, err)
		}
	}
	for _, raw := range []string{
		"localhost:1080", "ftp://user:PRIVATE_PASSWORD@host:21", "http://", "http://:8080", "http://localhost:",
		"http://host:0", "socks5://host:65536", "https://host:abc", "http://host/path", "http://host?x=1", "http://host#fragment",
		"socks5://::1:1080", "socks5://:PRIVATE_PASSWORD@host:1080", "socks5://user:" + strings.Repeat("a", 256) + "@host:1080",
	} {
		if _, err := New(raw); err == nil || strings.Contains(err.Error(), "PRIVATE_PASSWORD") {
			t.Fatalf("invalid URL accepted or credentials exposed: %v", err)
		}
	}
	if normalized, err := Normalize("  SOCKS5H://user:p%40ss@localhost:1080  "); err != nil || normalized != "socks5h://user:p%40ss@localhost:1080" {
		t.Fatalf("normalization: %s %v", normalized, err)
	}
	for _, tc := range []struct{ raw, port string }{{"http://host", "80"}, {"https://host", "443"}, {"socks5://host", "1080"}} {
		if d, err := New(tc.raw); err != nil || d.address != "host:"+tc.port {
			t.Fatalf("default port(%s): %v %v", tc.raw, d, err)
		}
	}
}

func httpProxy(t *testing.T, secure bool, status int) (*httptest.Server, <-chan *http.Request) {
	t.Helper()
	requests := make(chan *http.Request, 4)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			t.Errorf("unexpected proxy method %s", r.Method)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		requests <- r
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		if status != http.StatusOK {
			_, _ = fmt.Fprintf(rw, "HTTP/1.1 %d PRIVATE_PASSWORD\r\nContent-Length: 0\r\n\r\n", status)
			_ = rw.Flush()
			return
		}
		_, _ = rw.WriteString("HTTP/1.1 200 Connection Established\r\n\r\nprefetched")
		if rw.Flush() == nil {
			_, _ = io.Copy(conn, rw)
		}
	}))
	server.Config.ErrorLog = log.New(io.Discard, "", 0)
	if secure {
		server.StartTLS()
	} else {
		server.Start()
	}
	t.Cleanup(server.Close)
	return server, requests
}

func assertTunnel(t *testing.T, conn net.Conn) {
	t.Helper()
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	greeting := make([]byte, len("prefetched"))
	if _, err := io.ReadFull(conn, greeting); err != nil || string(greeting) != "prefetched" {
		t.Fatalf("lost prefetched data: %q %v", greeting, err)
	}
	if _, err := io.WriteString(conn, "payload"); err != nil {
		t.Fatal(err)
	}
	echoed := make([]byte, len("payload"))
	if _, err := io.ReadFull(conn, echoed); err != nil || string(echoed) != "payload" {
		t.Fatalf("tunnel echo failed: %q %v", echoed, err)
	}
}

func TestHTTPConnectProxyAuthCertsAndFailures(t *testing.T) {
	for _, secure := range []bool{false, true} {
		t.Run(fmt.Sprintf("tunnel_tls=%v", secure), func(t *testing.T) {
			server, requests := httpProxy(t, secure, 200)
			proxyURL, _ := url.Parse(server.URL)
			proxyURL.User = url.UserPassword("user", "p@ss")
			dialer, err := New(proxyURL.String())
			if err != nil {
				t.Fatal(err)
			}
			if secure {
				roots := x509.NewCertPool()
				roots.AddCert(server.Certificate())
				dialer.tlsConfig.RootCAs = roots
			}
			ctx, cancel := context.WithCancel(context.Background())
			conn, err := dialer.DialContext(ctx, "tcp", "203.0.113.7:443")
			cancel()
			if err != nil {
				t.Fatal(err)
			}
			assertTunnel(t, conn)
			req := <-requests
			if req.Host != "203.0.113.7:443" || req.RequestURI != req.Host ||
				req.Header.Get("Proxy-Authorization") != "Basic "+base64.StdEncoding.EncodeToString([]byte("user:p@ss")) {
				t.Fatalf("unexpected CONNECT request: host=%s uri=%s auth=%q", req.Host, req.RequestURI, req.Header.Get("Proxy-Authorization"))
			}
		})
	}

	t.Run("rejects_untrusted_tls_and_407_without_leaking_credentials", func(t *testing.T) {
		tlsSrv, _ := httpProxy(t, true, 200)
		dialer, err := New(tlsSrv.URL)
		if err != nil {
			t.Fatal(err)
		}
		if conn, err := dialer.DialContext(context.Background(), "tcp", "203.0.113.7:443"); err == nil {
			conn.Close()
			t.Fatal("untrusted HTTPS proxy certificate accepted")
		}

		rejectSrv, _ := httpProxy(t, false, 407)
		u, _ := url.Parse(rejectSrv.URL)
		u.User = url.UserPassword("user", "PRIVATE_PASSWORD")
		d2, _ := New(u.String())
		if conn, err := d2.DialContext(context.Background(), "tcp", "127.0.0.1:1"); conn != nil || err == nil || !strings.Contains(err.Error(), "407") || strings.Contains(err.Error(), "PRIVATE_PASSWORD") {
			if conn != nil {
				conn.Close()
			}
			t.Fatalf("unsafe or missing proxy error: %v", err)
		}
	})
}

type socksRequest struct {
	host               string
	port               uint16
	username, password string
}

func socksProxy(t *testing.T, auth, reject bool) (string, <-chan socksRequest) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	requests := make(chan socksRequest, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
		r := bufio.NewReader(conn)
		readN := func(n int) ([]byte, bool) {
			buf := make([]byte, n)
			_, err := io.ReadFull(r, buf)
			return buf, err == nil
		}
		greeting, ok := readN(2)
		if !ok || greeting[0] != 5 {
			return
		}
		if _, ok := readN(int(greeting[1])); !ok {
			return
		}
		method := byte(0)
		if auth {
			method = 2
		}
		if _, err := conn.Write([]byte{5, method}); err != nil {
			return
		}
		var req socksRequest
		if auth {
			hdr, ok := readN(2)
			if !ok {
				return
			}
			user, ok := readN(int(hdr[1]))
			if !ok {
				return
			}
			plen, err := r.ReadByte()
			if err != nil {
				return
			}
			pass, ok := readN(int(plen))
			if !ok {
				return
			}
			req.username, req.password = string(user), string(pass)
			status := byte(0)
			if reject {
				status = 1
			}
			if _, err := conn.Write([]byte{1, status}); err != nil || reject {
				if reject {
					requests <- req
				}
				return
			}
		}
		hdr, ok := readN(4)
		if !ok || hdr[0] != 5 || hdr[1] != 1 {
			return
		}
		switch hdr[3] {
		case 1:
			ip, ok := readN(4)
			if !ok {
				return
			}
			req.host = net.IP(ip).String()
		case 4:
			ip, ok := readN(16)
			if !ok {
				return
			}
			req.host = net.IP(ip).String()
		case 3:
			n, err := r.ReadByte()
			if err != nil {
				return
			}
			host, ok := readN(int(n))
			if !ok {
				return
			}
			req.host = string(host)
		default:
			return
		}
		port, ok := readN(2)
		if !ok {
			return
		}
		req.port = binary.BigEndian.Uint16(port)
		requests <- req
		if _, err := conn.Write(append([]byte{5, 0, 0, 1, 127, 0, 0, 1, 0, 0}, []byte("prefetched")...)); err == nil {
			_, _ = io.Copy(conn, r)
		}
	}()
	return ln.Addr().String(), requests
}

func TestSOCKSProxyTunnelDNSAndAuth(t *testing.T) {
	for _, tc := range []struct {
		scheme, target string
		auth           bool
	}{
		{"socks5", "127.0.0.1:443", false},
		{"socks5", "localhost:443", true},
		{"socks5h", "telegram-test.invalid:443", true},
	} {
		t.Run(tc.scheme+"_"+tc.target, func(t *testing.T) {
			addr, requests := socksProxy(t, tc.auth, false)
			u := &url.URL{Scheme: tc.scheme, Host: addr}
			if tc.auth {
				u.User = url.UserPassword("user", "p@ss")
			}
			dialer, err := New(u.String())
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			conn, err := dialer.DialContext(ctx, "tcp", tc.target)
			cancel()
			if err != nil {
				t.Fatal(err)
			}
			assertTunnel(t, conn)
			req := <-requests
			if req.port != 443 ||
				(tc.scheme == "socks5h" && req.host != "telegram-test.invalid") ||
				(tc.scheme == "socks5" && net.ParseIP(req.host) == nil) ||
				(tc.auth && (req.username != "user" || req.password != "p@ss")) {
				t.Fatalf("unexpected SOCKS request: %+v", req)
			}
		})
	}

	t.Run("auth_failure_sanitized", func(t *testing.T) {
		addr, requests := socksProxy(t, true, true)
		u := &url.URL{Scheme: "socks5h", Host: addr, User: url.UserPassword("user", "PRIVATE_PASSWORD")}
		dialer, _ := New(u.String())
		conn, err := dialer.DialContext(context.Background(), "tcp", "telegram-test.invalid:443")
		if conn != nil {
			conn.Close()
		}
		if err == nil || strings.Contains(err.Error(), "PRIVATE_PASSWORD") {
			t.Fatalf("unsafe auth error: %v", err)
		}
		if req := <-requests; req.password != "PRIVATE_PASSWORD" {
			t.Fatal("wrong credentials sent")
		}
	})
}

func TestProxyHandshakeCancellationClosesConnection(t *testing.T) {
	for _, scheme := range []string{"http", "https", "socks5", "socks5h"} {
		t.Run(scheme, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			accepted, closed := make(chan struct{}), make(chan struct{})
			go func() {
				conn, err := ln.Accept()
				if err != nil {
					return
				}
				defer conn.Close()
				close(accepted)
				_, _ = io.Copy(io.Discard, conn)
				close(closed)
			}()
			dialer, _ := New(scheme + "://" + ln.Addr().String())
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			result := make(chan error, 1)
			go func() {
				conn, err := dialer.DialContext(ctx, "tcp", "127.0.0.1:443")
				if conn != nil {
					conn.Close()
				}
				result <- err
			}()
			<-accepted
			cancel()
			select {
			case err := <-result:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("cancellation lost: %v", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("proxy handshake did not stop")
			}
			select {
			case <-closed:
			case <-time.After(2 * time.Second):
				t.Fatal("canceled tunnel leaked connection")
			}
		})
	}
}

func TestEmptyProxyIgnoresEnvironment(t *testing.T) {
	for _, key := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY"} {
		t.Setenv(key, "socks5://127.0.0.1:1")
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		if conn, err := ln.Accept(); err == nil {
			defer conn.Close()
			_, _ = io.WriteString(conn, "prefetched")
			_, _ = io.Copy(conn, conn)
		}
	}()
	dialer, err := New("")
	if err != nil {
		t.Fatal(err)
	}
	conn, err := dialer.DialContext(context.Background(), "tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	assertTunnel(t, conn)
}
