package requestmeta

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestClientIP(t *testing.T) {
	tests := []struct {
		name       string
		remoteAddr string
		forwarded  string
		realIP     string
		want       string
	}{
		{"direct public peer", "198.51.100.20:12345", "", "", "198.51.100.20"},
		{"trusted loopback proxy", "127.0.0.1:12345", "203.0.113.12", "", "203.0.113.12"},
		{"rightmost forwarded address", "127.0.0.1:12345", "198.51.100.99, 203.0.113.12", "", "203.0.113.12"},
		{"mapped IPv4 addresses", "[::ffff:127.0.0.1]:12345", "::ffff:203.0.113.12", "", "203.0.113.12"},
		{"real IP fallback", "[::1]:12345", "invalid", "2001:db8::12", "2001:db8::12"},
		{"loopback without forwarding headers", "[::1]:12345", "", "", "::1"},
		{"untrusted peer ignores spoofed headers", "198.51.100.20:12345", "203.0.113.12", "203.0.113.13", "198.51.100.20"},
		{"unbracketed IPv6 without port", "2001:db8::20", "", "", "2001:db8::20"},
		{"invalid peer does not trust headers", "not-an-address", "203.0.113.12", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.RemoteAddr = tt.remoteAddr
			if tt.forwarded != "" {
				req.Header.Set("X-Forwarded-For", tt.forwarded)
			}
			if tt.realIP != "" {
				req.Header.Set("X-Real-IP", tt.realIP)
			}
			if got := ClientIP(req); got != tt.want {
				t.Fatalf("ClientIP() = %q, want %q", got, tt.want)
			}
		})
	}
	if got := ClientIP(nil); got != "" {
		t.Fatalf("ClientIP(nil) = %q, want empty", got)
	}
}

func TestIsHTTPS(t *testing.T) {
	tests := []struct {
		name           string
		remoteAddr     string
		directTLS      bool
		forwardedProto string
		want           bool
	}{
		{"direct TLS from public peer", "198.51.100.20:12345", true, "", true},
		{"loopback proxy forwards https", "127.0.0.1:12345", false, "https", true},
		{"ipv6 loopback proxy forwards https", "[::1]:12345", false, "HTTPS", true},
		{"private docker proxy forwards https", "172.18.0.2:12345", false, "https", true},
		{"multi-hop chain keeps client-facing https", "127.0.0.1:12345", false, "https, http", true},
		{"loopback proxy forwards http", "127.0.0.1:12345", false, "http", false},
		{"private lan http without forwarded header", "192.168.1.50:12345", false, "", false},
		{"direct public peer ignores spoofed forwarded proto", "198.51.100.20:12345", false, "https", false},
		{"direct public http peer", "198.51.100.20:12345", false, "", false},
		{"invalid peer ignores forwarded proto", "not-an-address", false, "https", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.RemoteAddr = tt.remoteAddr
			if tt.directTLS {
				req.TLS = &tls.ConnectionState{}
			}
			if tt.forwardedProto != "" {
				req.Header.Set("X-Forwarded-Proto", tt.forwardedProto)
			}
			if got := IsHTTPS(req); got != tt.want {
				t.Fatalf("IsHTTPS() = %v, want %v", got, tt.want)
			}
		})
	}
	if IsHTTPS(nil) {
		t.Fatal("IsHTTPS(nil) = true, want false")
	}
}
