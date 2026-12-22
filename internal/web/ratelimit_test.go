package web

import (
	"net/http/httptest"
	"testing"
)

func TestClientIP(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		remoteAddr string
		want       string
	}{
		{"IPv4 with port", "192.168.1.100:54321", "192.168.1.100"},
		{"IPv6 with port", "[2001:db8::1]:54321", "2001:db8::1"},
		{"bare IPv4", "192.168.1.100", "192.168.1.100"},
		{"empty", "", ""},
		{"IPv4 loopback", "127.0.0.1:8080", "127.0.0.1"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequestWithContext(t.Context(), "GET", "/", nil)
			r.RemoteAddr = tt.remoteAddr
			if got := clientIP(r); got != tt.want {
				t.Errorf("clientIP() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestLimiterKey(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		username   string
		remoteAddr string
		want       string
	}{
		{
			name:       "normalizes username case",
			username:   "Admin",
			remoteAddr: "10.0.0.1:1234",
			want:       "admin|10.0.0.1",
		},
		{
			name:       "different IPs produce different keys",
			username:   "admin",
			remoteAddr: "10.0.0.2:1234",
			want:       "admin|10.0.0.2",
		},
		{
			name:       "empty RemoteAddr",
			username:   "admin",
			remoteAddr: "",
			want:       "admin|",
		},
		{
			name:       "IPv6",
			username:   "admin",
			remoteAddr: "[::1]:8080",
			want:       "admin|::1",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequestWithContext(t.Context(), "POST", "/login", nil)
			r.RemoteAddr = tt.remoteAddr
			if got := limiterKey(tt.username, r); got != tt.want {
				t.Errorf("limiterKey() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestLimiterKeyDifferentIPsAreIndependent(t *testing.T) {
	t.Parallel()

	// Same username from different IPs must produce different keys,
	// so an attacker from one IP cannot lock out the legitimate user
	// from another IP (issue #63).
	r1 := httptest.NewRequestWithContext(t.Context(), "POST", "/login", nil)
	r1.RemoteAddr = "192.168.1.1:1234"
	r2 := httptest.NewRequestWithContext(t.Context(), "POST", "/login", nil)
	r2.RemoteAddr = "192.168.1.2:1234"

	k1 := limiterKey("admin", r1)
	k2 := limiterKey("admin", r2)
	if k1 == k2 {
		t.Errorf("same key %q for different IPs; want independent keys", k1)
	}
}
