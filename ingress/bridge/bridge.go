// Package bridge is the ingress's TCP-over-WebSocket bridge: the guest-side handler bound to one target and the
// half-closable stream both ends carry, with no dependency beyond the WebSocket library so the guest agent can mount it.
package bridge

import (
	"context"
	"crypto/subtle"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"

	"github.com/coder/websocket"
)

// TokenHeader carries a bridge's token when the bridge was given one.
const TokenHeader = "X-Sbx-Bridge-Token"

// Subprotocol is the WebSocket subprotocol under which both ends carry a stream that can half-close.
const Subprotocol = "sbx-half-close"

// Handler serves TCP over WebSocket at the root of its mount to target, the one address it reaches, requiring token in TokenHeader when token is set.
func Handler(target, token string) http.Handler {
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
		ws, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{Subprotocol}})
		if err != nil {
			upstream.Close()
			slog.InfoContext(r.Context(), "Bridge refused a connection", "reason", "WebSocket upgrade failed", "error", err)
			return
		}
		Splice(upstream, NetConn(r.Context(), ws))
	})
}

// Splice copies both ways between a and b, passing each side's end of stream on as a half-close when both sides can
// half-close, and closes both once both directions end; when either side cannot, the first end of stream closes both.
func Splice(a, b io.ReadWriteCloser) {
	_, okA := a.(halfCloser)
	_, okB := b.(halfCloser)
	half := okA && okB
	done := make(chan struct{}, 2)
	pipe := func(dst, src io.ReadWriteCloser) {
		_, err := io.Copy(dst, src)
		if err != nil || !half || dst.(halfCloser).CloseWrite() != nil {
			a.Close()
			b.Close()
		}
		done <- struct{}{}
	}
	go pipe(a, b)
	go pipe(b, a)
	<-done
	<-done
	a.Close()
	b.Close()
}

type halfCloser interface {
	CloseWrite() error
}

// NetConn carries a byte stream over ws as binary messages. Under Subprotocol an empty message is the sender's end of stream;
// with a peer that did not negotiate it, the stream is coder/websocket's NetConn, which cannot half-close.
func NetConn(ctx context.Context, ws *websocket.Conn) io.ReadWriteCloser {
	if ws.Subprotocol() != Subprotocol {
		return websocket.NetConn(ctx, ws, websocket.MessageBinary)
	}
	ws.SetReadLimit(-1)
	return &conn{ctx: ctx, ws: ws}
}

type conn struct {
	ctx   context.Context
	ws    *websocket.Conn
	r     io.Reader
	empty bool
	eof   bool
}

func (c *conn) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	for !c.eof {
		if c.r == nil {
			typ, r, err := c.ws.Reader(c.ctx)
			if err != nil {
				return 0, err
			}
			if typ != websocket.MessageBinary {
				return 0, errors.New("the bridge stream received a text message")
			}
			c.r, c.empty = r, true
		}
		n, err := c.r.Read(p)
		if n > 0 {
			c.empty = false
		}
		if err == io.EOF {
			c.r, c.eof, err = nil, c.empty, nil
		}
		if n > 0 || err != nil {
			return n, err
		}
	}
	return 0, io.EOF
}

func (c *conn) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if err := c.ws.Write(c.ctx, websocket.MessageBinary, p); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (c *conn) CloseWrite() error {
	return c.ws.Write(c.ctx, websocket.MessageBinary, nil)
}

func (c *conn) Close() error {
	return c.ws.Close(websocket.StatusNormalClosure, "")
}
