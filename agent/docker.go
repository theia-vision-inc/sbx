package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/theia-vision-inc/sbx/spec"
)

// dockerError is a docker CLI command that failed to start or exited non-zero, with its last stderr line.
type dockerError struct {
	args   []string
	stderr string
	err    error
}

func (e *dockerError) Error() string {
	message := fmt.Sprintf("docker %s: %v", strings.Join(e.args, " "), e.err)
	if e.stderr != "" {
		message += ": " + e.stderr
	}
	return message
}

func (e *dockerError) Unwrap() error { return e.err }

// usesDocker reports whether the spec runs a container service or loads pulled images, either of which needs a Docker daemon.
func usesDocker(s *spec.Spec) bool {
	return len(s.Image.Pull) > 0 || slices.ContainsFunc(slices.Collect(maps.Values(s.Services)), func(service spec.Service) bool { return service.Image != "" })
}

// startDocker starts dockerd under the agent's supervision when no Docker daemon answers, then waits until one does; a
// pid file left in the state directory by a boot that never stopped dockerd is removed first.
func (a *Agent) startDocker(ctx context.Context) {
	err := docker(ctx, []string{"version"}, nil, io.Discard, io.Discard)
	if err == nil || ctx.Err() != nil {
		return
	}
	if _, lookErr := exec.LookPath("dockerd"); lookErr != nil {
		a.cfg.Log.Error("No Docker daemon answers and the guest has no dockerd, so container services cannot start", "error", err)
		return
	}
	pidfile := filepath.Join(a.cfg.State, "docker.pid")
	if rmErr := os.Remove(pidfile); rmErr != nil && !errors.Is(rmErr, fs.ErrNotExist) {
		a.cfg.Log.Warn("Stale dockerd pid file not removed; dockerd may refuse to start", "pidfile", pidfile, "error", rmErr)
	}
	a.cfg.Log.Info("No Docker daemon answers; starting dockerd", "error", err)
	daemon := &process{
		name: "dockerd",
		argv: []string{"dockerd", "--pidfile", pidfile},
		dir:  a.cfg.Dir,
		env:  os.Environ,
		logs: &logBuffer{followers: map[chan logLine]struct{}{}},
		log:  a.cfg.Log,
	}
	a.run(func() { daemon.supervise(ctx) })
	for docker(ctx, []string{"version"}, nil, io.Discard, io.Discard) != nil {
		select {
		case <-ctx.Done():
			return
		case <-time.After(readyInterval):
		}
	}
	a.cfg.Log.Info("Docker daemon answers")
}

// loadImages runs docker load for every file in the images directory, in name order, unless Docker already holds every
// pulled ref, as on a disk restored from a snapshot, and reports whether all loaded.
func (a *Agent) loadImages(ctx context.Context) bool {
	started := time.Now()
	if docker(ctx, append([]string{"image", "inspect", "--format", "{{.Id}}"}, a.cfg.Spec.Image.Pull...), nil, io.Discard, io.Discard) == nil {
		a.cfg.Log.Info("Images already in Docker", "count", len(a.cfg.Spec.Image.Pull))
		return true
	}
	entries, err := os.ReadDir(a.cfg.Images)
	if err != nil {
		a.cfg.Log.Error("Image load failed", "error", err)
		return false
	}
	for _, entry := range entries {
		if err := docker(ctx, []string{"load", "-i", filepath.Join(a.cfg.Images, entry.Name())}, nil, io.Discard, io.Discard); err != nil {
			if ctx.Err() == nil {
				a.cfg.Log.Error("Image load failed", "error", err)
			}
			return false
		}
	}
	a.cfg.Log.Info("Images loaded", "count", len(entries), "elapsed", time.Since(started))
	return true
}

func docker(ctx context.Context, args, env []string, stdout, stderr io.Writer) error {
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Env = append(os.Environ(), env...)
	tail := &tailWriter{}
	cmd.Stdout = stdout
	cmd.Stderr = io.MultiWriter(stderr, tail)
	if err := cmd.Run(); err != nil {
		return &dockerError{args: args, stderr: tail.lastLine(), err: err}
	}
	return nil
}

type tailWriter struct{ buf []byte }

func (t *tailWriter) Write(p []byte) (int, error) {
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - 4096; over > 0 {
		t.buf = t.buf[over:]
	}
	return len(p), nil
}

func (t *tailWriter) tail() string {
	return string(bytes.TrimRight(t.buf, "\r\n"))
}

func (t *tailWriter) lastLine() string {
	trimmed := bytes.TrimRight(t.buf, "\r\n")
	if i := bytes.LastIndexByte(trimmed, '\n'); i >= 0 {
		trimmed = trimmed[i+1:]
	}
	return string(trimmed)
}
