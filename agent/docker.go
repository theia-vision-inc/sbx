package agent

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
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

func (t *tailWriter) lastLine() string {
	trimmed := bytes.TrimRight(t.buf, "\r\n")
	if i := bytes.LastIndexByte(trimmed, '\n'); i >= 0 {
		trimmed = trimmed[i+1:]
	}
	return string(trimmed)
}
