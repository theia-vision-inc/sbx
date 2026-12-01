package ingress

import (
	"crypto/subtle"
	"log/slog"
	"net"
	"net/http"

	"github.com/coder/websocket"
)

// TokenHeader carries a bridge's token when the bridge was given one.
const TokenHeader = "X-Sbx-Bridge-Token"

// Bridge serves TCP over WebSocket at the root of its mount to target, the one address it reaches, requiring token in TokenHeader when token is set.
func Bridge(target, token string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (r.URL.Path != "/" && r.URL.Path != "") || r.URL.RawQuery != "" {
			slog.InfoContext(r.Context(), "Bridge refused a connection", "reason", "not the root path")
			http.NotFound(w, r)
			return
		}
		if token != "" && subtle.ConstantTimeCompare([]byte(r.Header.Get(TokenHeader)), []byte(token)) != 1 {
			slog.InfoContext(r.Context(), "Bridge refused a connection", "reason", "wrong or missing token")
			http.Error(w, "", http.StatusForbidden)
			return
		}
		var d net.Dialer
		upstream, err := d.DialContext(r.Context(), "tcp", target)
		if err != nil {
			slog.InfoContext(r.Context(), "Bridge target unreachable", "target", target, "error", err)
			http.Error(w, "", http.StatusBadGateway)
			return
		}
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			upstream.Close()
			slog.InfoContext(r.Context(), "Bridge refused a connection", "reason", "WebSocket upgrade failed", "error", err)
			return
		}
		splice(websocket.NetConn(r.Context(), ws, websocket.MessageBinary), upstream)
	})
}
