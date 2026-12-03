package build

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// CLI runs one vendor command line, args[0] being the program, and fails with a *CLIError.
type CLI func(ctx context.Context, args []string) error

// CLIError is a vendor CLI that failed to start, exited non-zero, or exited 0 without pushing the image it built.
type CLIError struct {
	Args []string
	Err  error
}

func (e *CLIError) Error() string { return fmt.Sprintf("%s: %v", strings.Join(e.Args, " "), e.Err) }

func (e *CLIError) Unwrap() error { return e.Err }

// Exec is the CLI that runs the command on this machine, streaming its output to stderr.
func Exec(ctx context.Context, args []string) error {
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Stdout = os.Stderr
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		return &CLIError{Args: args, Err: err}
	}
	return nil
}
