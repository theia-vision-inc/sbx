// Command sbx-agent is the guest agent: it loads the spec, reads the launch config, waits for a provider hook to
// deliver one or starts prepared without one, starts the services and serves the agent API until it is signalled to
// stop. As PID 1 it also reaps.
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
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/theia-vision-inc/sbx/agent"
	"github.com/theia-vision-inc/sbx/build"
	"github.com/theia-vision-inc/sbx/provider/lambdamicrovm/guest"
	"github.com/theia-vision-inc/sbx/spec"
)

// stopSignals stop the agent, and as PID 1 the binary forwards each of them to it.
var stopSignals = []os.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP}

func main() {
	if os.Getpid() == 1 {
		os.Exit(initProcess())
	}
	ctx, stop := signal.NotifyContext(context.Background(), stopSignals...)
	err := run(ctx, os.Args[1:], os.Stderr)
	stop()
	if err != nil {
		fmt.Fprintln(os.Stderr, "sbx-agent:", err)
		os.Exit(1)
	}
}

// tokenEnv holds the token a prepared agent checks; the agent unsets it so no service, seed or exec inherits it.
const tokenEnv = "SBX_AGENT_TOKEN"

// hooks are the provider guest hooks --hooks can mount, by provider name.
var hooks = map[string]func(*agent.Agent) http.Handler{
	"lambda-microvm": guest.Handler,
}

func run(ctx context.Context, args []string, stderr io.Writer) error {
	flags := flag.NewFlagSet("sbx-agent", flag.ContinueOnError)
	flags.SetOutput(stderr)
	launchFile := flags.String("launch", "/run/sbx/launch.json", "the launch config the provider wrote")
	listen := flags.String("listen", fmt.Sprintf(":%d", agent.Port), "the address the agent API listens on")
	state := flags.String("state", "/var/lib/sbx", "the directory where the agent records that the seed ran")
	images := flags.String("images", build.ImagesPath, "the directory of image archives loaded into Docker before the seed")
	hooksName := flags.String("hooks", "", "the provider whose guest hooks to serve (lambda-microvm); without --launch the agent then starts prepared")
	prepared := flags.Bool("prepared", false, "start prepared with no launch config, reading no launch file, guarded by the token in SBX_AGENT_TOKEN, so a provider can snapshot the seeded guest")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 1 {
		return errors.New("usage: sbx-agent [flags] <path to sbx.toml>")
	}
	var mount func(*agent.Agent) http.Handler
	if *hooksName != "" {
		var ok bool
		if mount, ok = hooks[*hooksName]; !ok {
			return fmt.Errorf("--hooks %q names no provider with guest hooks; lambda-microvm has them", *hooksName)
		}
	}
	launchGiven := false
	flags.Visit(func(f *flag.Flag) { launchGiven = launchGiven || f.Name == "launch" })
	specFile := flags.Arg(0)
	s, err := spec.Load(specFile)
	if err != nil {
		return err
	}
	token := os.Getenv(tokenEnv)
	if err := os.Unsetenv(tokenEnv); err != nil {
		return err
	}
	if *prepared && token == "" {
		return fmt.Errorf("--prepared needs the agent token in %s, since no launch config guards the API", tokenEnv)
	}
	var launch *agent.Launch
	if !*prepared && (mount == nil || launchGiven) {
		if launch, err = readLaunch(*launchFile); err != nil {
			return err
		}
	}
	dir, err := filepath.Abs(filepath.Dir(specFile))
	if err != nil {
		return err
	}
	l, err := net.Listen("tcp", *listen)
	if err != nil {
		return err
	}
	log := slog.New(slog.NewJSONHandler(stderr, nil))
	slog.SetDefault(log)
	return agent.Serve(ctx, l, agent.Config{
		Spec:   s,
		Launch: launch,
		Token:  token,
		Dir:    dir,
		State:  *state,
		Images: *images,
		Log:    log,
		Hooks:  mount,
	})
}

func readLaunch(file string) (*agent.Launch, error) {
	raw, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	var launch agent.Launch
	if err := json.Unmarshal(raw, &launch); err != nil {
		return nil, fmt.Errorf("%s: %v", file, err)
	}
	return &launch, nil
}
