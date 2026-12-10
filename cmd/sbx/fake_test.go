package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/theia-vision-inc/sbx/agent"
	"github.com/theia-vision-inc/sbx/build"
	"github.com/theia-vision-inc/sbx/provider"
)

func init() {
	providers["fake"] = entry(newFake)
	providers["fake-other"] = entry(newFake)
}

// fakeConfig is the [providers.fake] table: capabilities, where its state lives, the route every guest port gets (or its own in routes, keyed by guest port, or read from route_file on each call, each call logged as a line in route_log, refreshed every route_refresh), carrying the agent token when set, and the guest agent every sandbox shares.
type fakeConfig struct {
	State          string            `toml:"state"`
	Archs          []string          `toml:"archs"`
	MaxLifetime    string            `toml:"max_lifetime"`
	RawTCP         bool              `toml:"raw_tcp"`
	Route          string            `toml:"route"`
	Routes         map[string]string `toml:"routes"`
	RouteFile      string            `toml:"route_file"`
	RouteLog       string            `toml:"route_log"`
	RouteRefresh   string            `toml:"route_refresh"`
	Agent          string            `toml:"agent"`
	AgentToken     string            `toml:"agent_token"`
	TerminateError string            `toml:"terminate_error"`
	ResumeError    string            `toml:"resume_error"`
	Domain         string            `toml:"domain"`
	Repo           string            `toml:"repo"`
}

// fake keeps its sandboxes in a JSON file, so state survives from one run of the CLI to the next, runs exec on the host and deploys to a real agent.
type fake struct {
	cfg  fakeConfig
	caps provider.Capabilities
}

type fakeState struct {
	Published []string           `json:"published"`
	Sandboxes []provider.Sandbox `json:"sandboxes"`
	Launched  []map[string]string
	LaunchEnv []map[string]string
}

func newFake(_ context.Context, cfg fakeConfig) (*fake, error) {
	if cfg.State == "" || cfg.Domain == "" {
		return nil, errors.New("fake needs state and domain")
	}
	var lifetime time.Duration
	if cfg.MaxLifetime != "" {
		var err error
		if lifetime, err = time.ParseDuration(cfg.MaxLifetime); err != nil {
			return nil, err
		}
	}
	return &fake{cfg: cfg, caps: provider.Capabilities{
		Isolation:   provider.IsolationOther,
		Hosting:     provider.HostingSelf,
		MaxLifetime: lifetime,
		RawTCP:      cfg.RawTCP,
		Archs:       cfg.Archs,
	}}, nil
}

func (f *fake) load() fakeState {
	var s fakeState
	raw, err := os.ReadFile(f.cfg.State)
	if errors.Is(err, fs.ErrNotExist) {
		return s
	}
	if err != nil {
		panic(err)
	}
	if err := json.Unmarshal(raw, &s); err != nil {
		panic(err)
	}
	return s
}

func (f *fake) save(s fakeState) {
	raw, err := json.Marshal(s)
	if err != nil {
		panic(err)
	}
	if err := os.WriteFile(f.cfg.State, raw, 0o600); err != nil {
		panic(err)
	}
}

func (f *fake) Capabilities() provider.Capabilities { return f.caps }

func (f *fake) Publish(ctx context.Context, key build.ImageKey, arch string) error {
	if !slices.Contains(f.caps.Archs, arch) {
		return &provider.Error{Provider: "fake", Op: "publish", Message: "does not run " + arch}
	}
	ref, err := name.NewTag(fmt.Sprintf("%s:%s-%s", f.cfg.Repo, key, arch))
	if err != nil {
		return err
	}
	if _, err := remote.Head(ref, remote.WithContext(ctx)); err != nil {
		return &provider.Error{Provider: "fake", Op: "publish", Message: "no built image " + ref.String(), Err: err}
	}
	s := f.load()
	s.Published = append(s.Published, string(key)+"-"+arch)
	f.save(s)
	return nil
}

func (f *fake) Launch(_ context.Context, opts provider.LaunchOptions) (*provider.Sandbox, error) {
	s := f.load()
	if !slices.Contains(s.Published, string(opts.Image)+"-"+opts.Arch) {
		return nil, &provider.Error{Provider: "fake", Op: "launch", Message: "image not published"}
	}
	id := make([]byte, 6)
	_, _ = rand.Read(id)
	sandbox := provider.Sandbox{ID: hex.EncodeToString(id), State: provider.StateRunning, Image: opts.Image, Arch: opts.Arch}
	if f.caps.MaxLifetime > 0 {
		sandbox.Expires = time.Now().Add(f.caps.MaxLifetime).UTC().Truncate(time.Second)
	}
	if _, err := opts.Config(sandbox.ID, f.cfg.Domain, ""); err != nil {
		return nil, err
	}
	s.Sandboxes = append(s.Sandboxes, sandbox)
	s.Launched = append(s.Launched, maps.Clone(opts.Secrets))
	s.LaunchEnv = append(s.LaunchEnv, maps.Clone(opts.Env))
	f.save(s)
	return &sandbox, nil
}

func (f *fake) find(id string) (fakeState, int, error) {
	s := f.load()
	i := slices.IndexFunc(s.Sandboxes, func(b provider.Sandbox) bool { return b.ID == id })
	if i < 0 {
		return s, i, &provider.NotFoundError{ID: id}
	}
	return s, i, nil
}

func (f *fake) Get(_ context.Context, id string) (*provider.Sandbox, error) {
	s, i, err := f.find(id)
	if err != nil {
		return nil, err
	}
	return &s.Sandboxes[i], nil
}

// List leaves out terminated sandboxes, which Get still reports, as a provider does for an expired one.
func (f *fake) List(context.Context) ([]provider.Sandbox, error) {
	return slices.DeleteFunc(f.load().Sandboxes, func(b provider.Sandbox) bool { return b.State == provider.StateTerminated }), nil
}

func (f *fake) Suspend(_ context.Context, id string) error {
	s, i, err := f.find(id)
	if err == nil {
		s.Sandboxes[i].State = provider.StateSuspended
		f.save(s)
	}
	return err
}

func (f *fake) Resume(_ context.Context, id string) error {
	if f.cfg.ResumeError != "" {
		return &provider.Error{Provider: "fake", Op: "resume", ID: id, Message: f.cfg.ResumeError}
	}
	s, i, err := f.find(id)
	if err == nil {
		s.Sandboxes[i].State = provider.StateRunning
		f.save(s)
	}
	return err
}

func (f *fake) Terminate(_ context.Context, id string) error {
	if f.cfg.TerminateError != "" {
		return &provider.Error{Provider: "fake", Op: "terminate", ID: id, Message: f.cfg.TerminateError}
	}
	s, i, err := f.find(id)
	if err != nil {
		return nil
	}
	s.Sandboxes = slices.Delete(s.Sandboxes, i, i+1)
	f.save(s)
	return nil
}

func (f *fake) Exec(ctx context.Context, id string, command []string, env map[string]string, stdout, stderr io.Writer) (int, error) {
	if _, _, err := f.find(id); err != nil {
		return 0, err
	}
	cmd := exec.CommandContext(ctx, command[0], command[1:]...)
	cmd.Stdout, cmd.Stderr = stdout, stderr
	for k, v := range env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	var exit *exec.ExitError
	if err := cmd.Run(); errors.As(err, &exit) {
		return exit.ExitCode(), nil
	} else if err != nil {
		return 0, err
	}
	return 0, nil
}

func (f *fake) Logs(_ context.Context, id, _ string, _ bool, _ io.Writer) error {
	_, _, err := f.find(id)
	return err
}

func (f *fake) Deploy(ctx context.Context, id, revision string, tarGz io.Reader, progress io.Writer) error {
	if _, _, err := f.find(id); err != nil {
		return err
	}
	return agent.NewClient(f.cfg.Agent, http.Header{agent.TokenHeader: {f.cfg.AgentToken}}).Deploy(ctx, revision, tarGz, progress)
}

func (f *fake) Route(_ context.Context, id string, guest int) (provider.Route, error) {
	if _, _, err := f.find(id); err != nil {
		return provider.Route{}, err
	}
	route := provider.Route{Endpoint: f.cfg.Route}
	if endpoint, ok := f.cfg.Routes[strconv.Itoa(guest)]; ok {
		route.Endpoint = endpoint
	}
	if f.cfg.RouteLog != "" {
		log, err := os.OpenFile(f.cfg.RouteLog, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			return provider.Route{}, err
		}
		defer log.Close()
		if _, err := fmt.Fprintln(log, id, guest); err != nil {
			return provider.Route{}, err
		}
	}
	if f.cfg.RouteFile != "" {
		endpoint, err := os.ReadFile(f.cfg.RouteFile)
		if err != nil {
			return provider.Route{}, err
		}
		route.Endpoint = string(endpoint)
	}
	if f.cfg.RouteRefresh != "" {
		refresh, err := time.ParseDuration(f.cfg.RouteRefresh)
		if err != nil {
			return provider.Route{}, err
		}
		route.Refresh = refresh
	}
	if f.cfg.AgentToken != "" {
		route.Header = http.Header{agent.TokenHeader: {f.cfg.AgentToken}}
	}
	return route, nil
}
