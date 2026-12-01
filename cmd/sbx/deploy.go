package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os/exec"
	"strings"
	"sync"

	"github.com/theia-vision-inc/sbx/agent"
	"github.com/theia-vision-inc/sbx/ingress"
	"github.com/theia-vision-inc/sbx/provider"
)

func deployCommand(ctx context.Context, s *session, args []string) error {
	s.flagSet()
	rest, err := s.parse(args, 1, 1)
	if err != nil {
		return err
	}
	_, dir, err := s.spec()
	if err != nil {
		return err
	}
	_, _, p, err := s.load(ctx)
	if err != nil {
		return err
	}
	id, err := resolveID(ctx, p, rest[0])
	if err != nil {
		return err
	}
	revision, archive, err := lastCommit(ctx, dir)
	if err != nil {
		return err
	}
	route, err := p.Route(ctx, id, agent.Port)
	if err != nil {
		return err
	}
	base, stop, err := forward(ctx, route, s.log)
	if err != nil {
		return err
	}
	defer stop()
	s.log.Info("Deploying the last commit", "id", id, "revision", revision, "bytes", archive.Len())
	if err := agent.NewClient(base, nil).Deploy(ctx, revision, archive, s.sys.stderr); err != nil {
		return err
	}
	return s.print(struct {
		ID       string `json:"id"`
		Revision string `json:"revision"`
	}{id, revision})
}

// gitError is a git command that failed, with the last thing git said.
type gitError struct {
	Args   []string
	Stderr string
	Err    error
}

func (e *gitError) Error() string {
	if e.Stderr != "" {
		return fmt.Sprintf("git %s: %s", strings.Join(e.Args, " "), e.Stderr)
	}
	return fmt.Sprintf("git %s: %v", strings.Join(e.Args, " "), e.Err)
}

func (e *gitError) Unwrap() error { return e.Err }

func git(ctx context.Context, dir string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		lines := strings.Split(strings.TrimSpace(stderr.String()), "\n")
		return nil, &gitError{Args: args, Stderr: lines[len(lines)-1], Err: err}
	}
	return out, nil
}

// lastCommit returns HEAD's revision and its project directory as a gzip tar rooted at that directory.
func lastCommit(ctx context.Context, dir string) (string, *bytes.Buffer, error) {
	head, err := git(ctx, dir, "rev-parse", "HEAD")
	if err != nil {
		return "", nil, err
	}
	prefix, err := git(ctx, dir, "rev-parse", "--show-prefix")
	if err != nil {
		return "", nil, err
	}
	revision := strings.TrimSpace(string(head))
	tarball, err := git(ctx, dir, "archive", "--format=tar", revision+":"+strings.TrimSpace(string(prefix)))
	if err != nil {
		return "", nil, err
	}
	var archive bytes.Buffer
	zw := gzip.NewWriter(&archive)
	if _, err := zw.Write(tarball); err != nil {
		return "", nil, err
	}
	return revision, &archive, zw.Close()
}

// forward serves a loopback address whose every connection is carried over route, and returns its base URL.
func forward(ctx context.Context, route provider.Route, log *slog.Logger) (string, func(), error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	ctx, cancel := context.WithCancel(ctx)
	var conns sync.WaitGroup
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			conns.Add(1)
			go func() {
				defer conns.Done()
				defer conn.Close()
				upstream, err := ingress.Dial(ctx, ingress.Route(route))
				if err != nil {
					log.Warn("The route to the guest agent failed", "error", err)
					return
				}
				defer upstream.Close()
				stop := context.AfterFunc(ctx, func() { conn.Close(); upstream.Close() })
				defer stop()
				done := make(chan struct{}, 2)
				go func() { io.Copy(upstream, conn); done <- struct{}{} }()
				go func() { io.Copy(conn, upstream); done <- struct{}{} }()
				<-done
			}()
		}
	}()
	return "http://" + l.Addr().String(), func() {
		l.Close()
		cancel()
		conns.Wait()
	}, nil
}
