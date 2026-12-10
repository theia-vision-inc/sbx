package main

import (
	"context"
	"io"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/theia-vision-inc/sbx/ingress"
	"github.com/theia-vision-inc/sbx/ingress/bridge"
	"github.com/theia-vision-inc/sbx/provider"
)

const forwardGrace = 5 * time.Second

func forwardCommand(ctx context.Context, s *session, args []string) error {
	s.flagSet()
	listen := s.flags.String("listen", "127.0.0.1:0", "the local address to listen on")
	rest, err := s.parse(args, 2, 2)
	if err != nil {
		return err
	}
	port, err := strconv.Atoi(rest[1])
	if err != nil || port < 1 || port > 65535 {
		s.flags.Usage()
		return usageError{}
	}
	_, _, p, err := s.load(ctx)
	if err != nil {
		return err
	}
	id, err := resolveID(ctx, p, rest[0])
	if err != nil {
		return err
	}
	var lc net.ListenConfig
	l, err := lc.Listen(ctx, "tcp", *listen)
	if err != nil {
		return err
	}
	defer l.Close()
	stop := context.AfterFunc(ctx, func() { l.Close() })
	defer stop()
	if err := s.print(struct {
		Listen string `json:"listen"`
	}{l.Addr().String()}); err != nil {
		return err
	}
	conns, closeConns := context.WithCancel(context.WithoutCancel(ctx))
	defer closeConns()
	f := &forward{p: p, id: id, port: port}
	var open sync.WaitGroup
	for {
		conn, err := l.Accept()
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			s.log.WarnContext(ctx, "Forward could not accept a connection and retries in a second", "error", err)
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
			}
			continue
		}
		open.Go(func() {
			defer conn.Close()
			upstream, refresh, err := f.dial(conns)
			if err != nil {
				s.log.WarnContext(ctx, "Forward could not reach the guest port", "id", id, "port", port, "error", err)
				return
			}
			defer upstream.Close()
			defer ingress.Refresh(conns, refresh, func(ctx context.Context) error {
				_, err := p.Route(ctx, id, port)
				return err
			})()
			defer context.AfterFunc(conns, func() { conn.Close(); upstream.Close() })()
			bridge.Splice(conn, upstream)
		})
	}
	grace := time.AfterFunc(forwardGrace, func() {
		s.log.WarnContext(ctx, "Forward closed the connections still open after its grace", "grace", forwardGrace.String())
		closeConns()
	})
	open.Wait()
	grace.Stop()
	return nil
}

type forward struct {
	p    provider.Provider
	id   string
	port int

	mu     sync.Mutex
	route  provider.Route
	gen    int
	looked time.Time
}

func (f *forward) dial(ctx context.Context) (io.ReadWriteCloser, time.Duration, error) {
	route, gen, err := f.routeAfter(ctx, 0)
	if err != nil {
		return nil, 0, err
	}
	conn, err := ingress.Dial(ctx, route)
	if err != nil {
		if route, _, err = f.routeAfter(ctx, gen); err != nil {
			return nil, 0, err
		}
		conn, err = ingress.Dial(ctx, route)
	}
	return conn, route.Refresh, err
}

func (f *forward) routeAfter(ctx context.Context, stale int) (provider.Route, int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.gen > stale && (f.route.Refresh == 0 || time.Since(f.looked) < f.route.Refresh) {
		return f.route, f.gen, nil
	}
	route, err := f.p.Route(ctx, f.id, f.port)
	if err != nil {
		return provider.Route{}, 0, err
	}
	f.route, f.looked = route, time.Now()
	f.gen++
	return route, f.gen, nil
}
