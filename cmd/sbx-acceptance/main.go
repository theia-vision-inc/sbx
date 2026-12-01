// Command sbx-acceptance runs the Acceptance cases against each named provider through the sbx CLI, with one spec and one config,
// and prints one line of JSON: each case's result and the build, cold start, resume and deploy times per provider.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/theia-vision-inc/sbx/spec"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr, driver{poll: 5 * time.Second, settle: 3 * time.Second, startTarget: 20 * time.Second, resumeTarget: 2 * time.Second})
	stop()
	os.Exit(code)
}

// run parses args into d, runs every case on every provider and prints the report; it exits 1 when a case fails and 2 on usage or config errors.
func run(ctx context.Context, args []string, stdout, stderr io.Writer, d driver) int {
	fs := flag.NewFlagSet("sbx-acceptance", flag.ContinueOnError)
	fs.SetOutput(stderr)
	sbx := fs.String("sbx", "sbx", "the sbx binary")
	project := fs.String("project", ".", "the project directory, holding sbx.toml")
	acceptFile := fs.String("acceptance", "", "the acceptance config: the deploy check, device credentials and the case timeout")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "usage: sbx-acceptance --acceptance <file> [--sbx <path>] [--project <dir>] <provider>...")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() == 0 {
		fs.Usage()
		return 2
	}
	if *acceptFile == "" {
		fmt.Fprintln(stderr, "sbx-acceptance: --acceptance must name the acceptance config")
		return 2
	}
	d.stderr = stderr
	d.log = slog.New(slog.NewTextHandler(stderr, nil))
	if err := d.load(*sbx, *project, *acceptFile); err != nil {
		fmt.Fprintln(stderr, "sbx-acceptance:", err)
		return 2
	}
	rep := d.run(ctx, fs.Args())
	if err := json.NewEncoder(stdout).Encode(rep); err != nil {
		fmt.Fprintln(stderr, "sbx-acceptance:", err)
		return 1
	}
	if !rep.Pass {
		return 1
	}
	return 0
}

// load resolves the sbx binary and the project, and reads the project's spec and the acceptance config.
func (d *driver) load(sbx, project, acceptFile string) error {
	path, err := exec.LookPath(sbx)
	if err != nil {
		return err
	}
	if d.sbx, err = filepath.Abs(path); err != nil {
		return err
	}
	if d.project, err = filepath.Abs(project); err != nil {
		return err
	}
	if d.spec, err = spec.Load(filepath.Join(d.project, "sbx.toml")); err != nil {
		return err
	}
	d.cfg, err = loadAcceptance(acceptFile, d.spec)
	return err
}
