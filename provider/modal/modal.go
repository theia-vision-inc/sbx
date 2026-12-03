// Package modal runs sandboxes as Modal Sandboxes on Modal's VM runtime: hosted, amd64 only, cold-booted from a
// named Modal image per image key, ended when idle or after at most 24 hours, with raw TCP on random public ports.
package modal

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	sdk "github.com/modal-labs/modal-client/go"
	"github.com/theia-vision-inc/sbx/agent"
	"github.com/theia-vision-inc/sbx/build"
	"github.com/theia-vision-inc/sbx/provider"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	name        = "modal"
	arch        = "amd64"
	agentPort   = 19080
	maxLifetime = 24 * time.Hour
	tagApp      = "sbx-app"
	tagImage    = "sbx-image"
	tagExpires  = "sbx-expires"
	tagToken    = "sbx-token"
)

// bootScript writes the launch config arriving on stdin to the agent's launch file, then runs the image's agent command.
const bootScript = `mkdir -p /run/sbx && (umask 077 && cat > /run/sbx/launch.json) && exec "$@"`

// Config is the CLI config's [providers.modal] table; Repo and RegistrySecret are needed only to publish, and Agent defaults to provider.AgentCommand.
type Config struct {
	App            string   `toml:"app"`
	Domain         string   `toml:"domain"`
	Agent          []string `toml:"agent"`
	Repo           string   `toml:"repo"`
	RegistrySecret string   `toml:"registry_secret"`
	Egress         []string `toml:"egress"`
	MemoryMiB      int      `toml:"memory_mib"`
}

type modalAPI interface {
	published(ctx context.Context, image string) (bool, error)
	publish(ctx context.Context, ref, secret string, ecr bool, image string) error
	create(ctx context.Context, image string, params *sdk.SandboxCreateParams) (string, error)
	stdin(ctx context.Context, id string, data []byte) error
	tags(ctx context.Context, id string) (map[string]string, error)
	poll(ctx context.Context, id string) (*int, error)
	list(ctx context.Context) ([]string, error)
	tunnels(ctx context.Context, id string, timeout time.Duration) (map[int]*sdk.Tunnel, error)
	terminate(ctx context.Context, id string) error
}

// Provider is the modal provider.
type Provider struct {
	cfg    Config
	api    modalAPI
	client *http.Client
	poll   time.Duration
	ready  time.Duration
}

var _ provider.Provider = (*Provider)(nil)

// New returns a provider for cfg, authenticated by Modal's token from MODAL_TOKEN_ID and MODAL_TOKEN_SECRET or ~/.modal.toml.
func New(cfg Config) (*Provider, error) {
	switch {
	case cfg.App == "":
		return nil, refuse("config", "", "needs the Modal App name sandboxes run under")
	case cfg.Domain == "":
		return nil, refuse("config", "", "needs the public domain sandboxes are named under")
	}
	if len(cfg.Agent) == 0 {
		cfg.Agent = provider.AgentCommand()
	}
	client, err := sdk.NewClient()
	if err != nil {
		return nil, fail("config", "", err)
	}
	return &Provider{
		cfg:    cfg,
		api:    &modalSDK{client: client, name: cfg.App},
		client: http.DefaultClient,
		poll:   500 * time.Millisecond,
		ready:  5 * time.Minute,
	}, nil
}

func fail(op, id string, err error) error {
	e := &provider.Error{Provider: name, Op: op, ID: id, Err: err}
	e.Code, e.Message = modalCode(err)
	return e
}

func modalCode(err error) (string, string) {
	var (
		missing  sdk.NotFoundError
		invalid  sdk.InvalidError
		exists   sdk.AlreadyExistsError
		remote   sdk.RemoteError
		internal sdk.InternalFailure
		failed   sdk.ExecutionError
		timeout  sdk.SandboxTimeoutError
	)
	switch {
	case errors.As(err, &missing):
		return "NotFoundError", missing.Exception
	case errors.As(err, &invalid):
		return "InvalidError", invalid.Exception
	case errors.As(err, &exists):
		return "AlreadyExistsError", exists.Exception
	case errors.As(err, &remote):
		return "RemoteError", remote.Exception
	case errors.As(err, &internal):
		return "InternalFailure", internal.Exception
	case errors.As(err, &failed):
		return "ExecutionError", failed.Exception
	case errors.As(err, &timeout):
		return "SandboxTimeoutError", timeout.Exception
	}
	if st, ok := status.FromError(err); ok && st.Code() != codes.Unknown {
		return st.Code().String(), st.Message()
	}
	return "", ""
}

func refuse(op, id, format string, args ...any) error {
	return &provider.Error{Provider: name, Op: op, ID: id, Message: fmt.Sprintf(format, args...)}
}

func missing(err error) bool {
	var notFound sdk.NotFoundError
	return errors.As(err, &notFound) || status.Code(err) == codes.NotFound
}

func token() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func (p *Provider) image(key build.ImageKey) string {
	return p.cfg.App + "-" + arch + ":" + string(key)
}

// Capabilities reports Modal's 24-hour lifetime cap, raw TCP on random ports and no memory snapshot.
func (p *Provider) Capabilities() provider.Capabilities {
	return provider.Capabilities{
		Isolation:      provider.IsolationVM,
		Hosting:        provider.HostingHosted,
		MemorySnapshot: false,
		AutoResume:     false,
		MaxLifetime:    maxLifetime,
		RawTCP:         true,
		Archs:          []string{arch},
		MemoryQuota:    "Modal workspace limits on concurrent Sandboxes and their CPU and memory, set by the workspace's plan",
	}
}

// Publish builds the builder's <Repo>:<key>-amd64 image in Modal and names it <App>-amd64:<key>, unless that name exists.
func (p *Provider) Publish(ctx context.Context, key build.ImageKey, imageArch string) error {
	if imageArch != arch {
		return refuse("publish", "", "runs %s only, not %s", arch, imageArch)
	}
	if p.cfg.Repo == "" {
		return refuse("publish", "", "needs the image repository the builder pushes to")
	}
	image := p.image(key)
	found, err := p.api.published(ctx, image)
	if err != nil {
		return fail("publish", "", err)
	}
	if found {
		return nil
	}
	ref := fmt.Sprintf("%s:%s-%s", p.cfg.Repo, key, arch)
	host, _, _ := strings.Cut(p.cfg.Repo, "/")
	if err := p.api.publish(ctx, ref, p.cfg.RegistrySecret, strings.Contains(host, ".dkr.ecr."), image); err != nil {
		return fail("publish", "", err)
	}
	return nil
}

// Launch creates a sandbox from the published image for opts.Image and returns once the guest agent reports ready.
func (p *Provider) Launch(ctx context.Context, opts provider.LaunchOptions) (*provider.Sandbox, error) {
	if opts.Arch != arch {
		return nil, refuse("launch", "", "runs %s only, not %s", arch, opts.Arch)
	}
	policy := opts.Spec.Policy
	if policy.MaxLifetime > maxLifetime {
		return nil, refuse("launch", "", "max_lifetime %s is past Modal's cap of %s", policy.MaxLifetime, maxLifetime)
	}
	lifetime := policy.MaxLifetime.Truncate(time.Second)
	if lifetime == 0 {
		lifetime = maxLifetime
	}
	agentToken := token()
	launch, err := opts.Config("", p.cfg.Domain, agentToken)
	if err != nil {
		return nil, refuse("launch", "", "%v", err)
	}
	expires := time.Now().Add(lifetime).UTC().Truncate(time.Second)
	guestPorts := []int{}
	for _, port := range opts.Spec.Ports {
		guestPorts = append(guestPorts, port.Guest)
	}
	slices.Sort(guestPorts)
	guestPorts = slices.Compact(guestPorts)
	params := &sdk.SandboxCreateParams{
		Runtime:          sdk.SandboxRuntimeVM,
		Command:          append([]string{"/bin/sh", "-c", bootScript, "sbx-boot"}, p.cfg.Agent...),
		Timeout:          lifetime,
		IdleTimeout:      policy.Idle.Truncate(time.Second),
		MemoryMiB:        p.cfg.MemoryMiB,
		EncryptedPorts:   []int{agentPort},
		UnencryptedPorts: guestPorts,
		Tags: map[string]string{
			tagApp:     p.cfg.App,
			tagImage:   string(opts.Image),
			tagExpires: expires.Format(time.RFC3339),
			tagToken:   agentToken,
		},
	}
	if len(p.cfg.Egress) > 0 {
		params.OutboundPolicy = &sdk.OutboundPolicy{Routes: []sdk.OutboundRoute{sdk.OutboundRouteTLS{Domains: p.cfg.Egress}, sdk.OutboundRouteAny{Redirect: sdk.OutboundBlock{}}}}
	}
	image := p.image(opts.Image)
	id, err := p.api.create(ctx, image, params)
	if missing(err) {
		return nil, refuse("launch", "", "image %s is not published as Modal image %s; publish it first", opts.Image, image)
	}
	if err != nil {
		return nil, fail("launch", "", err)
	}
	launch.ID = id
	payload, err := json.Marshal(launch)
	if err != nil {
		return nil, p.abandon(ctx, id, fail("launch", id, err))
	}
	if err := p.api.stdin(ctx, id, append(payload, '\n')); err != nil {
		return nil, p.abandon(ctx, id, fail("launch", id, err))
	}
	if err := p.awaitReady(ctx, id, agentToken); err != nil {
		return nil, p.abandon(ctx, id, err)
	}
	return &provider.Sandbox{ID: id, State: provider.StateRunning, Image: opts.Image, Arch: arch, Expires: expires}, nil
}

func (p *Provider) awaitReady(ctx context.Context, id, agentToken string) error {
	waiting, cancel := context.WithTimeout(ctx, p.ready)
	defer cancel()
	tunnels, err := p.api.tunnels(waiting, id, p.ready)
	if err != nil {
		return fail("launch", id, err)
	}
	guest, err := p.agent("launch", id, tunnels[agentPort], agentToken)
	if err != nil {
		return err
	}
	var last error
	for {
		code, err := p.api.poll(waiting, id)
		if err != nil {
			return fail("launch", id, err)
		}
		if code != nil {
			return refuse("launch", id, "sandbox exited with code %d before ready", *code)
		}
		ready, err := guest.Ready(waiting)
		if ready {
			return nil
		}
		if err != nil {
			last = err
		}
		if err := sleep(waiting, p.poll); err != nil {
			return &provider.Error{Provider: name, Op: "launch", ID: id, Message: fmt.Sprintf("not ready within %s (last agent error: %v)", p.ready, last), Err: err}
		}
	}
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

func (p *Provider) abandon(ctx context.Context, id string, err error) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if terr := p.Terminate(cleanup, id); terr != nil {
		return errors.Join(err, terr)
	}
	return err
}

// owned returns the tags of one of this App's sbx sandboxes, or a NotFoundError for any other id.
func (p *Provider) owned(ctx context.Context, op, id string) (map[string]string, error) {
	tags, err := p.api.tags(ctx, id)
	if missing(err) {
		return nil, &provider.NotFoundError{ID: id}
	}
	if err != nil {
		return nil, fail(op, id, err)
	}
	if tags[tagApp] != p.cfg.App {
		return nil, &provider.NotFoundError{ID: id}
	}
	return tags, nil
}

func sandbox(id, state string, tags map[string]string) provider.Sandbox {
	expires, _ := time.Parse(time.RFC3339, tags[tagExpires])
	return provider.Sandbox{ID: id, State: state, Image: build.ImageKey(tags[tagImage]), Arch: arch, Expires: expires}
}

// Get returns the sandbox, an exited one included as terminated.
func (p *Provider) Get(ctx context.Context, id string) (*provider.Sandbox, error) {
	tags, err := p.owned(ctx, "get", id)
	if err != nil {
		return nil, err
	}
	code, err := p.api.poll(ctx, id)
	if err != nil {
		return nil, fail("get", id, err)
	}
	state := provider.StateRunning
	if code != nil {
		state = provider.StateTerminated
	}
	found := sandbox(id, state, tags)
	return &found, nil
}

// List returns the App's running sbx sandboxes.
func (p *Provider) List(ctx context.Context) ([]provider.Sandbox, error) {
	ids, err := p.api.list(ctx)
	if err != nil {
		return nil, fail("list", "", err)
	}
	sandboxes := []provider.Sandbox{}
	for _, id := range ids {
		tags, err := p.owned(ctx, "list", id)
		var gone *provider.NotFoundError
		if errors.As(err, &gone) {
			continue
		}
		if err != nil {
			return nil, err
		}
		sandboxes = append(sandboxes, sandbox(id, provider.StateRunning, tags))
	}
	return sandboxes, nil
}

// Suspend refuses: without a memory snapshot a Modal sandbox can only run or end.
func (p *Provider) Suspend(_ context.Context, id string) error {
	return refuse("suspend", id, "Modal sandboxes cannot be suspended: this provider declares no memory snapshot")
}

// Resume refuses: without a memory snapshot no Modal sandbox is ever suspended.
func (p *Provider) Resume(_ context.Context, id string) error {
	return refuse("resume", id, "Modal sandboxes cannot be resumed: this provider declares no memory snapshot")
}

// Terminate ends the sandbox; a sandbox that is gone, or not this App's, is left as it is.
func (p *Provider) Terminate(ctx context.Context, id string) error {
	_, err := p.owned(ctx, "terminate", id)
	var gone *provider.NotFoundError
	if errors.As(err, &gone) {
		return nil
	}
	if err != nil {
		return err
	}
	code, err := p.api.poll(ctx, id)
	if err != nil && !missing(err) {
		return fail("terminate", id, err)
	}
	if err != nil || code != nil {
		return nil
	}
	if err := p.api.terminate(ctx, id); err != nil && !missing(err) {
		return fail("terminate", id, err)
	}
	return nil
}

// live returns the tunnels and agent token of a running sandbox of this App's.
func (p *Provider) live(ctx context.Context, op, id string) (map[int]*sdk.Tunnel, string, error) {
	tags, err := p.owned(ctx, op, id)
	if err != nil {
		return nil, "", err
	}
	code, err := p.api.poll(ctx, id)
	if err != nil {
		return nil, "", fail(op, id, err)
	}
	if code != nil {
		return nil, "", &provider.NotFoundError{ID: id}
	}
	tunnels, err := p.api.tunnels(ctx, id, time.Minute)
	if err != nil {
		return nil, "", fail(op, id, err)
	}
	return tunnels, tags[tagToken], nil
}

func (p *Provider) agent(op, id string, tunnel *sdk.Tunnel, agentToken string) (*agent.Client, error) {
	if tunnel == nil {
		return nil, refuse(op, id, "has no tunnel to the guest agent's port %d", agentPort)
	}
	return agent.NewClientWith(tunnel.URL(), http.Header{agent.TokenHeader: {agentToken}}, p.client), nil
}

func (p *Provider) liveAgent(ctx context.Context, op, id string) (*agent.Client, error) {
	tunnels, agentToken, err := p.live(ctx, op, id)
	if err != nil {
		return nil, err
	}
	return p.agent(op, id, tunnels[agentPort], agentToken)
}

// Exec runs command in the sandbox through its guest agent and returns the exit code.
func (p *Provider) Exec(ctx context.Context, id string, command []string, env map[string]string, stdout, stderr io.Writer) (int, error) {
	guest, err := p.liveAgent(ctx, "exec", id)
	if err != nil {
		return 0, err
	}
	code, err := guest.Exec(ctx, command, env, stdout, stderr)
	if err != nil {
		return 0, fail("exec", id, err)
	}
	return code, nil
}

// Logs writes a service's log lines through the guest agent, following them while follow is set.
func (p *Provider) Logs(ctx context.Context, id, service string, follow bool, w io.Writer) error {
	guest, err := p.liveAgent(ctx, "logs", id)
	if err != nil {
		return err
	}
	if err := guest.Logs(ctx, service, follow, w); err != nil {
		return fail("logs", id, err)
	}
	return nil
}

// Deploy sends a gzip tar of project files to the guest agent through its encrypted tunnel, writing its progress lines to progress.
func (p *Provider) Deploy(ctx context.Context, id, revision string, tarGz io.Reader, progress io.Writer) error {
	guest, err := p.liveAgent(ctx, "deploy", id)
	if err != nil {
		return err
	}
	if err := guest.Deploy(ctx, revision, tarGz, progress); err != nil {
		return fail("deploy", id, err)
	}
	return nil
}

// Route reaches a guest port through Modal's raw TCP tunnel to it, on the random public port Modal assigned.
func (p *Provider) Route(ctx context.Context, id string, guestPort int) (provider.Route, error) {
	tunnels, _, err := p.live(ctx, "route", id)
	if err != nil {
		return provider.Route{}, err
	}
	tunnel, ok := tunnels[guestPort]
	if !ok {
		return provider.Route{}, refuse("route", id, "has no tunnel to guest port %d; only the spec's ports are tunnelled", guestPort)
	}
	host, port, err := tunnel.TCPSocket()
	if err != nil {
		return provider.Route{}, fail("route", id, err)
	}
	return provider.Route{Endpoint: fmt.Sprintf("tcp://%s:%d", host, port)}, nil
}
