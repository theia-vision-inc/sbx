package modal

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	sdk "github.com/modal-labs/modal-client/go"
	pb "github.com/modal-labs/modal-client/go/proto/modal_proto"
	"github.com/theia-vision-inc/sbx/build"
	"github.com/theia-vision-inc/sbx/provider"
	"github.com/theia-vision-inc/sbx/spec"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	key      build.ImageKey = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	otherKey build.ImageKey = "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
)

// fakeModal keeps sandboxes, their tags and published images in memory and records every call.
type fakeModal struct {
	mu         sync.Mutex
	calls      []string
	images     map[string]bool
	publishes  []string
	publishErr error
	creates    []*sdk.SandboxCreateParams
	createdOn  []string
	createErr  error
	tagsOf     map[string]map[string]string
	exits      map[string]*int
	stdins     map[string][]byte
	tunnelsOf  map[int]*sdk.Tunnel
	onCreate   func(id string)
	terminated []string
}

func newFake(agentHost string, agentPort int) *fakeModal {
	return &fakeModal{
		images: map[string]bool{"sbx-theia-amd64:" + string(key): true},
		tagsOf: map[string]map[string]string{},
		exits:  map[string]*int{},
		stdins: map[string][]byte{},
		tunnelsOf: map[int]*sdk.Tunnel{
			19080: {Host: agentHost, Port: agentPort},
			4443:  {Host: "r1.modal.host", Port: 443, UnencryptedHost: "r1.modal.host", UnencryptedPort: 41443},
			8883:  {Host: "r2.modal.host", Port: 443, UnencryptedHost: "r2.modal.host", UnencryptedPort: 48883},
		},
	}
}

func (f *fakeModal) record(call string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call)
}

func notFound(id string) error {
	return status.Error(codes.NotFound, "Sandbox "+id+" not found")
}

func (f *fakeModal) published(_ context.Context, image string) (bool, error) {
	f.record("published")
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.images[image], nil
}

func (f *fakeModal) publish(_ context.Context, ref, secret string, ecr bool, image string) error {
	f.record("publish")
	f.mu.Lock()
	defer f.mu.Unlock()
	f.publishes = append(f.publishes, fmt.Sprintf("%s %s %v %s", ref, secret, ecr, image))
	if f.publishErr != nil {
		return f.publishErr
	}
	f.images[image] = true
	return nil
}

func (f *fakeModal) create(_ context.Context, image string, params *sdk.SandboxCreateParams) (string, error) {
	f.record("create")
	f.mu.Lock()
	if !f.images[image] {
		f.mu.Unlock()
		return "", sdk.NotFoundError{Exception: "Image " + image + " not found"}
	}
	f.creates = append(f.creates, params)
	f.createdOn = append(f.createdOn, image)
	if f.createErr != nil {
		f.mu.Unlock()
		return "", f.createErr
	}
	id := sandboxID(len(f.creates))
	tags := map[string]string{}
	for k, v := range params.Tags {
		tags[k] = v
	}
	f.tagsOf[id] = tags
	onCreate := f.onCreate
	f.mu.Unlock()
	if onCreate != nil {
		onCreate(id)
	}
	return id, nil
}

func (f *fakeModal) stdin(_ context.Context, id string, data []byte) error {
	f.record("stdin")
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stdins[id] = append(f.stdins[id], data...)
	return nil
}

func (f *fakeModal) tags(_ context.Context, id string) (map[string]string, error) {
	f.record("tags")
	f.mu.Lock()
	defer f.mu.Unlock()
	tags, ok := f.tagsOf[id]
	if !ok {
		return nil, notFound(id)
	}
	return tags, nil
}

func (f *fakeModal) poll(_ context.Context, id string) (*int, error) {
	f.record("poll")
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.tagsOf[id]; !ok {
		return nil, notFound(id)
	}
	return f.exits[id], nil
}

func (f *fakeModal) list(context.Context) ([]string, error) {
	f.record("list")
	f.mu.Lock()
	defer f.mu.Unlock()
	ids := []string{}
	for i := range f.creates {
		if id := sandboxID(i + 1); f.exits[id] == nil {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

func (f *fakeModal) tunnels(_ context.Context, id string, _ time.Duration) (map[int]*sdk.Tunnel, error) {
	f.record("tunnels")
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.tagsOf[id]; !ok {
		return nil, notFound(id)
	}
	return f.tunnelsOf, nil
}

func (f *fakeModal) terminate(_ context.Context, id string) error {
	f.record("terminate")
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.tagsOf[id]; !ok {
		return notFound(id)
	}
	f.terminated = append(f.terminated, id)
	code := 137
	f.exits[id] = &code
	return nil
}

func (f *fakeModal) exit(id string, code int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.exits[id] = &code
}

// fakeAgent serves the guest agent API behind Modal's TLS tunnel, checking the token a launch tagged its sandbox with.
type fakeAgent struct {
	fake    *fakeModal
	ready   atomic.Bool
	mu      sync.Mutex
	execs   []map[string]any
	deploys []string
}

func (a *fakeAgent) tokened(token string) bool {
	a.fake.mu.Lock()
	defer a.fake.mu.Unlock()
	for _, tags := range a.fake.tagsOf {
		if token != "" && tags["sbx-token"] == token {
			return true
		}
	}
	return false
}

func (a *fakeAgent) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !a.tokened(r.Header.Get("X-Sbx-Agent-Token")) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	enc := json.NewEncoder(w)
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/healthz":
		_ = enc.Encode(map[string]bool{"ready": a.ready.Load()})
	case r.Method == http.MethodPost && r.URL.Path == "/exec":
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		a.mu.Lock()
		a.execs = append(a.execs, body)
		a.mu.Unlock()
		_ = enc.Encode(map[string]string{"stdout": "hello "})
		_ = enc.Encode(map[string]string{"stderr": "warn\n"})
		_ = enc.Encode(map[string]string{"stdout": "world\n"})
		_ = enc.Encode(map[string]int{"exit": 3})
	case r.Method == http.MethodPost && r.URL.Path == "/deploy":
		body, _ := io.ReadAll(r.Body)
		a.mu.Lock()
		a.deploys = append(a.deploys, r.Header.Get("X-Sbx-Revision")+" "+string(body))
		a.mu.Unlock()
		_ = enc.Encode(map[string]string{"progress": "Running the deploy command"})
		_ = enc.Encode(map[string]string{"revision": r.Header.Get("X-Sbx-Revision")})
	case r.Method == http.MethodGet && r.URL.Path == "/logs":
		if r.URL.Query().Get("service") != "chrome" || r.URL.Query().Get("follow") != "false" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_ = enc.Encode(map[string]string{"service": "chrome", "stream": "stdout", "line": "started"})
		_ = enc.Encode(map[string]string{"service": "chrome", "stream": "stderr", "line": "devtools on 9222"})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func harness(t *testing.T) (*Provider, *fakeModal, *fakeAgent) {
	t.Helper()
	agent := &fakeAgent{}
	agent.ready.Store(true)
	server := httptest.NewTLSServer(agent)
	t.Cleanup(server.Close)
	host, port, err := net.SplitHostPort(strings.TrimPrefix(server.URL, "https://"))
	if err != nil {
		t.Fatal(err)
	}
	portNumber, _ := strconv.Atoi(port)
	fake := newFake(host, portNumber)
	agent.fake = fake
	p := &Provider{
		cfg: Config{
			App:            "sbx-theia",
			Domain:         "sbx.example.com",
			Agent:          []string{"/usr/local/bin/sbx-boot", "/srv/theia/sbx.toml"},
			Repo:           "111122223333.dkr.ecr.us-east-1.amazonaws.com/sbx-theia",
			RegistrySecret: "sbx-registry",
			Egress:         []string{"*.workos.com", "api.github.com"},
			MemoryMiB:      8192,
		},
		api:    fake,
		client: server.Client(),
		poll:   time.Millisecond,
		ready:  2 * time.Second,
	}
	return p, fake, agent
}

func theia(t *testing.T) *spec.Spec {
	t.Helper()
	s, err := spec.Load("../../spec/testdata/theia.toml")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	return s
}

func theiaOptions(t *testing.T) provider.LaunchOptions {
	return provider.LaunchOptions{
		Image: key,
		Arch:  "amd64",
		Spec:  theia(t),
		Secrets: map[string]string{
			"WORKOS_API_KEY":           "sk_test_x",
			"WORKOS_CLIENT_ID":         "client_x",
			"WORKOS_M2M_CLIENT_SECRET": "m2m",
		},
		Env: map[string]string{"THEIA_ENV": "sandbox"},
	}
}

func providerError(t *testing.T, err error) *provider.Error {
	t.Helper()
	var got *provider.Error
	if !errors.As(err, &got) {
		t.Fatalf("error = %v (%T), want a *provider.Error", err, err)
	}
	return got
}

func sandboxID(n int) string { return fmt.Sprintf("sb-%022d", n) }

//----//
// TESTS FOR Capabilities (what modal declares)
//----//

func TestCapabilitiesDeclareRawTCPAndNoMemorySnapshot(t *testing.T) {
	p, _, _ := harness(t)
	got := p.Capabilities()
	want := provider.Capabilities{
		Isolation:      provider.IsolationVM,
		Hosting:        provider.HostingHosted,
		MemorySnapshot: false,
		AutoResume:     false,
		MaxLifetime:    24 * time.Hour,
		RawTCP:         true,
		Archs:          []string{"amd64"},
		MemoryQuota:    "Modal workspace limits on concurrent Sandboxes and their CPU and memory, set by the workspace's plan",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Capabilities = %+v, want %+v", got, want)
	}
}

//----//
// TESTS FOR the Provider interface (the Acceptance cases end to end against fakes)
//----//

func TestTheiaCasesThroughTheInterface(t *testing.T) {
	p, fake, agent := harness(t)
	var sbx provider.Provider = p
	ctx := context.Background()

	before := time.Now()
	launched, err := sbx.Launch(ctx, theiaOptions(t))
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	after := time.Now()
	id := sandboxID(1)
	if launched.ID != id || launched.State != provider.StateRunning || launched.Image != key || launched.Arch != "amd64" {
		t.Fatalf("Launch = %+v", *launched)
	}
	if launched.Expires.Before(before.Add(8*time.Hour).Truncate(time.Second)) || launched.Expires.After(after.Add(8*time.Hour)) {
		t.Errorf("Expires = %s, want launch time plus the spec's 8h", launched.Expires)
	}

	if fake.createdOn[0] != "sbx-theia-amd64:"+string(key) {
		t.Errorf("created on image %q", fake.createdOn[0])
	}
	params := fake.creates[0]
	wantCommand := []string{"/bin/sh", "-c", bootScript, "sbx-boot", "/usr/local/bin/sbx-boot", "/srv/theia/sbx.toml"}
	if !reflect.DeepEqual(params.Command, wantCommand) {
		t.Errorf("Command = %q, want %q", params.Command, wantCommand)
	}
	if params.Runtime != sdk.SandboxRuntimeVM {
		t.Errorf("Runtime = %q, want Modal's VM runtime", params.Runtime)
	}
	if params.Timeout != 8*time.Hour || params.IdleTimeout != 15*time.Minute || params.MemoryMiB != 8192 {
		t.Errorf("Timeout, IdleTimeout, MemoryMiB = %s, %s, %d; want 8h, 15m, 8192", params.Timeout, params.IdleTimeout, params.MemoryMiB)
	}
	if !reflect.DeepEqual(params.EncryptedPorts, []int{19080}) || !reflect.DeepEqual(params.UnencryptedPorts, []int{4443, 4444, 4446, 8883}) {
		t.Errorf("ports = encrypted %v, unencrypted %v; want the agent encrypted and each spec guest port once, raw", params.EncryptedPorts, params.UnencryptedPorts)
	}
	wantPolicy := &sdk.OutboundPolicy{Routes: []sdk.OutboundRoute{sdk.OutboundRouteTLS{Domains: p.cfg.Egress}, sdk.OutboundRouteAny{Redirect: sdk.OutboundBlock{}}}}
	if !reflect.DeepEqual(params.OutboundPolicy, wantPolicy) {
		t.Errorf("outbound policy = %+v, want TLS to %v and everything else blocked", params.OutboundPolicy, p.cfg.Egress)
	}
	if len(params.Env) != 0 || len(params.Secrets) != 0 {
		t.Errorf("Env %v and Secrets %v carry values, want the launch config on stdin only", params.Env, params.Secrets)
	}
	tags := params.Tags
	if tags["sbx-app"] != "sbx-theia" || tags["sbx-image"] != string(key) || len(tags["sbx-token"]) < 32 {
		t.Errorf("tags = %v", tags)
	}
	if expires, err := time.Parse(time.RFC3339, tags["sbx-expires"]); err != nil || !expires.Equal(launched.Expires) {
		t.Errorf("sbx-expires tag = %q, want %s", tags["sbx-expires"], launched.Expires.Format(time.RFC3339))
	}
	for _, value := range tags {
		if strings.Contains(value, "sk_test_x") {
			t.Errorf("a tag holds a secret: %v", tags)
		}
	}
	stdin := fake.stdins[id]
	if !bytes.HasSuffix(stdin, []byte("\n")) {
		t.Errorf("stdin = %q, want one JSON line", stdin)
	}
	var launch provider.LaunchConfig
	if err := json.Unmarshal(stdin, &launch); err != nil {
		t.Fatalf("launch config on stdin: %v", err)
	}
	if launch.ID != id || launch.Domain != "sbx.example.com" || launch.AgentToken != tags["sbx-token"] || launch.Secrets["WORKOS_API_KEY"] != "sk_test_x" || launch.Env["THEIA_ENV"] != "sandbox" {
		t.Errorf("launch config = %+v", launch)
	}

	got, err := sbx.Get(ctx, id)
	if err != nil || *got != *launched {
		t.Fatalf("Get = %+v, %v; want %+v", got, err, *launched)
	}

	var stdout, stderr bytes.Buffer
	code, err := sbx.Exec(ctx, id, []string{"psql", "-c", "select 1"}, map[string]string{"PGUSER": "theia"}, &stdout, &stderr)
	if err != nil || code != 3 || stdout.String() != "hello world\n" || stderr.String() != "warn\n" {
		t.Fatalf("Exec = %d, %v, stdout %q, stderr %q", code, err, stdout.String(), stderr.String())
	}
	if body := agent.execs[0]; fmt.Sprint(body["command"]) != "[psql -c select 1]" || fmt.Sprint(body["env"]) != "map[PGUSER:theia]" {
		t.Errorf("agent exec body = %v", body)
	}

	var logs bytes.Buffer
	if err := sbx.Logs(ctx, id, "chrome", false, &logs); err != nil {
		t.Fatalf("Logs: %v", err)
	}
	if logs.String() != "started\ndevtools on 9222\n" {
		t.Errorf("Logs wrote %q", logs.String())
	}
	if err := sbx.Logs(ctx, id, "nope", false, io.Discard); err == nil {
		t.Errorf("Logs of an unknown service succeeded")
	}

	var progress bytes.Buffer
	if err := sbx.Deploy(ctx, id, "abc123", strings.NewReader("tarball"), &progress); err != nil {
		t.Fatalf("Deploy through the agent's encrypted tunnel: %v", err)
	}
	if fmt.Sprint(agent.deploys) != "[abc123 tarball]" || progress.String() != "Running the deploy command\n" {
		t.Errorf("Deploy sent %q and wrote progress %q", agent.deploys, progress.String())
	}

	route, err := sbx.Route(ctx, id, 8883)
	if err != nil || route.Endpoint != "tcp://r2.modal.host:48883" || len(route.Header) != 0 {
		t.Errorf("Route(8883) = %+v, %v; want Modal's raw TCP tunnel", route, err)
	}
	if _, err := sbx.Route(ctx, id, 4446); err == nil || !strings.Contains(err.Error(), "4446") {
		t.Errorf("Route to a port without a tunnel = %v, want a refusal naming it", err)
	}

	resolve := provider.Resolver(sbx, theia(t), "sbx.example.com")
	device, err := resolve(ctx, "device-"+id+".sbx.example.com", 8443)
	if err != nil || device.Endpoint != "tcp://r1.modal.host:41443" {
		t.Errorf("device port through the ingress = %+v, %v; want guest 4443's raw TCP tunnel", device, err)
	}

	second, err := sbx.Launch(ctx, theiaOptions(t))
	if err != nil {
		t.Fatalf("second Launch: %v", err)
	}
	fake.exit(second.ID, 0)
	list, err := sbx.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 1 || list[0] != *launched {
		t.Fatalf("List = %+v, want only the live sandbox %+v", list, *launched)
	}
	if ended, err := sbx.Get(ctx, second.ID); err != nil || ended.State != provider.StateTerminated {
		t.Errorf("Get of an exited sandbox = %+v, %v; want terminated", ended, err)
	}
	if _, err := sbx.Exec(ctx, second.ID, []string{"true"}, nil, io.Discard, io.Discard); !isNotFound(err) {
		t.Errorf("Exec in an exited sandbox = %v, want a *provider.NotFoundError", err)
	}

	if err := sbx.Terminate(ctx, id); err != nil {
		t.Fatalf("Terminate: %v", err)
	}
	if err := sbx.Terminate(ctx, id); err != nil {
		t.Fatalf("second Terminate: %v", err)
	}
	if err := sbx.Terminate(ctx, sandboxID(99)); err != nil {
		t.Fatalf("Terminate of a missing sandbox: %v", err)
	}
	if !reflect.DeepEqual(fake.terminated, []string{id}) {
		t.Fatalf("terminate calls = %v, want one for %s", fake.terminated, id)
	}
}

func isNotFound(err error) bool {
	var missing *provider.NotFoundError
	return errors.As(err, &missing)
}

func TestPolicyDefaultsAndLifetimeCap(t *testing.T) {
	p, fake, _ := harness(t)
	opts := theiaOptions(t)
	opts.Spec.Policy = spec.Policy{}
	if _, err := p.Launch(context.Background(), opts); err != nil {
		t.Fatalf("Launch: %v", err)
	}
	if params := fake.creates[0]; params.Timeout != 24*time.Hour || params.IdleTimeout != 0 {
		t.Errorf("defaults = %s/%s, want Modal's 24h cap and no idle timeout", params.Timeout, params.IdleTimeout)
	}

	p, fake, _ = harness(t)
	opts.Spec.Policy = spec.Policy{MaxLifetime: 25 * time.Hour}
	_, err := p.Launch(context.Background(), opts)
	if !strings.Contains(fmt.Sprint(err), "24h0m0s") || len(fake.calls) != 0 {
		t.Fatalf("Launch past the cap = %v after %v, want a refusal naming 24h0m0s before any Modal call", err, fake.calls)
	}
}

func TestGetRefusesMissingAndForeignSandboxes(t *testing.T) {
	p, fake, _ := harness(t)
	missingID, foreign := sandboxID(98), sandboxID(97)
	fake.tagsOf[foreign] = map[string]string{"sbx-app": "someone-else", "sbx-image": string(key)}
	for _, id := range []string{missingID, foreign} {
		_, err := p.Get(context.Background(), id)
		var missing *provider.NotFoundError
		if !errors.As(err, &missing) || missing.ID != id {
			t.Errorf("Get(%s) error = %v, want a *provider.NotFoundError", id, err)
		}
	}
	if err := p.Terminate(context.Background(), foreign); err != nil || len(fake.terminated) != 0 {
		t.Errorf("Terminate of a foreign sandbox = %v, terminated %v; want it left alone", err, fake.terminated)
	}
}

// invalidIDs is Modal's control plane answering every tags lookup the way it answers an id it cannot parse.
type invalidIDs struct {
	pb.ModalClientClient
}

func (invalidIDs) SandboxTagsGet(context.Context, *pb.SandboxTagsGetRequest, ...grpc.CallOption) (*pb.SandboxTagsGetResponse, error) {
	return nil, status.Error(codes.InvalidArgument, "Invalid Sandbox ID")
}

func (invalidIDs) SandboxTagsGetV2(context.Context, *pb.SandboxTagsGetRequest, ...grpc.CallOption) (*pb.SandboxTagsGetResponse, error) {
	return nil, status.Error(codes.InvalidArgument, "Invalid Sandbox ID")
}

func TestAnIdModalCannotParseIsMissing(t *testing.T) {
	client, err := sdk.NewClientWithOptions(&sdk.ClientParams{TokenID: "ak-test", TokenSecret: "as-test", ControlPlaneClient: invalidIDs{}})
	if err != nil {
		t.Fatal(err)
	}
	p := &Provider{cfg: Config{App: "sbx-theia"}, api: &modalSDK{client: client, name: "sbx-theia"}}
	for _, id := range []string{"0a1b2c", sandboxID(1)} {
		if _, err := p.Get(context.Background(), id); !isNotFound(err) {
			t.Errorf("Get(%s) = %v, want a *provider.NotFoundError", id, err)
		}
		if err := p.Terminate(context.Background(), id); err != nil {
			t.Errorf("Terminate(%s) = %v, want a missing sandbox left as it is", id, err)
		}
		if _, err := p.Route(context.Background(), id, 8883); !isNotFound(err) {
			t.Errorf("Route(%s) = %v, want a *provider.NotFoundError", id, err)
		}
	}
}

//----//
// TESTS FOR Suspend and Resume (refused: no memory snapshot)
//----//

func TestSuspendAndResumeRefuseBeforeAnyModalCall(t *testing.T) {
	p, fake, _ := harness(t)
	for op, call := range map[string]func(context.Context, string) error{"suspend": p.Suspend, "resume": p.Resume} {
		err := call(context.Background(), sandboxID(1))
		got := providerError(t, err)
		if got.Op != op || !strings.Contains(got.Message, "memory snapshot") {
			t.Errorf("%s = %+v, want a refusal that names the missing memory snapshot", op, got)
		}
	}
	if len(fake.calls) != 0 {
		t.Fatalf("Modal calls = %v, want none", fake.calls)
	}
}

//----//
// TESTS FOR Launch (refusals, Modal's errors and cleanup)
//----//

func TestLaunchRefusesWrongSecretsAndArchBeforeAnyModalCall(t *testing.T) {
	p, fake, _ := harness(t)
	opts := theiaOptions(t)
	delete(opts.Secrets, "WORKOS_CLIENT_ID")
	if _, err := p.Launch(context.Background(), opts); err == nil {
		t.Errorf("Launch with a missing secret succeeded")
	}
	opts = theiaOptions(t)
	opts.Arch = "arm64"
	if _, err := p.Launch(context.Background(), opts); !strings.Contains(fmt.Sprint(err), "arm64") {
		t.Errorf("Launch on arm64 = %v, want a refusal naming arm64", err)
	}
	if len(fake.calls) != 0 {
		t.Fatalf("Modal calls = %v, want none", fake.calls)
	}
}

func TestLaunchOfAnUnpublishedKeyNamesTheKey(t *testing.T) {
	p, fake, _ := harness(t)
	opts := theiaOptions(t)
	opts.Image = otherKey
	_, err := p.Launch(context.Background(), opts)
	if !strings.Contains(fmt.Sprint(err), string(otherKey)) || len(fake.creates) != 0 {
		t.Fatalf("Launch = %v with %d creates, want an error naming the unpublished key and no sandbox", err, len(fake.creates))
	}
}

func TestModalErrorsKeepModalsCodeAndMessage(t *testing.T) {
	p, fake, _ := harness(t)
	reason := "Sandbox concurrency limit of 100 reached for this workspace."
	fake.createErr = status.Error(codes.ResourceExhausted, reason)
	_, err := p.Launch(context.Background(), theiaOptions(t))
	got := providerError(t, err)
	if got.Code != "ResourceExhausted" || got.Message != reason || !strings.Contains(err.Error(), reason) {
		t.Fatalf("error = %+v (%v), want Modal's code and reason", got, err)
	}
	if status.Code(errors.Unwrap(err)) != codes.ResourceExhausted {
		t.Errorf("error does not keep Modal's cause")
	}

	fake.createErr = sdk.InvalidError{Exception: "Invalid Sandbox name."}
	got = providerError(t, func() error { _, err := p.Launch(context.Background(), theiaOptions(t)); return err }())
	var invalid sdk.InvalidError
	if got.Code != "InvalidError" || got.Message != "Invalid Sandbox name." || !errors.As(got, &invalid) {
		t.Fatalf("error = %+v, want the SDK's InvalidError as code, message and cause", got)
	}
}

func TestLaunchTerminatesASandboxThatNeverGetsReady(t *testing.T) {
	p, fake, agent := harness(t)
	agent.ready.Store(false)
	p.ready = 50 * time.Millisecond
	if _, err := p.Launch(context.Background(), theiaOptions(t)); err == nil {
		t.Fatal("Launch succeeded with an agent that is never ready")
	}
	if !reflect.DeepEqual(fake.terminated, []string{sandboxID(1)}) {
		t.Fatalf("terminated = %v, want the launched sandbox", fake.terminated)
	}

	p, fake, agent = harness(t)
	agent.ready.Store(false)
	ctx, cancel := context.WithCancel(context.Background())
	fake.onCreate = func(string) {
		go func() { time.Sleep(20 * time.Millisecond); cancel() }()
	}
	_, err := p.Launch(ctx, theiaOptions(t))
	if !errors.Is(err, context.Canceled) || len(fake.terminated) != 1 {
		t.Fatalf("cancelled Launch = %v, terminated %v; want context.Canceled and the sandbox terminated", err, fake.terminated)
	}

	p, fake, agent = harness(t)
	agent.ready.Store(false)
	fake.onCreate = func(id string) { fake.exit(id, 1) }
	_, err = p.Launch(context.Background(), theiaOptions(t))
	if !strings.Contains(fmt.Sprint(err), "exited with code 1") || len(fake.terminated) != 0 {
		t.Fatalf("Launch of a sandbox that exits = %v, terminated %v; want its exit code and no terminate of an ended sandbox", err, fake.terminated)
	}
}

//----//
// TESTS FOR recreate-on-expiry (provider.Recreate over modal)
//----//

func TestRecreateNearTheCapRelaunchesTheSameImageKey(t *testing.T) {
	p, fake, _ := harness(t)
	ctx := context.Background()
	old, err := p.Launch(ctx, theiaOptions(t))
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	current, err := p.Get(ctx, old.ID)
	if err != nil || current.Expires.IsZero() {
		t.Fatalf("Get = %+v, %v; want the expiry Modal will end it at", current, err)
	}
	opts := theiaOptions(t)
	opts.Image = otherKey
	fresh, err := provider.Recreate(ctx, p, *current, opts)
	if err != nil {
		t.Fatalf("Recreate: %v", err)
	}
	if fresh.Image != key || fresh.ID == old.ID || fake.createdOn[1] != "sbx-theia-amd64:"+string(key) {
		t.Fatalf("Recreate = %+v on %s, want a new sandbox on %s", fresh, fake.createdOn[1], key)
	}
	if !reflect.DeepEqual(fake.terminated, []string{old.ID}) {
		t.Fatalf("terminated = %v, want the old sandbox", fake.terminated)
	}
}

//----//
// TESTS FOR Publish (a named Modal image per key)
//----//

func TestPublishIsACacheHitForAPublishedKey(t *testing.T) {
	p, fake, _ := harness(t)
	if err := p.Publish(context.Background(), key, "amd64"); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if len(fake.publishes) != 0 {
		t.Fatalf("publishes = %v, want none for a published key", fake.publishes)
	}
}

func TestPublishBuildsTheBuildersImageUnderTheKey(t *testing.T) {
	p, fake, _ := harness(t)
	if err := p.Publish(context.Background(), otherKey, "amd64"); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	want := []string{p.cfg.Repo + ":" + string(otherKey) + "-amd64 sbx-registry true sbx-theia-amd64:" + string(otherKey)}
	if !reflect.DeepEqual(fake.publishes, want) {
		t.Fatalf("publishes = %q, want %q", fake.publishes, want)
	}

	p, fake, _ = harness(t)
	p.cfg.Repo, p.cfg.RegistrySecret = "ghcr.io/theia-vision-inc/sbx-theia", ""
	if err := p.Publish(context.Background(), otherKey, "amd64"); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if want := "ghcr.io/theia-vision-inc/sbx-theia:" + string(otherKey) + "-amd64  false sbx-theia-amd64:" + string(otherKey); fake.publishes[0] != want {
		t.Fatalf("publish = %q, want %q", fake.publishes[0], want)
	}
}

func TestPublishRefusesBeforeAnyModalCall(t *testing.T) {
	p, fake, _ := harness(t)
	if err := p.Publish(context.Background(), key, "arm64"); !strings.Contains(fmt.Sprint(err), "arm64") {
		t.Errorf("Publish on arm64 = %v, want a refusal naming arm64", err)
	}
	p.cfg.Repo = ""
	if err := p.Publish(context.Background(), key, "amd64"); err == nil {
		t.Errorf("Publish without a repository succeeded")
	}
	if len(fake.calls) != 0 {
		t.Fatalf("Modal calls = %v, want none", fake.calls)
	}
}

//----//
// TESTS FOR New (the config it refuses)
//----//

func TestNewRefusesAnIncompleteConfig(t *testing.T) {
	good := Config{App: "sbx-theia", Domain: "sbx.example.com"}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("MODAL_TOKEN_ID", "ak-test")
	t.Setenv("MODAL_TOKEN_SECRET", "as-test")
	if p, err := New(good); err != nil || fmt.Sprint(p.cfg.Agent) != "[/usr/local/bin/sbx-agent /sbx/sbx.toml]" {
		t.Errorf("New without Agent = %v; want the image's own guest command", err)
	}
	for name, mutate := range map[string]func(*Config){
		"app":    func(c *Config) { c.App = "" },
		"domain": func(c *Config) { c.Domain = "" },
	} {
		cfg := good
		mutate(&cfg)
		if _, err := New(cfg); err == nil {
			t.Errorf("New with a bad %s succeeded", name)
		}
	}
}
