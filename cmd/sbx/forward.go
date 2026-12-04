package main

import (
	"context"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/theia-vision-inc/sbx/ingress"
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
	var backoff time.Duration
	for {
		conn, err := l.Accept()
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			backoff = min(max(2*backoff, 5*time.Millisecond), time.Second)
			s.log.WarnContext(ctx, "Forward could not accept a connection", "error", err, "retry_in", backoff.String())
			select {
			case <-ctx.Done():
			case <-time.After(backoff):
			}
			continue
		}
		backoff = 0
		open.Go(func() {
			defer conn.Close()
			upstream, err := f.dial(conns)
			if err != nil {
				s.log.WarnContext(ctx, "Forward could not reach the guest port", "id", id, "port", port, "error", err)
				return
			}
			defer upstream.Close()
			defer context.AfterFunc(conns, func() { conn.Close(); upstream.Close() })()
			ingress.Splice(conn, upstream)
		})
	}
	finished := make(chan struct{})
	go func() { open.Wait(); close(finished) }()
	select {
	case <-finished:
	case <-time.After(forwardGrace):
		closeConns()
		<-finished
	}
	return nil
}

type forward struct {
	p    provider.Provider
	id   string
	port int

	mu    sync.Mutex
	route provider.Route
	gen   int
}

func (f *forward) dial(ctx context.Context) (net.Conn, error) {
	route, gen, err := f.routeAfter(ctx, 0)
	if err != nil {
		return nil, err
	}
	if conn, err := ingress.Dial(ctx, route); err == nil {
		return conn, nil
	}
	if route, _, err = f.routeAfter(ctx, gen); err != nil {
		return nil, err
	}
	return ingress.Dial(ctx, route)
}

func (f *forward) routeAfter(ctx context.Context, stale int) (provider.Route, int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.gen > stale {
		return f.route, f.gen, nil
	}
	route, err := f.p.Route(ctx, f.id, f.port)
	if err != nil {
		return provider.Route{}, 0, err
	}
	f.route = route
	f.gen++
	return route, f.gen, nil
}
