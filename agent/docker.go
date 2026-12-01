package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
)

// Docker runs one docker CLI command line, args[0] being the program, with env added to the agent's own.
type Docker func(ctx context.Context, args, env []string, stdout, stderr io.Writer) error

// DockerError is a docker CLI command that failed to start or exited non-zero, with its last stderr line.
type DockerError struct {
	Args     []string
	ExitCode int
	Stderr   string
	Err      error
}

func (e *DockerError) Error() string {
	message := fmt.Sprintf("%s: %v", strings.Join(e.Args, " "), e.Err)
	if e.Stderr != "" {
		message += ": " + e.Stderr
	}
	return message
}

func (e *DockerError) Unwrap() error { return e.Err }

// DockerExec is the Docker that runs the command on this machine.
func DockerExec(ctx context.Context, args, env []string, stdout, stderr io.Writer) error {
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Env = append(os.Environ(), env...)
	tail := &tailWriter{}
	cmd.Stdout = stdout
	cmd.Stderr = io.MultiWriter(stderr, tail)
	if err := cmd.Run(); err != nil {
		code := -1
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			code = exit.ExitCode()
		}
		return &DockerError{Args: args, ExitCode: code, Stderr: tail.lastLine(), Err: err}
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
