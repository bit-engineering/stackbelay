package web

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestProxyProtoMiddlewareNoConn(t *testing.T) {
	t.Parallel()

	handler := proxyProto(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if proxySSL(r) {
			t.Error("proxySSL() = true, want false (no connection in context)")
		}
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
}

func TestProxyProtoMiddlewareNonProxyConn(t *testing.T) {
	t.Parallel()

	// A plain net.Conn (not *proxyproto.Conn) must be ignored.
	var d net.Dialer
	conn, err := d.DialContext(t.Context(), "tcp", "127.0.0.1:1")
	if err == nil {
		conn.Close()
	}

	handler := proxyProto(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if proxySSL(r) {
			t.Error("proxySSL() = true, want false (non-proxyproto connection)")
		}
		w.WriteHeader(http.StatusOK)
	}))

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
	ctx := context.WithValue(req.Context(), connCtxKey{}, conn)
	req = req.WithContext(ctx)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
}

func TestIsHTTPSWithProxySSL(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		setup     func(*http.Request)
		wantHTTPS bool
	}{
		{"no TLS, no proxy", func(r *http.Request) {}, false},
		{"X-Forwarded-Proto https", func(r *http.Request) {
			r.Header.Set("X-Forwarded-Proto", "https")
		}, true},
		{"X-Forwarded-Proto http", func(r *http.Request) {
			r.Header.Set("X-Forwarded-Proto", "http")
		}, false},
		{"proxy SSL set", func(r *http.Request) {
			ctx := context.WithValue(r.Context(), proxySSLKey{}, true)
			*r = *r.WithContext(ctx)
		}, true},
		{"proxy SSL not set", func(r *http.Request) {
			ctx := context.WithValue(r.Context(), proxySSLKey{}, false)
			*r = *r.WithContext(ctx)
		}, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
			tt.setup(r)
			if got := isHTTPS(r); got != tt.wantHTTPS {
				t.Errorf("isHTTPS() = %v, want %v", got, tt.wantHTTPS)
			}
		})
	}
}
