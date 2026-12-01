package main

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"net"
	"os/exec"
	"strings"

	"github.com/theia-vision-inc/sbx/agent"
	"github.com/theia-vision-inc/sbx/ingress"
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
	dial := func(ctx context.Context) (net.Conn, error) { return ingress.Dial(ctx, ingress.Route(route)) }
	s.log.Info("Deploying the last commit", "id", id, "revision", revision, "bytes", archive.Len())
	if err := agent.NewDialClient(nil, dial).Deploy(ctx, revision, archive, s.sys.stderr); err != nil {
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
