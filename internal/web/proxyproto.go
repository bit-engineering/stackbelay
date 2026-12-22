package web

import (
	"context"
	"net"
	"net/http"

	"github.com/pires/go-proxyproto"
)

// connCtxKey is the context key for the raw net.Conn of a request.
// Set by http.Server.ConnContext in cmd/manager/main.go.
type connCtxKey struct{}

// proxySSLKey is the context key for the PROXY protocol SSL state.
// Set by the proxyProto middleware when a trusted PROXY v2 header with
// an SSL TLV is present.
type proxySSLKey struct{}

// ConnContext returns a ConnContext function for http.Server that stores
// the connection in the request context, so the proxyProto middleware can
// inspect it.
func ConnContext(ctx context.Context, c net.Conn) context.Context {
	return context.WithValue(ctx, connCtxKey{}, c)
}

// proxySSL reports whether the PROXY protocol header of this request
// indicates an SSL/TLS connection between the client and the proxy
// (PROXY v2 SSL TLV, PP2_CLIENT_SSL bit). False for direct connections,
// untrusted PROXY headers, and PROXY v1 (which has no SSL info).
func proxySSL(r *http.Request) bool {
	v, _ := r.Context().Value(proxySSLKey{}).(bool)
	return v
}

// proxyProto middleware extracts the SSL state from a trusted PROXY
// protocol v2 header (issue #62). The listener (cmd/manager/main.go)
// already sets r.RemoteAddr to the PROXY source address for trusted
// connections; this middleware only adds the SSL TLV information.
//
// The connection must be stored in the request context via ConnContext.
func proxyProto(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, _ := r.Context().Value(connCtxKey{}).(net.Conn)
		if pc, ok := conn.(*proxyproto.Conn); ok {
			if h := pc.ProxyHeader(); h != nil && h.Version == 2 {
				if tlvs, err := h.TLVs(); err == nil {
					for _, tlv := range tlvs {
						if tlv.Type == proxyproto.PP2_TYPE_SSL && len(tlv.Value) > 0 {
							// First byte of the SSL TLV value is the client
							// SSL field; bit 0 (PP2_CLIENT_SSL) means the
								// client connected to the proxy over SSL/TLS.
							if tlv.Value[0]&0x01 != 0 {
								ctx := context.WithValue(r.Context(), proxySSLKey{}, true)
								r = r.WithContext(ctx)
							}
							break
						}
					}
				}
			}
		}
		next.ServeHTTP(w, r)
	})
}
