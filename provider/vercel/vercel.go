// Package vercel runs sandboxes on Vercel Sandbox: hosted Firecracker microVMs, amd64 or arm64, booted cold from a
// filesystem snapshot of the image in Vercel Container Registry taken once it had seeded, reached through each
// sandbox's public HTTPS route to the guest agent, and kept as a filesystem snapshot while stopped.
package vercel

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/crane"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/theia-vision-inc/sbx/agent"
	"github.com/theia-vision-inc/sbx/build"
	"github.com/theia-vision-inc/sbx/ingress"
	"github.com/theia-vision-inc/sbx/provider"
)

const (
	providerName   = "vercel"
	agentPort      = 19080
	maxSession     = 24 * time.Hour
	minSnapshot    = 24 * time.Hour
	keptPrepared   = 30 * 24 * time.Hour
	prepareWait    = 40 * time.Minute
	uploadChunk    = 16 << 20
	chunkAttempts  = 3
	launchEnv      = "SBX_LAUNCH"
	tokenEnv       = "SBX_AGENT_TOKEN"
	tagRepository  = "sbx-repository"
	tagKey         = "sbx-key"
	tagToken       = "sbx-agent-token"
	tagIdle        = "sbx-idle"
	tagLifetime    = "sbx-lifetime"
	preparedPrefix = "sbx-prepared-"
	startScript    = `mkdir -p /run/sbx && (umask 077 && printf '%s' "$SBX_LAUNCH" > /run/sbx/launch.json) && unset SBX_LAUNCH && exec "$@"`
)

// Config is the CLI config's [providers.vercel] table; Repo is needed only to publish, Arch is amd64, the default, or arm64, Agent defaults to
// provider.AgentCommand, and PrepareTimeout bounds the seed and first ready check of a prepare, 40m by default, so with the agent start it fits Hobby's 45-minute session.
type Config struct {
	Domain         string   `toml:"domain"`
	Repo           string   `toml:"repo"`
	VCR            string   `toml:"vcr"`
	Arch           string   `toml:"arch"`
	Agent          []string `toml:"agent"`
	VCPUs          int      `toml:"vcpus"`
	PrepareTimeout string   `toml:"prepare_timeout"`
}

// Provider is the vercel provider.
type Provider struct {
	cfg            Config
	token          string
	team           string
	project        string
	api            string
	poll           time.Duration
	ready          time.Duration
	prepareTimeout time.Duration
	now            func() time.Time
	chunk          int
	chunkRetry     time.Duration
	mu             sync.Mutex
	extensions     map[string]*extension
}

type extension struct {
	lock chan struct{}
	end  time.Time
}

var _ provider.Provider = (*Provider)(nil)

// New returns a provider for cfg, with the token, team id and project id read from VERCEL_TOKEN, VERCEL_TEAM_ID and VERCEL_PROJECT_ID.
func New(cfg Config) (*Provider, error) {
	if cfg.Domain == "" {
		return nil, refuse("config", "", "needs the public domain sandboxes are named under")
	}
	cfg.Arch = cmp.Or(cfg.Arch, "amd64")
	if cfg.Arch != "amd64" && cfg.Arch != "arm64" {
		return nil, refuse("config", "", "arch %q must be amd64 or arm64", cfg.Arch)
	}
	if len(cfg.Agent) == 0 {
		cfg.Agent = provider.AgentCommand()
	}
	if _, err := name.NewRepository(cfg.VCR, name.StrictValidation); err != nil {
		return nil, refuse("config", "", "VCR %q must be a Vercel Container Registry repository such as vcr.vercel.com/<team>/<project>/<repository>: %v", cfg.VCR, err)
	}
	p := &Provider{cfg: cfg, api: "https://api.vercel.com", poll: time.Second, ready: 5 * time.Minute, prepareTimeout: prepareWait, now: time.Now, chunk: uploadChunk, chunkRetry: time.Second, extensions: map[string]*extension{}}
	if cfg.PrepareTimeout != "" {
		d, err := time.ParseDuration(cfg.PrepareTimeout)
		if err != nil || d <= 0 {
			return nil, refuse("config", "", "prepare_timeout %q must be a positive duration such as 40m", cfg.PrepareTimeout)
		}
		p.prepareTimeout = d
	}
	for variable, field := range map[string]*string{"VERCEL_TOKEN": &p.token, "VERCEL_TEAM_ID": &p.team, "VERCEL_PROJECT_ID": &p.project} {
		if *field = os.Getenv(variable); *field == "" {
			return nil, refuse("config", "", "needs %s in the environment", variable)
		}
	}
	return p, nil
}

// apiError is a non-2xx answer from Vercel's REST API, with its status and its error code and message.
type apiError struct {
	Status  int
	Code    string
	Message string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("Vercel answered %d %s: %s", e.Status, e.Code, e.Message)
}

func fail(op, id string, err error) *provider.Error {
	e := &provider.Error{Provider: providerName, Op: op, ID: id, Err: err}
	var api *apiError
	var registry *transport.Error
	switch {
	case errors.As(err, &api):
		e.Code, e.Message = api.Code, api.Message
	case errors.As(err, &registry) && len(registry.Errors) > 0:
		e.Code, e.Message = string(registry.Errors[0].Code), registry.Errors[0].Message
	case errors.As(err, &registry):
		e.Code, e.Message = strconv.Itoa(registry.StatusCode), http.StatusText(registry.StatusCode)
	}
	return e
}

func refuse(op, id, format string, args ...any) error {
	return &provider.Error{Provider: providerName, Op: op, ID: id, Message: fmt.Sprintf(format, args...)}
}

func status(err error, want int) bool {
	var api *apiError
	return errors.As(err, &api) && api.Status == want
}

func preparing(err error) bool {
	var api *apiError
	return errors.As(err, &api) && api.Code == "image_not_ready"
}

func token() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

func (p *Provider) call(ctx context.Context, method, route string, query url.Values, body, out any) error {
	q := url.Values{"teamId": {p.team}}
	for k, v := range query {
		q[k] = v
	}
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, p.api+route+"?"+q.Encode(), reader)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+p.token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		var answer struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&answer)
		e := &apiError{Status: resp.StatusCode, Code: answer.Error.Code, Message: answer.Error.Message}
		if e.Code == "" {
			e.Code = strconv.Itoa(resp.StatusCode)
		}
		if e.Message == "" {
			e.Message = http.StatusText(resp.StatusCode)
		}
		return e
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

type route struct {
	Port int    `json:"port"`
	URL  string `json:"url"`
}

type sandboxJSON struct {
	Name             string            `json:"name"`
	Status           string            `json:"status"`
	CurrentSessionID string            `json:"currentSessionId"`
	ExpiresAt        int64             `json:"expiresAt"`
	Tags             map[string]string `json:"tags"`
}

type sandboxResponse struct {
	Sandbox sandboxJSON `json:"sandbox"`
	Session struct {
		ID         string `json:"id"`
		StopReason string `json:"stopReason"`
		StartedAt  int64  `json:"startedAt"`
	} `json:"session"`
	Routes  []route `json:"routes"`
	Resumed bool    `json:"resumed"`
}

type resources struct {
	VCPUs int `json:"vcpus"`
}

type keepLast struct {
	Count int `json:"count"`
}

type source struct {
	Type       string `json:"type"`
	SnapshotID string `json:"snapshotId"`
}

type createRequest struct {
	ProjectID          string            `json:"projectId"`
	Name               string            `json:"name"`
	Region             string            `json:"region,omitempty"`
	Image              string            `json:"image,omitempty"`
	Source             *source           `json:"source,omitempty"`
	Ports              []int             `json:"ports"`
	Timeout            int64             `json:"timeout"`
	Resources          *resources        `json:"resources,omitempty"`
	Env                map[string]string `json:"env,omitempty"`
	Tags               map[string]string `json:"tags,omitempty"`
	Persistent         bool              `json:"persistent"`
	SnapshotExpiration int64             `json:"snapshotExpiration,omitempty"`
	KeepLastSnapshots  keepLast          `json:"keepLastSnapshots"`
}

type commandRequest struct {
	Command string   `json:"command"`
	Args    []string `json:"args"`
}

// Capabilities reports cold boots, no raw TCP, the configured architecture only and the plan limits that bound running sandboxes.
func (p *Provider) Capabilities() provider.Capabilities {
	return provider.Capabilities{
		Isolation:      provider.IsolationVM,
		Hosting:        provider.HostingHosted,
		MemorySnapshot: false,
		AutoResume:     false,
		MaxLifetime:    0,
		RawTCP:         false,
		Archs:          []string{p.cfg.Arch},
		MemoryQuota:    "Vercel plan limits: concurrent sandboxes (10 on Hobby, 10,000 on Pro) and 2 GB per vCPU, at most 8 vCPUs on Pro",
	}
}

func (p *Provider) repository() string {
	repo, _ := name.NewRepository(p.cfg.VCR, name.StrictValidation)
	return path.Base(repo.RepositoryStr())
}

func (p *Provider) image(key build.ImageKey) string {
	return fmt.Sprintf("%s:%s-%s", p.cfg.VCR, key, p.cfg.Arch)
}

// vcrKeychain signs in to Vercel Container Registry with the team id and token, and to every other registry as Docker does.
type vcrKeychain struct {
	registry, team, token string
}

func (k vcrKeychain) Resolve(target authn.Resource) (authn.Authenticator, error) {
	if target.RegistryStr() == k.registry {
		return &authn.Basic{Username: k.team, Password: k.token}, nil
	}
	return authn.DefaultKeychain.Resolve(target)
}

// Publish copies the builder's <Repo>:<key>-<arch> image to the same tag in VCR, unless VCR already holds that digest,
// then prepares the image key's seeded snapshot unless it has one.
func (p *Provider) Publish(ctx context.Context, key build.ImageKey, arch string) error {
	if arch != p.cfg.Arch {
		return refuse("publish", "", "runs %s only, not %s", p.cfg.Arch, arch)
	}
	if p.cfg.Repo == "" {
		return refuse("publish", "", "needs the builder's image repository")
	}
	vcr, _ := name.NewRepository(p.cfg.VCR, name.StrictValidation)
	opts := []crane.Option{
		crane.WithContext(ctx),
		crane.WithAuthFromKeychain(vcrKeychain{registry: vcr.RegistryStr(), team: p.team, token: p.token}),
		crane.WithTransport(chunkedUploads{inner: remote.DefaultTransport, size: p.chunk, wait: p.chunkRetry}),
	}
	src, dst := fmt.Sprintf("%s:%s-%s", p.cfg.Repo, key, arch), p.image(key)
	want, err := crane.Digest(src, opts...)
	if err != nil {
		return failPublish(err, "reading %s", src)
	}
	if have, err := crane.Digest(dst, opts...); err != nil || have != want {
		if err := uploadLayers(ctx, src, vcr, opts); err != nil {
			return err
		}
		if err := crane.Copy(src, dst, opts...); err != nil {
			return failPublish(err, "copying %s to %s", src, dst)
		}
	}
	_, err = p.prepare(ctx, "publish", key)
	return err
}

func uploadLayers(ctx context.Context, src string, vcr name.Repository, opts []crane.Option) error {
	img, err := crane.Pull(src, opts...)
	if err != nil {
		return failPublish(err, "reading %s", src)
	}
	layers, err := img.Layers()
	if err != nil {
		return failPublish(err, "reading the layers of %s", src)
	}
	pusher, err := remote.NewPusher(crane.GetOptions(opts...).Remote...)
	if err != nil {
		return failPublish(err, "writing to %s", vcr)
	}
	for _, layer := range layers {
		digest, err := layer.Digest()
		if err != nil {
			return failPublish(err, "reading the layers of %s", src)
		}
		if err := pusher.Upload(ctx, vcr, layer); err != nil {
			return failPublish(err, "copying layer %s of %s to %s", digest, src, vcr)
		}
	}
	return nil
}

func failPublish(err error, format string, args ...any) error {
	e := fail("publish", "", err)
	detail := e.Message
	var request *url.Error
	switch {
	case detail != "":
	case errors.As(err, &request):
		detail = request.Err.Error()
	default:
		detail = err.Error()
	}
	var registry *transport.Error
	if errors.As(err, &registry) && len(registry.Errors) > 0 {
		detail = fmt.Sprintf("%s (HTTP %d)", detail, registry.StatusCode)
	}
	e.Message = fmt.Sprintf(format, args...) + ": " + detail
	return e
}

type chunkedUploads struct {
	inner http.RoundTripper
	size  int
	wait  time.Duration
}

func (t chunkedUploads) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodPatch || req.Body == nil {
		return t.inner.RoundTrip(req)
	}
	defer req.Body.Close()
	chunk := make([]byte, t.size)
	location := req.URL
	var resp *http.Response
	for offset := int64(0); ; {
		n, err := io.ReadFull(req.Body, chunk)
		end := errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF)
		switch {
		case err != nil && !end:
		case end && req.ContentLength > 0 && offset+int64(n) != req.ContentLength:
			err = fmt.Errorf("the blob ended after %d of its %d bytes: %w", offset+int64(n), req.ContentLength, io.ErrUnexpectedEOF)
		case n == 0 && resp != nil:
			return resp, nil
		default:
			err = nil
		}
		if resp != nil {
			resp.Body.Close()
			if err == nil {
				location, err = resp.Request.URL.Parse(resp.Header.Get("Location"))
			}
		}
		if err != nil {
			return nil, err
		}
		if resp, err = t.send(req, location, offset, chunk[:n]); err != nil || end || resp.StatusCode/100 != 2 {
			return resp, err
		}
		offset += int64(n)
	}
}

func (t chunkedUploads) send(req *http.Request, location *url.URL, offset int64, body []byte) (*http.Response, error) {
	client := &http.Client{Transport: t.inner}
	wait := t.wait
	for attempt := 1; ; attempt++ {
		chunk := req.Clone(req.Context())
		chunk.URL, chunk.Host = location, ""
		chunk.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(body)), nil }
		chunk.Body, _ = chunk.GetBody()
		chunk.ContentLength = int64(len(body))
		if len(body) > 0 {
			chunk.Header.Set("Content-Range", fmt.Sprintf("%d-%d", offset, offset+int64(len(body))-1))
		}
		if location.Host != req.URL.Host {
			chunk.Header.Del("Authorization")
		}
		resp, err := client.Do(chunk)
		if err != nil || attempt == chunkAttempts || (resp.StatusCode != http.StatusRequestTimeout && resp.StatusCode < 500) {
			return resp, err
		}
		resp.Body.Close()
		select {
		case <-time.After(wait):
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
		wait *= 3
	}
}

func preparedName(key build.ImageKey) string {
	suffix := make([]byte, 8)
	_, _ = rand.Read(suffix)
	return preparedPrefix + string(key)[:16] + "-" + hex.EncodeToString(suffix)
}

func (p *Provider) prepare(ctx context.Context, op string, key build.ImageKey) (string, error) {
	sandboxes, err := p.list(ctx, op)
	if err != nil {
		return "", err
	}
	running := ""
	var ended, others []provider.Sandbox
	for _, s := range sandboxes {
		switch {
		case !strings.HasPrefix(s.ID, preparedPrefix):
		case s.State != provider.StateSuspended && s.State != "failed" && s.State != "aborted":
			if s.Image == key {
				running = s.ID
			}
		case s.Image == key:
			ended = append(ended, s)
		default:
			others = append(others, s)
		}
	}
	var unusable []provider.Sandbox
	for _, s := range ended {
		snapshot, err := p.latestSnapshot(ctx, op, s.ID)
		if err != nil || snapshot != "" {
			return snapshot, err
		}
		unusable = append(unusable, s)
	}
	if running != "" {
		return "", refuse(op, running, "another prepare of image key %s is still running; retry once it finishes", key)
	}
	for _, s := range others {
		snapshot, err := p.latestSnapshot(ctx, op, s.ID)
		if err != nil {
			return "", err
		}
		if snapshot == "" {
			unusable = append(unusable, s)
		}
	}
	for _, s := range unusable {
		if err := p.remove(ctx, op, s.ID); err != nil {
			return "", err
		}
		slog.InfoContext(ctx, "Deleted a prepare sandbox left without a snapshot", "sandbox_id", s.ID, "image", p.image(s.Image))
	}
	name := preparedName(key)
	started := time.Now()
	slog.InfoContext(ctx, "Preparing the image's seeded snapshot", "sandbox_id", name, "image", p.image(key))
	prepareToken := token()
	req := p.newRequest(name)
	req.Image = p.image(key)
	req.Env = map[string]string{tokenEnv: prepareToken}
	req.Tags = map[string]string{tagRepository: p.repository(), tagKey: string(key)}
	req.Timeout = min(p.prepareTimeout+p.ready, maxSession).Milliseconds()
	req.SnapshotExpiration = keptPrepared.Milliseconds()
	created, err := p.create(ctx, op, req)
	if err != nil {
		return "", p.abandon(ctx, name, err)
	}
	if _, err := p.boot(ctx, op, name, created, prepareToken); err != nil {
		return "", p.abandon(ctx, name, err)
	}
	var taken struct {
		Snapshot struct {
			ID string `json:"id"`
		} `json:"snapshot"`
	}
	expiration := map[string]int64{"expiration": keptPrepared.Milliseconds()}
	if err := p.call(ctx, http.MethodPost, "/v3/sandboxes/sessions/"+url.PathEscape(created.Session.ID)+"/snapshot", nil, expiration, &taken); err != nil {
		return "", p.abandon(ctx, name, fail(op, name, err))
	}
	slog.InfoContext(ctx, "Prepared the image's seeded snapshot", "sandbox_id", name, "snapshot_id", taken.Snapshot.ID, "elapsed", time.Since(started))
	return taken.Snapshot.ID, nil
}

func (p *Provider) latestSnapshot(ctx context.Context, op, name string) (string, error) {
	var page struct {
		Snapshots []struct {
			ID             string `json:"id"`
			Status         string `json:"status"`
			CreationMethod string `json:"creationMethod"`
		} `json:"snapshots"`
	}
	query := url.Values{"project": {p.project}, "name": {name}, "sortOrder": {"desc"}}
	if err := p.call(ctx, http.MethodGet, "/v2/sandboxes/snapshots", query, nil, &page); err != nil {
		return "", fail(op, name, err)
	}
	for _, snapshot := range page.Snapshots {
		// Vercel snapshots a persistent sandbox automatically when its session ends, seeded or not.
		if snapshot.Status == "created" && snapshot.CreationMethod != "automatic" {
			return snapshot.ID, nil
		}
	}
	return "", nil
}

// Launch creates a sandbox from the image key's seeded snapshot, preparing one when it has none, starts the guest agent
// and returns once it reports ready.
func (p *Provider) Launch(ctx context.Context, opts provider.LaunchOptions) (*provider.Sandbox, error) {
	if opts.Arch != p.cfg.Arch {
		return nil, refuse("launch", "", "runs %s only, not %s", p.cfg.Arch, opts.Arch)
	}
	policy := opts.Spec.Policy
	if policy.MaxLifetime > maxSession {
		return nil, refuse("launch", "", "max_lifetime %s is past Vercel's session cap of %s", policy.MaxLifetime, maxSession)
	}
	suffix := make([]byte, 8)
	_, _ = rand.Read(suffix)
	id := "sbx-" + hex.EncodeToString(suffix)
	agentToken := token()
	launch, err := opts.Config(id, p.cfg.Domain, agentToken)
	if err != nil {
		return nil, refuse("launch", "", "%v", err)
	}
	payload, err := json.Marshal(launch)
	if err != nil {
		return nil, fail("launch", "", err)
	}
	snapshot, err := p.prepare(ctx, "launch", opts.Image)
	if err != nil {
		return nil, err
	}
	req := p.newRequest(id)
	req.Source = &source{Type: "snapshot", SnapshotID: snapshot}
	lifetime := cmp.Or(policy.MaxLifetime, maxSession)
	req.Timeout = lifetime.Milliseconds()
	req.Env = map[string]string{launchEnv: string(payload)}
	req.Tags = map[string]string{tagRepository: p.repository(), tagKey: string(opts.Image), tagToken: agentToken}
	if policy.Idle > 0 {
		req.Timeout = min(policy.Idle+p.ready, lifetime).Milliseconds()
		req.Tags[tagIdle], req.Tags[tagLifetime] = policy.Idle.String(), lifetime.String()
	}
	if policy.SuspendedTTL > 0 {
		req.SnapshotExpiration = max(policy.SuspendedTTL, minSnapshot).Milliseconds()
	}
	created, err := p.create(ctx, "launch", req)
	if err != nil {
		return nil, p.abandon(ctx, id, err)
	}
	sandbox, err := p.boot(ctx, "launch", id, created, "")
	if err != nil {
		return nil, p.abandon(ctx, id, err)
	}
	return sandbox, nil
}

func (p *Provider) newRequest(name string) createRequest {
	req := createRequest{ProjectID: p.project, Name: name, Ports: []int{agentPort}, Persistent: true, KeepLastSnapshots: keepLast{Count: 1}}
	// Vercel runs arm64 only in iad1, whatever the project's default region.
	if p.cfg.Arch == "arm64" {
		req.Region = "iad1"
	}
	if p.cfg.VCPUs > 0 {
		req.Resources = &resources{VCPUs: p.cfg.VCPUs}
	}
	return req
}

func (p *Provider) create(ctx context.Context, op string, req createRequest) (*sandboxResponse, error) {
	waiting, cancel := context.WithTimeout(ctx, p.ready)
	defer cancel()
	waited := false
	for {
		var created sandboxResponse
		err := p.call(ctx, http.MethodPost, "/v3/sandboxes", nil, req, &created)
		if err == nil {
			return &created, nil
		}
		if !preparing(err) {
			return nil, fail(op, "", err)
		}
		if !waited {
			slog.WarnContext(ctx, "VCR is still preparing the image; waiting", "image", req.Image)
			waited = true
		}
		if serr := sleep(waiting, p.poll); serr != nil {
			if ctx.Err() != nil {
				return nil, fail(op, "", ctx.Err())
			}
			return nil, fail(op, "", err)
		}
	}
}

// boot starts the guest agent and waits until it reports ready, or with a prepareToken, which the create request put
// in the agent's environment to start it prepared, waits, sending that token, until it reports prepared.
func (p *Provider) boot(ctx context.Context, op, id string, got *sandboxResponse, prepareToken string) (*provider.Sandbox, error) {
	limit, want, check := p.ready, "ready", (*agent.Client).Ready
	prepared := prepareToken != ""
	if prepared {
		limit, want, check = p.prepareTimeout, "prepared", (*agent.Client).Prepared
	}
	start := commandRequest{Command: "/bin/sh", Args: append([]string{"-c", startScript, "sh"}, p.cfg.Agent...)}
	if err := p.call(ctx, http.MethodPost, "/v2/sandboxes/sessions/"+url.PathEscape(got.Session.ID)+"/cmd", nil, start, nil); err != nil {
		return nil, fail(op, id, err)
	}
	base, header, err := p.route(op, id, got)
	if err != nil {
		return nil, err
	}
	if prepared {
		header.Set(agent.TokenHeader, prepareToken)
	}
	guest := agent.NewClient(base, header)
	waiting, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	var last error
	expired := func(err error) error {
		return &provider.Error{Provider: providerName, Op: op, ID: id, Message: fmt.Sprintf("not %s within %s (last agent error: %v)", want, limit, last), Err: err}
	}
	for {
		current, err := p.fetch(waiting, op, id)
		if err != nil {
			if waiting.Err() != nil && ctx.Err() == nil {
				return nil, expired(err)
			}
			return nil, err
		}
		if current.Sandbox.Status != "running" {
			return nil, refuse(op, id, "sandbox %s before %s: %s", state(current.Sandbox.Status), want, current.Session.StopReason)
		}
		done, err := check(guest, waiting)
		if done {
			sandbox := p.toSandbox(current.Sandbox)
			return &sandbox, nil
		}
		var seed *agent.SeedError
		var load *agent.LoadError
		if errors.As(err, &seed) || errors.As(err, &load) {
			return nil, fail(op, id, err)
		}
		if err != nil {
			last = err
		}
		if err := sleep(waiting, p.poll); err != nil {
			return nil, expired(err)
		}
	}
}

func (p *Provider) abandon(ctx context.Context, id string, err error) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if rerr := p.remove(cleanup, "abandon", id); rerr != nil {
		err = errors.Join(err, rerr)
	}
	slog.WarnContext(ctx, "Abandoned a sandbox that never got ready", "sandbox_id", id, "error", err)
	return err
}

func state(status string) string {
	switch status {
	case "running":
		return provider.StateRunning
	case "stopping":
		return provider.StateSuspending
	case "stopped":
		return provider.StateSuspended
	default:
		return status
	}
}

func (p *Provider) toSandbox(s sandboxJSON) provider.Sandbox {
	sandbox := provider.Sandbox{ID: s.Name, State: state(s.Status), Image: build.ImageKey(s.Tags[tagKey]), Arch: p.cfg.Arch}
	if s.ExpiresAt > 0 {
		sandbox.Expires = time.UnixMilli(s.ExpiresAt).UTC()
	}
	return sandbox
}

// fetch returns any sandbox in the project by name; sandbox narrows it to the configured repository's.
func (p *Provider) fetch(ctx context.Context, op, id string) (*sandboxResponse, error) {
	var got sandboxResponse
	err := p.call(ctx, http.MethodGet, "/v2/sandboxes/"+url.PathEscape(id), url.Values{"projectId": {p.project}}, nil, &got)
	if status(err, http.StatusNotFound) {
		return nil, &provider.NotFoundError{ID: id}
	}
	if err != nil {
		return nil, fail(op, id, err)
	}
	return &got, nil
}

func (p *Provider) sandbox(ctx context.Context, op, id string) (*sandboxResponse, error) {
	got, err := p.fetch(ctx, op, id)
	if err != nil {
		return nil, err
	}
	if got.Sandbox.Tags[tagRepository] != p.repository() {
		return nil, &provider.NotFoundError{ID: id}
	}
	return got, nil
}

// reach extends a running sandbox's session for this use and returns its public route to the agent, the headers every
// agent call carries, and how often a use kept open must reach it again to keep the session up.
func (p *Provider) reach(ctx context.Context, op, id string) (string, http.Header, time.Duration, error) {
	got, err := p.sandbox(ctx, op, id)
	if err != nil {
		return "", nil, 0, err
	}
	if got.Sandbox.Status != "running" {
		return "", nil, 0, refuse(op, id, "sandbox is %s; resume it first", state(got.Sandbox.Status))
	}
	refresh, err := p.extend(ctx, op, id, got)
	if err != nil {
		return "", nil, 0, err
	}
	base, header, err := p.route(op, id, got)
	return base, header, refresh, err
}

// extend moves the session's end to idle from now, within its lifetime, once the end has fallen half a refresh behind, and
// returns that refresh, a third of idle, or zero for a sandbox launched without an idle policy.
func (p *Provider) extend(ctx context.Context, op, id string, got *sandboxResponse) (time.Duration, error) {
	tag, ok := got.Sandbox.Tags[tagIdle]
	if !ok {
		return 0, nil
	}
	idle, err := time.ParseDuration(tag)
	lifetime, lerr := time.ParseDuration(got.Sandbox.Tags[tagLifetime])
	if err != nil || lerr != nil {
		return 0, refuse(op, id, "tags %s %q and %s %q are not both durations", tagIdle, tag, tagLifetime, got.Sandbox.Tags[tagLifetime])
	}
	refresh := idle / 3
	want := p.now().Add(idle)
	if last := time.UnixMilli(got.Session.StartedAt).Add(lifetime); last.Before(want) {
		want = last
	}
	end := time.UnixMilli(got.Sandbox.ExpiresAt)
	if want.Sub(end) < refresh/2 {
		return refresh, nil
	}
	session := got.Sandbox.CurrentSessionID
	e := p.extension(session, end)
	select {
	case e.lock <- struct{}{}:
	case <-ctx.Done():
		return 0, fail(op, id, ctx.Err())
	}
	defer func() { <-e.lock }()
	p.mu.Lock()
	if e.end.After(end) {
		end = e.end
	}
	p.mu.Unlock()
	if want.Sub(end) < refresh/2 {
		return refresh, nil
	}
	body := map[string]int64{"duration": want.Sub(end).Milliseconds()}
	if err := p.call(ctx, http.MethodPost, "/v2/sandboxes/sessions/"+url.PathEscape(session)+"/extend-timeout", nil, body, nil); err != nil {
		return 0, fail(op, id, err)
	}
	p.mu.Lock()
	e.end = want
	p.mu.Unlock()
	return refresh, nil
}

func (p *Provider) extension(session string, end time.Time) *extension {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	for k, e := range p.extensions {
		if e.end.Before(now) && len(e.lock) == 0 {
			delete(p.extensions, k)
		}
	}
	e, ok := p.extensions[session]
	if !ok {
		e = &extension{lock: make(chan struct{}, 1), end: end}
		p.extensions[session] = e
	}
	return e
}

func (p *Provider) route(op, id string, got *sandboxResponse) (string, http.Header, error) {
	for _, r := range got.Routes {
		if r.Port == agentPort {
			return strings.TrimSuffix(r.URL, "/"), http.Header{agent.TokenHeader: {got.Sandbox.Tags[tagToken]}}, nil
		}
	}
	return "", nil, refuse(op, id, "sandbox exposes no route to the agent's port %d", agentPort)
}

func (p *Provider) liveAgent(ctx context.Context, op, id string) (*agent.Client, func(), error) {
	base, header, refresh, err := p.reach(ctx, op, id)
	if err != nil {
		return nil, nil, err
	}
	release := ingress.Refresh(ctx, refresh, func(ctx context.Context) error {
		_, _, _, err := p.reach(ctx, op, id)
		return err
	})
	return agent.NewClient(base, header), release, nil
}

// Get returns the sandbox while Vercel keeps it, a suspended one included.
func (p *Provider) Get(ctx context.Context, id string) (*provider.Sandbox, error) {
	got, err := p.sandbox(ctx, "get", id)
	if err != nil {
		return nil, err
	}
	sandbox := p.toSandbox(got.Sandbox)
	return &sandbox, nil
}

// List returns the sandboxes of the configured VCR repository, running and suspended, its prepare sandboxes included.
func (p *Provider) List(ctx context.Context) ([]provider.Sandbox, error) {
	return p.list(ctx, "list")
}

func (p *Provider) list(ctx context.Context, op string) ([]provider.Sandbox, error) {
	sandboxes := []provider.Sandbox{}
	query := url.Values{"project": {p.project}, "tags": {tagRepository + ":" + p.repository()}}
	for {
		var page struct {
			Sandboxes  []sandboxJSON `json:"sandboxes"`
			Pagination struct {
				Next *string `json:"next"`
			} `json:"pagination"`
		}
		if err := p.call(ctx, http.MethodGet, "/v2/sandboxes", query, nil, &page); err != nil {
			return nil, fail(op, "", err)
		}
		for _, s := range page.Sandboxes {
			sandboxes = append(sandboxes, p.toSandbox(s))
		}
		if page.Pagination.Next == nil {
			return sandboxes, nil
		}
		query.Set("cursor", *page.Pagination.Next)
	}
}

// Suspend stops the sandbox's session, which Vercel keeps as a filesystem snapshot.
func (p *Provider) Suspend(ctx context.Context, id string) error {
	got, err := p.sandbox(ctx, "suspend", id)
	if err != nil || got.Sandbox.Status != "running" {
		return err
	}
	if err := p.call(ctx, http.MethodPost, "/v2/sandboxes/sessions/"+url.PathEscape(got.Sandbox.CurrentSessionID)+"/stop", nil, nil, nil); err != nil {
		return fail("suspend", id, err)
	}
	return nil
}

// Resume cold-boots a suspended sandbox from its filesystem snapshot and returns once the guest agent reports ready.
func (p *Provider) Resume(ctx context.Context, id string) error {
	got, err := p.sandbox(ctx, "resume", id)
	if err != nil || got.Sandbox.Status == "running" {
		return err
	}
	var resumed sandboxResponse
	query := url.Values{"projectId": {p.project}, "resume": {"true"}}
	if err := p.call(ctx, http.MethodGet, "/v2/sandboxes/"+url.PathEscape(id), query, nil, &resumed); err != nil {
		return fail("resume", id, err)
	}
	if !resumed.Resumed {
		return nil
	}
	_, err = p.boot(ctx, "resume", id, &resumed, "")
	return err
}

// Terminate deletes the sandbox and the snapshots only it uses; a sandbox that is gone is left as it is.
func (p *Provider) Terminate(ctx context.Context, id string) error {
	_, err := p.sandbox(ctx, "terminate", id)
	var gone *provider.NotFoundError
	if errors.As(err, &gone) {
		return nil
	}
	if err != nil {
		return err
	}
	return p.remove(ctx, "terminate", id)
}

func (p *Provider) remove(ctx context.Context, op, id string) error {
	query := url.Values{"projectId": {p.project}, "deleteOrphanSnapshots": {"true"}}
	err := p.call(ctx, http.MethodDelete, "/v2/sandboxes/"+url.PathEscape(id), query, nil, nil)
	if err != nil && !status(err, http.StatusNotFound) {
		return fail(op, id, err)
	}
	return nil
}

// Exec runs command in the sandbox through its guest agent and returns the exit code.
func (p *Provider) Exec(ctx context.Context, id string, command []string, env map[string]string, stdout, stderr io.Writer) (int, error) {
	guest, release, err := p.liveAgent(ctx, "exec", id)
	if err != nil {
		return 0, err
	}
	defer release()
	code, err := guest.Exec(ctx, command, env, stdout, stderr)
	if err != nil {
		return 0, fail("exec", id, err)
	}
	return code, nil
}

// Logs writes a service's log lines through the guest agent, following them while follow is set.
func (p *Provider) Logs(ctx context.Context, id, service string, follow bool, w io.Writer) error {
	guest, release, err := p.liveAgent(ctx, "logs", id)
	if err != nil {
		return err
	}
	defer release()
	if err := guest.Logs(ctx, service, follow, w); err != nil {
		return fail("logs", id, err)
	}
	return nil
}

// Deploy sends a gzip tar of project files to the guest agent as revision, writing its progress lines to progress.
func (p *Provider) Deploy(ctx context.Context, id, revision string, tarGz io.Reader, progress io.Writer) error {
	guest, release, err := p.liveAgent(ctx, "deploy", id)
	if err != nil {
		return err
	}
	defer release()
	if err := guest.Deploy(ctx, revision, tarGz, progress); err != nil {
		return fail("deploy", id, err)
	}
	return nil
}

// Route reaches a guest port through the sandbox's public route to the guest agent's TCP-over-WebSocket bridge.
func (p *Provider) Route(ctx context.Context, id string, guestPort int) (provider.Route, error) {
	base, header, refresh, err := p.reach(ctx, "route", id)
	if err != nil {
		return provider.Route{}, err
	}
	endpoint := "ws" + strings.TrimPrefix(base, "http") + "/tcp/" + strconv.Itoa(guestPort)
	return provider.Route{Endpoint: endpoint, Header: header, Refresh: refresh}, nil
}
