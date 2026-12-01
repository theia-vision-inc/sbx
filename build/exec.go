package build

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
)

const stderrTail = 4096

// CLI runs one vendor command line, args[0] being the program, and fails with a *CLIError.
type CLI func(ctx context.Context, args []string) error

// CLIError is a vendor CLI that failed to start or exited non-zero; ExitCode is -1 when it never exited.
type CLIError struct {
	Args     []string
	ExitCode int
	Stderr   string
	Err      error
}

func (e *CLIError) Error() string {
	message := fmt.Sprintf("%s: %v", strings.Join(e.Args, " "), e.Err)
	if stderr := strings.TrimSpace(e.Stderr); stderr != "" {
		message += ": " + stderr[strings.LastIndex(stderr, "\n")+1:]
	}
	return message
}

func (e *CLIError) Unwrap() error { return e.Err }

// Exec is the CLI that runs the command on this machine, streaming its output to stderr.
func Exec(ctx context.Context, args []string) error {
	tail := &tailWriter{}
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Stdout = os.Stderr
	cmd.Stderr = io.MultiWriter(os.Stderr, tail)
	err := cmd.Run()
	if err == nil {
		return nil
	}
	code := -1
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		code = exitErr.ExitCode()
	}
	return &CLIError{Args: args, ExitCode: code, Stderr: string(tail.buf), Err: err}
}

type tailWriter struct {
	buf []byte
}

func (t *tailWriter) Write(p []byte) (int, error) {
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - stderrTail; over > 0 {
		t.buf = t.buf[over:]
	}
	return len(p), nil
}
