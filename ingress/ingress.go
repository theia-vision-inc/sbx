// Package ingress is the shared ingress: an HTTPS front on 443 with the wildcard certificate,
// an SNI router that passes raw TLS through on extra ports, and the TCP-over-WebSocket bridges
// that carry both into a sandbox whose provider lacks the ports.
package ingress

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/theia-vision-inc/sbx/ingress/bridge"
)

const (
	httpsPort    = 443
	helloTimeout = 10 * time.Second
)

// Route is where a public name leads: a ws:// or wss:// bridge endpoint with its headers, or tcp://host:port, and how often a connection kept open resolves it again, never when zero.
type Route struct {
	Endpoint string
	Header   http.Header
	Refresh  time.Duration
}

// Config is what the ingress serves: the wildcard certificate, the provider's routes and the idle time after which it stops.
type Config struct {
	Certs   CertSource
	Resolve func(ctx context.Context, host string, port int) (Route, error)
	Idle    time.Duration
}

// Run serves the HTTPS front and each passthrough listener by its public port until ctx ends or, with Idle set, no routed connection has been open for Idle.
func Run(ctx context.Context, cfg Config, front net.Listener, passthrough map[int]net.Listener) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	s := &server{cfg: cfg, idle: newIdle(cfg.Idle, cancel)}
	listeners := map[net.Listener]func(context.Context, net.Conn){
		front: s.serveFront,
	}
	for port, l := range passthrough {
		listeners[l] = func(ctx context.Context, conn net.Conn) { s.servePassthrough(ctx, conn, port) }
	}
	stop := context.AfterFunc(ctx, func() {
		for l := range listeners {
			l.Close()
		}
	})
	defer stop()
	errs := make(chan error, len(listeners))
	for l, serve := range listeners {
		go func() { errs <- s.accept(ctx, l, serve) }()
	}
	var first error
	for range listeners {
		if err := <-errs; err != nil && first == nil {
			first = err
			cancel()
		}
	}
	s.conns.Wait()
	s.idle.close()
	return first
}

type server struct {
	cfg   Config
	idle  *idle
	conns sync.WaitGroup
}

func (s *server) accept(ctx context.Context, l net.Listener, serve func(context.Context, net.Conn)) error {
	for {
		conn, err := l.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		s.conns.Add(1)
		go func() {
			defer s.conns.Done()
			defer conn.Close()
			stop := context.AfterFunc(ctx, func() { conn.Close() })
			defer stop()
			serve(ctx, conn)
		}()
	}
}

func (s *server) serveFront(ctx context.Context, conn net.Conn) {
	session := tls.Server(conn, &tls.Config{GetCertificate: s.cfg.Certs.GetCertificate, MinVersion: tls.VersionTLS12})
	handshake, cancel := context.WithTimeout(ctx, helloTimeout)
	defer cancel()
	if err := session.HandshakeContext(handshake); err != nil {
		slog.InfoContext(ctx, "Ingress refused a connection", "port", httpsPort, "reason", "TLS handshake failed", "error", err)
		return
	}
	host := session.ConnectionState().ServerName
	upstream, route := s.open(ctx, host, httpsPort)
	if upstream == nil {
		return
	}
	s.idle.open()
	defer s.idle.done()
	defer s.refresh(ctx, host, httpsPort, route)()
	defer context.AfterFunc(ctx, func() { upstream.Close() })()
	bridge.Splice(session, upstream)
}

func (s *server) servePassthrough(ctx context.Context, conn net.Conn, port int) {
	conn.SetReadDeadline(time.Now().Add(helloTimeout))
	host, hello, err := readHello(conn)
	if err != nil {
		slog.InfoContext(ctx, "Ingress refused a connection", "port", port, "reason", "no TLS ClientHello", "error", err)
		return
	}
	conn.SetReadDeadline(time.Time{})
	upstream, route := s.open(ctx, host, port)
	if upstream == nil {
		return
	}
	s.idle.open()
	defer s.idle.done()
	defer s.refresh(ctx, host, port, route)()
	defer context.AfterFunc(ctx, func() { upstream.Close() })()
	if _, err := upstream.Write(hello); err != nil {
		upstream.Close()
		slog.InfoContext(ctx, "Ingress route failed", "host", host, "port", port, "error", err)
		return
	}
	bridge.Splice(conn, upstream)
}

func (s *server) open(ctx context.Context, host string, port int) (io.ReadWriteCloser, Route) {
	if host == "" {
		slog.InfoContext(ctx, "Ingress refused a connection", "port", port, "reason", "no server name")
		return nil, Route{}
	}
	route, err := s.cfg.Resolve(ctx, host, port)
	if err != nil {
		slog.WarnContext(ctx, "Ingress refused a connection", "host", host, "port", port, "reason", "route lookup failed", "error", err)
		return nil, Route{}
	}
	if route.Endpoint == "" {
		slog.InfoContext(ctx, "Ingress refused a connection", "host", host, "port", port, "reason", "no route")
		return nil, Route{}
	}
	upstream, err := Dial(ctx, route)
	if err != nil {
		slog.InfoContext(ctx, "Ingress route failed", "host", host, "port", port, "error", err)
		return nil, Route{}
	}
	return upstream, route
}

func (s *server) refresh(ctx context.Context, host string, port int, route Route) func() {
	return Refresh(ctx, route.Refresh, func(ctx context.Context) error {
		_, err := s.cfg.Resolve(ctx, host, port)
		return err
	})
}

// Refresh calls resolve every interval until the returned stop is called, logging a failure and trying again at the next tick; a zero interval never calls it.
func Refresh(ctx context.Context, interval time.Duration, resolve func(context.Context) error) (stop func()) {
	if interval <= 0 {
		return func() {}
	}
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if err := resolve(ctx); err != nil && ctx.Err() == nil {
					slog.WarnContext(ctx, "Refreshing a route failed; trying again at the next refresh", "refresh", interval.String(), "error", err)
				}
			}
		}
	}()
	return func() {
		cancel()
		<-done
	}
}

// Dial opens a byte stream to route: a WebSocket bridge, or a direct TCP dial.
func Dial(ctx context.Context, route Route) (io.ReadWriteCloser, error) {
	endpoint, err := url.Parse(route.Endpoint)
	if err != nil {
		return nil, err
	}
	switch endpoint.Scheme {
	case "tcp":
		var d net.Dialer
		return d.DialContext(ctx, "tcp", endpoint.Host)
	case "ws", "wss":
		ws, _, err := websocket.Dial(ctx, route.Endpoint, &websocket.DialOptions{HTTPHeader: route.Header, Subprotocols: []string{bridge.Subprotocol}})
		if err != nil {
			return nil, err
		}
		return bridge.NetConn(ctx, ws), nil
	}
	return nil, fmt.Errorf("endpoint scheme %q is not tcp, ws or wss", endpoint.Scheme)
}

var errHelloRead = errors.New("ClientHello read")

// helloConn feeds crypto/tls the client's bytes and drops whatever the parser would send back.
type helloConn struct {
	net.Conn
	r io.Reader
}

func (c helloConn) Read(p []byte) (int, error)  { return c.r.Read(p) }
func (c helloConn) Write(p []byte) (int, error) { return 0, io.ErrClosedPipe }

func readHello(conn net.Conn) (string, []byte, error) {
	var read bytes.Buffer
	var hello *tls.ClientHelloInfo
	err := tls.Server(helloConn{Conn: conn, r: io.TeeReader(conn, &read)}, &tls.Config{
		GetConfigForClient: func(info *tls.ClientHelloInfo) (*tls.Config, error) {
			hello = info
			return nil, errHelloRead
		},
	}).Handshake()
	if hello == nil {
		return "", nil, err
	}
	return hello.ServerName, read.Bytes(), nil
}

type idle struct {
	mu     sync.Mutex
	after  time.Duration
	count  int
	timer  *time.Timer
	cancel context.CancelFunc
}

func newIdle(after time.Duration, cancel context.CancelFunc) *idle {
	i := &idle{after: after, cancel: cancel}
	if after > 0 {
		i.timer = time.AfterFunc(after, i.fire)
	}
	return i
}

func (i *idle) open() {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.count++
	if i.timer != nil {
		i.timer.Stop()
	}
}

func (i *idle) done() {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.count--
	if i.count == 0 && i.timer != nil {
		i.timer.Reset(i.after)
	}
}

func (i *idle) fire() {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.count == 0 {
		slog.Info("Ingress stopped after being idle", "idle", i.after.String())
		i.cancel()
	}
}

func (i *idle) close() {
	if i.timer != nil {
		i.timer.Stop()
	}
}
