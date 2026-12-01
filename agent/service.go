package agent

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/theia-vision-inc/sbx/spec"
)

const (
	logLines     = 1000
	maxLine      = 64 << 10
	followBuffer = 256
	restartDelay = time.Second
)

type process struct {
	name    string
	argv    []string
	dir     string
	env     func() []string
	logs    *logBuffer
	restart chan chan struct{}
	log     *slog.Logger
}

func (p *process) supervise(ctx context.Context) {
	var restarted chan struct{}
	for {
		run, stop := context.WithCancel(ctx)
		cmd := command(run, p.dir, p.argv, p.env())
		stdout, stderr := p.logs.writer(p.name, "stdout"), p.logs.writer(p.name, "stderr")
		cmd.Stdout, cmd.Stderr = stdout, stderr
		exited := make(chan error, 1)
		if err := cmd.Start(); err != nil {
			p.log.Error("Service failed to start", "service", p.name, "error", err)
			exited <- err
		} else {
			p.log.Info("Service started", "service", p.name, "pid", cmd.Process.Pid)
			go func() { exited <- wait(cmd) }()
		}
		if restarted != nil {
			close(restarted)
			restarted = nil
		}
		select {
		case <-ctx.Done():
			stop()
			<-exited
			return
		case restarted = <-p.restart:
			stop()
			<-exited
			stdout.flush()
			stderr.flush()
			p.log.Info("Service restarted", "service", p.name)
			continue
		case <-exited:
			stop()
			stdout.flush()
			stderr.flush()
		}
		p.log.Warn("Service exited", "service", p.name, "exit_code", exitCode(cmd), "restart_in", restartDelay)
		select {
		case <-ctx.Done():
			return
		case restarted = <-p.restart:
		case <-time.After(restartDelay):
		}
	}
}

// restartNow asks a supervisor to restart its service and waits until it has.
func restartNow(ctx context.Context, restart chan chan struct{}) {
	restarted := make(chan struct{})
	select {
	case restart <- restarted:
	case <-ctx.Done():
		return
	}
	select {
	case <-restarted:
	case <-ctx.Done():
	}
}

type logBuffer struct {
	mu        sync.Mutex
	lines     []logLine
	followers map[chan logLine]struct{}
}

func (b *logBuffer) add(line logLine) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.lines = append(b.lines, line)
	if len(b.lines) > logLines {
		b.lines = b.lines[1:]
	}
	for follower := range b.followers {
		select {
		case follower <- line:
		default:
		}
	}
}

func (b *logBuffer) read(follow bool) ([]logLine, <-chan logLine, func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	lines := slices.Clone(b.lines)
	if !follow {
		return lines, nil, func() {}
	}
	follower := make(chan logLine, followBuffer)
	b.followers[follower] = struct{}{}
	return lines, follower, func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		delete(b.followers, follower)
	}
}

func (b *logBuffer) writer(service, stream string) *lineWriter {
	return &lineWriter{emit: func(line string) { b.add(logLine{Service: service, Stream: stream, Line: line}) }}
}

type lineWriter struct {
	emit    func(string)
	partial []byte
}

func (w *lineWriter) Write(p []byte) (int, error) {
	n := len(p)
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			w.partial = append(w.partial, p...)
			if len(w.partial) >= maxLine {
				w.flush()
			}
			break
		}
		w.partial = append(w.partial, p[:i]...)
		w.emit(strings.TrimSuffix(string(w.partial), "\r"))
		w.partial = w.partial[:0]
		p = p[i+1:]
	}
	return n, nil
}

func (w *lineWriter) flush() {
	if len(w.partial) > 0 {
		w.emit(string(w.partial))
		w.partial = w.partial[:0]
	}
}

func containerName(service string) string { return "sbx-" + service }

type container struct {
	name    string
	service spec.Service
	restart chan chan struct{}
}

// superviseContainer starts c and recreates it on each restart request, abandoning a start still in progress.
func (a *Agent) superviseContainer(ctx context.Context, c *container) {
	var waiting []chan struct{}
	for {
		attempt, stop := context.WithCancel(ctx)
		started := make(chan struct{})
		go func() {
			defer close(started)
			a.runContainer(attempt, c.name, c.service)
		}()
		select {
		case next := <-c.restart:
			stop()
			<-started
			waiting = append(waiting, next)
			continue
		case <-started:
			stop()
		}
		for _, w := range waiting {
			close(w)
		}
		waiting = nil
		select {
		case <-ctx.Done():
			return
		case next := <-c.restart:
			waiting = append(waiting, next)
			a.cfg.Log.Info("Container recreated", "service", c.name)
		}
	}
}

func (a *Agent) runContainer(ctx context.Context, name string, service spec.Service) {
	for {
		err := a.startContainer(ctx, name, service)
		if err == nil {
			a.cfg.Log.Info("Container started", "service", name)
			return
		}
		if ctx.Err() != nil {
			return
		}
		a.cfg.Log.Error("Container failed to start", "service", name, "error", err, "retry_in", restartDelay)
		select {
		case <-ctx.Done():
			return
		case <-time.After(restartDelay):
		}
	}
}

func (a *Agent) startContainer(ctx context.Context, name string, service spec.Service) error {
	container := containerName(name)
	_ = docker(ctx, []string{"stop", "--time", strconv.Itoa(int(stopGrace.Seconds())), container}, nil, io.Discard, io.Discard)
	if err := docker(ctx, []string{"rm", "--force", container}, nil, io.Discard, io.Discard); err != nil {
		return err
	}
	env := environ(a.currentLaunch(), service.Env, nil)
	args := []string{"run", "--detach", "--name", container, "--restart", "unless-stopped", "--network", "host"}
	var names []string
	for _, kv := range env {
		key, _, _ := strings.Cut(kv, "=")
		if !slices.Contains(names, key) {
			names = append(names, key)
			args = append(args, "--env", key)
		}
	}
	for _, volume := range service.Volumes {
		args = append(args, "--volume", volume)
	}
	args = append(args, service.Image)
	return docker(ctx, args, env, io.Discard, io.Discard)
}

func (a *Agent) containerLogs(ctx context.Context, name string, follow bool, s *stream) {
	args := []string{"logs", "--tail", strconv.Itoa(logLines)}
	if follow {
		args = append(args, "--follow")
	}
	args = append(args, containerName(name))
	emit := func(stream string) *lineWriter {
		return &lineWriter{emit: func(line string) { s.send(logLine{Service: name, Stream: stream, Line: line}) }}
	}
	stdout, stderr := emit("stdout"), emit("stderr")
	err := docker(ctx, args, nil, stdout, stderr)
	stdout.flush()
	stderr.flush()
	if err != nil && ctx.Err() == nil {
		a.cfg.Log.Warn("Container logs ended with an error", "service", name, "error", err)
	}
	s.start()
}
