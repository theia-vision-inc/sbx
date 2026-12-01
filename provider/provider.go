// Package provider is the one interface every sandbox host implements, the capabilities each declares,
// and the host-neutral pieces built on it: public-name routing for the ingress and recreate-on-expiry.
package provider

import (
	"context"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/theia-vision-inc/sbx/build"
	"github.com/theia-vision-inc/sbx/ingress"
	"github.com/theia-vision-inc/sbx/spec"
)

// Sandbox states, an open vocabulary: a provider may report a state outside this set.
const (
	StatePending     = "pending"
	StateRunning     = "running"
	StateSuspending  = "suspending"
	StateSuspended   = "suspended"
	StateTerminating = "terminating"
	StateTerminated  = "terminated"
)

// Isolation and hosting values a provider declares.
const (
	IsolationVM    = "vm"
	IsolationOther = "other"
	HostingSelf    = "self-hosted"
	HostingHosted  = "hosted"
)

// Provider runs sandboxes on one host; Exec, Logs and Deploy reach the sandbox's guest agent.
type Provider interface {
	Capabilities() Capabilities
	Publish(ctx context.Context, key build.ImageKey, arch string) error
	Launch(ctx context.Context, opts LaunchOptions) (*Sandbox, error)
	Get(ctx context.Context, id string) (*Sandbox, error)
	List(ctx context.Context) ([]Sandbox, error)
	Suspend(ctx context.Context, id string) error
	Resume(ctx context.Context, id string) error
	Terminate(ctx context.Context, id string) error
	Exec(ctx context.Context, id string, command []string, env map[string]string, stdout, stderr io.Writer) (int, error)
	Logs(ctx context.Context, id, service string, follow bool, w io.Writer) error
	Deploy(ctx context.Context, id, revision string, tarGz io.Reader, progress io.Writer) error
	Route(ctx context.Context, id string, guestPort int) (Route, error)
}

// AgentCommand is the in-guest command that starts the guest agent, every image's ENTRYPOINT.
func AgentCommand() []string { return []string{"/usr/local/bin/sbx-agent", "/sbx/sbx.toml"} }

// Capabilities is what a provider can do, the only thing the CLI branches on.
type Capabilities struct {
	Isolation      string
	Hosting        string
	MemorySnapshot bool
	AutoResume     bool
	MaxLifetime    time.Duration
	RawTCP         bool
	Archs          []string
	MemoryQuota    string
}

// Sandbox is one sandbox as its provider reports it; Expires is zero where the provider doesn't know it.
type Sandbox struct {
	ID      string
	State   string
	Image   build.ImageKey
	Arch    string
	Expires time.Time
}

// LaunchOptions is what a launch needs: the image, the validated spec with its policy, and the values injected at launch.
type LaunchOptions struct {
	Image   build.ImageKey
	Arch    string
	Spec    *spec.Spec
	Secrets map[string]string
	Env     map[string]string
}

// LaunchConfig is the JSON a provider hands the guest agent at launch.
type LaunchConfig struct {
	ID         string            `json:"id"`
	Domain     string            `json:"domain"`
	AgentToken string            `json:"agent_token"`
	Secrets    map[string]string `json:"secrets"`
	Env        map[string]string `json:"env"`
}

// Route is how the ingress reaches one guest port, the ingress's own type so Resolver is its Resolve.
type Route = ingress.Route

// NotFoundError is a sandbox, or a public name, the provider has no sandbox for.
type NotFoundError struct {
	ID string
}

func (e *NotFoundError) Error() string { return "no sandbox " + e.ID }

// Error is a provider failure, with the host's own error code and message where it gave one.
type Error struct {
	Provider string
	Op       string
	ID       string
	Code     string
	Message  string
	Err      error
}

func (e *Error) Error() string {
	where := e.Provider + " " + e.Op
	if e.ID != "" {
		where += " " + e.ID
	}
	switch {
	case e.Code != "":
		return fmt.Sprintf("%s: %s: %s", where, e.Code, e.Message)
	case e.Message != "":
		return fmt.Sprintf("%s: %s", where, e.Message)
	default:
		return fmt.Sprintf("%s: %v", where, e.Err)
	}
}

func (e *Error) Unwrap() error { return e.Err }

// Config returns the launch config for sandbox id, refusing secrets that aren't exactly the spec's names.
func (o LaunchOptions) Config(id, domain, agentToken string) (LaunchConfig, error) {
	names := slices.Sorted(maps.Keys(o.Secrets))
	want := slices.Sorted(slices.Values(o.Spec.Secrets))
	if !slices.Equal(names, want) {
		return LaunchConfig{}, fmt.Errorf("launch secrets %v are not the spec's secrets %v", names, want)
	}
	return LaunchConfig{ID: id, Domain: domain, AgentToken: agentToken, Secrets: o.Secrets, Env: o.Env}, nil
}

// Resolver maps a public name <port>-<id>.<domain> on a listener port to the provider's route for that guest port.
func Resolver(p Provider, s *spec.Spec, domain string) func(ctx context.Context, host string, port int) (Route, error) {
	names := slices.Collect(maps.Keys(s.Ports))
	slices.SortFunc(names, func(a, b string) int { return len(b) - len(a) })
	return func(ctx context.Context, host string, port int) (Route, error) {
		label, ok := strings.CutSuffix(host, "."+domain)
		if !ok || strings.Contains(label, ".") {
			return Route{}, &NotFoundError{ID: host}
		}
		for _, name := range names {
			id, ok := strings.CutPrefix(label, name+"-")
			if !ok || id == "" {
				continue
			}
			published := s.Ports[name]
			public := 443
			if published.Protocol != spec.ProtocolHTTPS {
				public = published.Public
			}
			if port != public {
				return Route{}, &NotFoundError{ID: host}
			}
			return p.Route(ctx, id, published.Guest)
		}
		return Route{}, &NotFoundError{ID: host}
	}
}

// Recreate launches a sandbox on old's image and architecture, then terminates old, as when old nears its lifetime cap.
func Recreate(ctx context.Context, p Provider, old Sandbox, opts LaunchOptions) (*Sandbox, error) {
	opts.Image, opts.Arch = old.Image, old.Arch
	fresh, err := p.Launch(ctx, opts)
	if err != nil {
		return nil, err
	}
	return fresh, p.Terminate(ctx, old.ID)
}
