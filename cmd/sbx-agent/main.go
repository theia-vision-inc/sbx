// Command sbx-agent is the guest agent: it loads the spec, reads the launch config, starts the services and serves the
// agent API until it is signalled to stop.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/theia-vision-inc/sbx/agent"
	"github.com/theia-vision-inc/sbx/spec"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:], os.Stderr)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "sbx-agent:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stderr io.Writer) error {
	flags := flag.NewFlagSet("sbx-agent", flag.ContinueOnError)
	flags.SetOutput(stderr)
	launchFile := flags.String("launch", "/run/sbx/launch.json", "the launch config the provider wrote")
	listen := flags.String("listen", fmt.Sprintf(":%d", agent.Port), "the address the agent API listens on")
	readyTimeout := flags.Duration("ready-timeout", 60*time.Second, "how long the ready check may take to pass")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 1 {
		return errors.New("usage: sbx-agent [flags] <path to sbx.toml>")
	}
	specFile := flags.Arg(0)
	s, err := spec.Load(specFile)
	if err != nil {
		return err
	}
	launch, err := readLaunch(*launchFile)
	if err != nil {
		return err
	}
	dir, err := filepath.Abs(filepath.Dir(specFile))
	if err != nil {
		return err
	}
	l, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	return agent.Serve(ctx, l, agent.Config{
		Spec:         s,
		Launch:       launch,
		Dir:          dir,
		ReadyTimeout: *readyTimeout,
		Docker:       agent.DockerExec,
		Log:          slog.New(slog.NewJSONHandler(stderr, nil)),
	})
}

func readLaunch(file string) (agent.Launch, error) {
	var launch agent.Launch
	raw, err := os.ReadFile(file)
	if err != nil {
		return launch, err
	}
	if err := json.Unmarshal(raw, &launch); err != nil {
		return launch, fmt.Errorf("%s: %v", file, err)
	}
	return launch, nil
}
