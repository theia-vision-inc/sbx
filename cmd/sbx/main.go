// Command sbx builds a project's sandbox image, publishes it, and launches and drives sandboxes on any provider.
// Each command prints its result as one line of JSON on stdout and logs to stderr.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"unicode"
	"unicode/utf8"

	"github.com/theia-vision-inc/sbx/build"
	"github.com/theia-vision-inc/sbx/provider"
	"github.com/theia-vision-inc/sbx/spec"
)

func main() {
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, nil)))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	sys := system{stdout: os.Stdout, stderr: os.Stderr, lookupEnv: os.LookupEnv, build: build.Exec}
	if info, ok := debug.ReadBuildInfo(); ok {
		sys.version = info.Main.Version
	}
	code := run(ctx, os.Args[1:], sys)
	stop()
	os.Exit(code)
}

// system is what the CLI takes from the machine it runs on.
type system struct {
	stdout, stderr io.Writer
	lookupEnv      func(string) (string, bool)
	build          build.CLI
	version        string
}

type command struct {
	usage string
	run   func(ctx context.Context, s *session, args []string) error
}

var commands = map[string]command{
	"build":        {"build", buildCommand},
	"capabilities": {"capabilities", capabilitiesCommand},
	"publish":      {"publish [--pin <name>]", publishCommand},
	"new":          {"new [--pin <name>]", newCommand},
	"ls":           {"ls", lsCommand},
	"url":          {"url <id>", urlCommand},
	"version":      {"version", versionCommand},
	"exec":         {"exec <id> -- <command>...", execCommand},
	"forward":      {"forward [--listen 127.0.0.1:0] <id> <guest-port>", forwardCommand},
	"deploy":       {"deploy <id>", deployCommand},
	"recreate":     {"recreate <id>", recreateCommand},
	"resume":       {"resume <id>", resumeCommand},
	"rm":           {"rm <id>", rmCommand},
	"ingress":      {"ingress", ingressCommand},
}

// usageError is a command line the command cannot run; its message is already on stderr.
type usageError struct{}

func (usageError) Error() string { return "usage" }

// exitCode is a command's own non-zero exit, which sbx exits with.
type exitCode int

func (e exitCode) Error() string { return fmt.Sprintf("exit %d", int(e)) }

func run(ctx context.Context, args []string, sys system) int {
	if len(args) == 0 || commands[args[0]].run == nil {
		usage(sys.stderr)
		return 2
	}
	cmd := commands[args[0]]
	s := &session{sys: sys, log: slog.New(slog.NewTextHandler(sys.stderr, nil)), usage: cmd.usage}
	err := cmd.run(ctx, s, args[1:])
	var code exitCode
	switch {
	case err == nil, errors.Is(err, flag.ErrHelp):
		return 0
	case errors.As(err, new(usageError)):
		return 2
	case errors.As(err, &code):
		return int(code)
	}
	fmt.Fprintln(sys.stderr, "sbx:", escapeControls(err.Error()))
	return 1
}

func escapeControls(text string) string {
	var b strings.Builder
	start := 0
	for i, r := range text {
		if unicode.IsControl(r) {
			b.WriteString(text[start:i])
			quoted := strconv.QuoteRune(r)
			b.WriteString(quoted[1 : len(quoted)-1])
			start = i + utf8.RuneLen(r)
		}
	}
	b.WriteString(text[start:])
	return b.String()
}

func usage(w io.Writer) {
	fmt.Fprintln(w, "usage: sbx <command> [--config <file>] [--spec <sbx.toml>] [--provider <name>] [flags] [args]")
	fmt.Fprintln(w, "commands:")
	for _, name := range slices.Sorted(maps.Keys(commands)) {
		fmt.Fprintln(w, "  sbx", commands[name].usage)
	}
}

// session is one command's run: its common flags and the config, spec and provider it loads from them.
type session struct {
	sys          system
	log          *slog.Logger
	usage        string
	flags        *flag.FlagSet
	configFile   string
	specFile     string
	providerName string
}

func (s *session) flagSet() *flag.FlagSet {
	s.flags = flag.NewFlagSet("sbx", flag.ContinueOnError)
	s.flags.SetOutput(s.sys.stderr)
	s.flags.Usage = func() {
		fmt.Fprintln(s.sys.stderr, "usage: sbx", s.usage)
		s.flags.PrintDefaults()
	}
	s.flags.StringVar(&s.configFile, "config", "", "the config file (default $SBX_CONFIG, else $XDG_CONFIG_HOME/sbx/config.toml, else ~/.config/sbx/config.toml)")
	s.flags.StringVar(&s.specFile, "spec", "sbx.toml", "the project spec; its directory is the project")
	s.flags.StringVar(&s.providerName, "provider", "", "the provider (default the config's provider)")
	return s.flags
}

// parse parses args and returns the positional ones, refusing fewer than min or more than max (max < 0: no limit).
func (s *session) parse(args []string, min, max int) ([]string, error) {
	if err := s.flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil, err
		}
		return nil, usageError{}
	}
	rest := s.flags.Args()
	if len(rest) < min || (max >= 0 && len(rest) > max) {
		s.flags.Usage()
		return nil, usageError{}
	}
	for _, arg := range rest[:min] {
		if arg == "" {
			s.flags.Usage()
			return nil, usageError{}
		}
	}
	return rest, nil
}

func (s *session) config() (*config, error) {
	file := s.configFile
	env := func(key string) string {
		v, _ := s.sys.lookupEnv(key)
		return v
	}
	switch {
	case file != "":
	case env("SBX_CONFIG") != "":
		file = env("SBX_CONFIG")
	case env("XDG_CONFIG_HOME") != "":
		file = filepath.Join(env("XDG_CONFIG_HOME"), "sbx", "config.toml")
	case env("HOME") != "":
		file = filepath.Join(env("HOME"), ".config", "sbx", "config.toml")
	default:
		return nil, errors.New("no config file: pass --config or set SBX_CONFIG, XDG_CONFIG_HOME or HOME")
	}
	return loadConfig(file)
}

func (s *session) spec() (*spec.Spec, string, error) {
	sp, err := spec.Load(s.specFile)
	if err != nil {
		return nil, "", err
	}
	dir, err := filepath.Abs(filepath.Dir(s.specFile))
	return sp, dir, err
}

func (s *session) provider(ctx context.Context, c *config) (string, provider.Provider, error) {
	name := s.providerName
	if name == "" {
		name = c.Provider
	}
	if name == "" {
		return "", nil, fmt.Errorf("no provider: pass --provider or set provider in %s", c.file)
	}
	factory, ok := providers[name]
	if !ok {
		return "", nil, fmt.Errorf("provider %q is not one sbx knows; it knows %s", name, known())
	}
	p, err := factory(ctx, c, name)
	return name, p, err
}

func known() string {
	return strings.Join(slices.Sorted(maps.Keys(providers)), ", ")
}

// load is the config and the provider every provider command starts from.
func (s *session) load(ctx context.Context) (*config, string, provider.Provider, error) {
	c, err := s.config()
	if err != nil {
		return nil, "", nil, err
	}
	name, p, err := s.provider(ctx, c)
	return c, name, p, err
}
