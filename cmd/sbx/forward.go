package main

import (
	"context"
	"io"
	"net"
	"strconv"

	"github.com/theia-vision-inc/sbx/ingress"
)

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
	for {
		conn, err := l.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
		go func() {
			defer conn.Close()
			route, err := p.Route(ctx, id, port)
			if err != nil {
				s.log.WarnContext(ctx, "Forward could not get a route", "id", id, "port", port, "error", err)
				return
			}
			upstream, err := ingress.Dial(ctx, route)
			if err != nil {
				s.log.WarnContext(ctx, "Forward could not reach the guest port", "id", id, "port", port, "error", err)
				return
			}
			defer upstream.Close()
			defer context.AfterFunc(ctx, func() { conn.Close(); upstream.Close() })()
			done := make(chan struct{}, 2)
			go func() { io.Copy(conn, upstream); done <- struct{}{} }()
			go func() { io.Copy(upstream, conn); done <- struct{}{} }()
			<-done
		}()
	}
}
