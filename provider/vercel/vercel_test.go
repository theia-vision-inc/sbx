package vercel

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/crane"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/types"
	"github.com/theia-vision-inc/sbx/build"
	"github.com/theia-vision-inc/sbx/provider"
	"github.com/theia-vision-inc/sbx/spec"
)

const (
	key      build.ImageKey = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	otherKey build.ImageKey = "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
	apiToken                = "vercel-token"
	team                    = "team_theia"
	project                 = "prj_sandbox"
	prepared                = "sbx-prepared-0123456789abcdef"
)

var start = time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)

// fakeSandbox is one named sandbox the fake Vercel API keeps.
type fakeSandbox struct {
	Name    string
	Status  string
	Session string
	Tags    map[string]string
	Env     map[string]string
	Reason  string
	Started time.Time
	Timeout time.Duration
	Saved   time.Duration
}

// fakeSnapshot is one filesystem snapshot the fake Vercel API keeps, newest last.
type fakeSnapshot struct {
	ID      string
	Sandbox string
	Status  string
	Method  string
}

// fakeVercel speaks the Sandbox REST shapes @vercel/sandbox calls, keeping sandboxes in memory and recording calls.
type fakeVercel struct {
	mu             sync.Mutex
	agent          *fakeAgent
	agentURL       string
	sandboxes      map[string]*fakeSandbox
	order          []string
	sessions       int
	calls          []string
	creates        []map[string]any
	commands       []map[string]any
	deleted        []string
	createErrs     []int
	dropCreate     bool
	failOnCmd      string
	stallPrepared  bool
	rejectSnapshot bool
	refuseExtend   bool
	holdExtend     chan struct{}
	extendsHeld    int
	snapshots      []fakeSnapshot
	snapshotsTaken []map[string]any
	clock          time.Time
	realTime       bool
	extends        []time.Duration
}

func (f *fakeVercel) at() time.Time {
	if f.realTime {
		return time.Now()
	}
	return f.clock
}

func (f *fakeVercel) now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.at()
}

func (f *fakeVercel) advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.clock = f.clock.Add(d)
}

func (f *fakeVercel) extended() []time.Duration {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]time.Duration(nil), f.extends...)
}

func (f *fakeVercel) answer(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func vercelError(code, message string) map[string]any {
	return map[string]any{"error": map[string]string{"code": code, "message": message}}
}

func (f *fakeVercel) newSession(s *fakeSandbox) {
	f.sessions++
	s.Session = fmt.Sprintf("sbx_session%02d", f.sessions)
	s.Status = "running"
	s.Reason = ""
	s.Started = f.at()
	s.Timeout = s.Saved
}

func (f *fakeVercel) view(s *fakeSandbox) map[string]any {
	sandbox := map[string]any{"name": s.Name, "status": s.Status, "currentSessionId": s.Session, "persistent": true, "tags": s.Tags, "createdAt": 1, "updatedAt": 1}
	session := map[string]any{"id": s.Session, "status": s.Status, "startedAt": s.Started.UnixMilli(), "timeout": s.Timeout.Milliseconds()}
	routes := []map[string]any{}
	if s.Status == "running" {
		sandbox["expiresAt"] = s.Started.Add(s.Timeout).UnixMilli()
		routes = append(routes, map[string]any{"port": 19080, "subdomain": "sb-" + s.Name, "url": f.agentURL})
	}
	if s.Reason != "" {
		session["stopReason"] = s.Reason
	}
	return map[string]any{"sandbox": sandbox, "session": session, "routes": routes}
}

func (f *fakeVercel) bySession(id string) *fakeSandbox {
	for _, s := range f.sandboxes {
		if s.Session == id {
			return s
		}
	}
	return nil
}

func (f *fakeVercel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	stall := f.stallPrepared && r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v2/sandboxes/"+prepared+"-")
	f.mu.Unlock()
	if stall {
		<-r.Context().Done()
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	path := r.URL.Path
	f.calls = append(f.calls, r.Method+" "+path)
	if r.Header.Get("Authorization") != "Bearer "+apiToken || r.URL.Query().Get("teamId") != team {
		f.answer(w, http.StatusForbidden, vercelError("forbidden", "Not authorized."))
		return
	}
	var body map[string]any
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&body)
	}
	switch {
	case r.Method == http.MethodPost && path == "/v3/sandboxes":
		f.creates = append(f.creates, body)
		if ms, set := body["snapshotExpiration"].(float64); set && ms != 0 && (ms < float64((24*time.Hour).Milliseconds()) || ms > float64((10*365*24*time.Hour).Milliseconds())) {
			f.answer(w, http.StatusBadRequest, vercelError("bad_request", "snapshotExpiration must be 0 or between 1 day and 10 years."))
			return
		}
		if len(f.createErrs) > 0 {
			status := f.createErrs[0]
			f.createErrs = f.createErrs[1:]
			if status == http.StatusTooManyRequests {
				f.answer(w, status, vercelError("concurrency_limit", "You have reached the concurrent sandboxes limit of 10 for your plan."))
			} else {
				f.answer(w, status, vercelError("image_not_ready", "The image is still being prepared."))
			}
			return
		}
		if _, taken := f.sandboxes[body["name"].(string)]; taken {
			f.answer(w, http.StatusConflict, vercelError("sandbox_exists", "A sandbox with this name already exists."))
			return
		}
		timeout, _ := body["timeout"].(float64)
		s := &fakeSandbox{Name: body["name"].(string), Tags: map[string]string{}, Env: map[string]string{}, Saved: time.Duration(timeout) * time.Millisecond}
		tags, _ := body["tags"].(map[string]any)
		for k, v := range tags {
			s.Tags[k] = v.(string)
		}
		env, _ := body["env"].(map[string]any)
		for k, v := range env {
			s.Env[k] = v.(string)
		}
		f.newSession(s)
		f.sandboxes[s.Name] = s
		f.order = append(f.order, s.Name)
		if f.dropCreate {
			panic(http.ErrAbortHandler)
		}
		f.answer(w, http.StatusOK, f.view(s))
	case r.Method == http.MethodPost && strings.HasPrefix(path, "/v3/sandboxes/sessions/") && strings.HasSuffix(path, "/snapshot"):
		s := f.bySession(strings.TrimSuffix(strings.TrimPrefix(path, "/v3/sandboxes/sessions/"), "/snapshot"))
		if s == nil || s.Status != "running" {
			f.answer(w, http.StatusGone, vercelError("sandbox_stopped", "The session is not running."))
			return
		}
		if f.rejectSnapshot {
			f.answer(w, http.StatusBadRequest, vercelError("snapshot_failed", "The snapshot could not be taken."))
			return
		}
		f.snapshotsTaken = append(f.snapshotsTaken, body)
		id := fmt.Sprintf("snap_%02d", len(f.snapshotsTaken))
		f.snapshots = append(f.snapshots, fakeSnapshot{ID: id, Sandbox: s.Name, Status: "created", Method: "manual"})
		s.Status, s.Reason = "stopped", "snapshot"
		f.answer(w, http.StatusOK, map[string]any{"snapshot": map[string]any{"id": id, "status": "created"}, "session": map[string]any{"id": s.Session, "status": "snapshotting"}})
	case r.Method == http.MethodGet && path == "/v2/sandboxes/snapshots":
		q := r.URL.Query()
		if q.Get("project") != project || q.Get("name") == "" || q.Get("sortOrder") != "desc" {
			f.answer(w, http.StatusBadRequest, vercelError("bad_request", "Unexpected snapshot listing "+r.URL.RawQuery))
			return
		}
		listed := []any{}
		for i := len(f.snapshots) - 1; i >= 0; i-- {
			if snap := f.snapshots[i]; snap.Sandbox == q.Get("name") {
				listed = append(listed, map[string]any{"id": snap.ID, "status": snap.Status, "creationMethod": snap.Method, "sourceSessionId": "sbx_old"})
			}
		}
		f.answer(w, http.StatusOK, map[string]any{"snapshots": listed, "pagination": map[string]any{"count": len(listed), "next": nil}})
	case r.Method == http.MethodGet && path == "/v2/sandboxes":
		if r.URL.Query().Get("project") != project || r.URL.Query().Get("tags") != "sbx-repository:theia" {
			f.answer(w, http.StatusBadRequest, vercelError("bad_request", "Unexpected listing "+r.URL.RawQuery))
			return
		}
		i, _ := strconv.Atoi(r.URL.Query().Get("cursor"))
		page := map[string]any{"sandboxes": []any{}, "pagination": map[string]any{"count": 0, "next": nil}}
		var listed []string
		for _, name := range f.order {
			if s, ok := f.sandboxes[name]; ok && s.Tags["sbx-repository"] == "theia" {
				listed = append(listed, name)
			}
		}
		if i < len(listed) {
			page["sandboxes"] = []any{f.view(f.sandboxes[listed[i]])["sandbox"]}
			page["pagination"] = map[string]any{"count": 1, "next": nil}
			if i+1 < len(listed) {
				page["pagination"] = map[string]any{"count": 1, "next": strconv.Itoa(i + 1)}
			}
		}
		f.answer(w, http.StatusOK, page)
	case strings.HasPrefix(path, "/v2/sandboxes/sessions/"):
		rest := strings.TrimPrefix(path, "/v2/sandboxes/sessions/")
		sid, action, _ := strings.Cut(rest, "/")
		s := f.bySession(sid)
		if s == nil || s.Status != "running" {
			f.answer(w, http.StatusGone, vercelError("sandbox_stopped", "The session is not running."))
			return
		}
		switch action {
		case "stop":
			s.Status = "stopped"
			s.Reason = "requested"
			f.answer(w, http.StatusOK, map[string]any{"session": map[string]any{"id": sid, "status": "stopped"}})
		case "extend-timeout":
			if f.refuseExtend {
				f.answer(w, http.StatusForbidden, vercelError("forbidden", "Not allowed to extend this session."))
				return
			}
			if f.holdExtend != nil {
				f.extendsHeld++
				f.mu.Unlock()
				<-f.holdExtend
				f.mu.Lock()
			}
			duration, _ := body["duration"].(float64)
			f.extends = append(f.extends, time.Duration(duration)*time.Millisecond)
			s.Timeout += time.Duration(duration) * time.Millisecond
			f.answer(w, http.StatusOK, map[string]any{"session": f.view(s)["session"]})
		case "cmd":
			f.commands = append(f.commands, body)
			if f.failOnCmd != "" {
				s.Status, s.Reason = "stopped", f.failOnCmd
			} else {
				f.agent.start(s.Env["SBX_LAUNCH"], s.Env["SBX_AGENT_TOKEN"])
			}
			f.answer(w, http.StatusOK, map[string]any{"command": map[string]any{"id": "cmd_1", "name": body["command"], "args": body["args"], "cwd": "/", "sessionId": sid, "exitCode": nil, "startedAt": 1}})
		default:
			f.answer(w, http.StatusNotFound, vercelError("not_found", "No such route."))
		}
	case strings.HasPrefix(path, "/v2/sandboxes/"):
		name := strings.TrimPrefix(path, "/v2/sandboxes/")
		s, ok := f.sandboxes[name]
		if !ok || r.URL.Query().Get("projectId") != project {
			f.answer(w, http.StatusNotFound, vercelError("not_found", "Sandbox not found."))
			return
		}
		switch r.Method {
		case http.MethodGet:
			view := f.view(s)
			view["resumed"] = false
			if r.URL.Query().Get("resume") == "true" && s.Status == "stopped" {
				f.newSession(s)
				view = f.view(s)
				view["resumed"] = true
			}
			f.answer(w, http.StatusOK, view)
		case http.MethodDelete:
			if r.URL.Query().Get("deleteOrphanSnapshots") != "true" {
				f.answer(w, http.StatusBadRequest, vercelError("bad_request", "Expected deleteOrphanSnapshots."))
				return
			}
			delete(f.sandboxes, name)
			f.deleted = append(f.deleted, name)
			f.answer(w, http.StatusOK, map[string]any{"sandbox": f.view(s)["sandbox"]})
		}
	default:
		f.answer(w, http.StatusNotFound, vercelError("not_found", "No such route."))
	}
}

// unprepare leaves the image key with no prepare sandbox and no snapshot.
func (f *fakeVercel) unprepare() {
	f.snapshots = nil
	delete(f.sandboxes, prepared)
}

func (f *fakeVercel) apiCalls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

// fakeAgent serves the guest agent API, prepared once started with SBX_AGENT_TOKEN set and ready only once a start delivered a launch config.
type fakeAgent struct {
	mu         sync.Mutex
	never      bool
	unprepared bool
	seedError  string
	loadError  string
	prepFails  int
	prepares   int
	prepToken  string
	prepAuths  []string
	launches   []provider.LaunchConfig
	execs      []map[string]any
	deploys    []string
	paths      []string
	hold       chan struct{}
}

func (a *fakeAgent) start(raw, token string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if token != "" {
		a.prepares++
		a.prepToken = token
		return
	}
	var launch provider.LaunchConfig
	if err := json.Unmarshal([]byte(raw), &launch); err == nil {
		a.launches = append(a.launches, launch)
	}
}

func (a *fakeAgent) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.paths = append(a.paths, r.URL.Path)
	if len(a.launches) == 0 && a.prepares > 0 && r.URL.Path == "/healthz" {
		a.prepAuths = append(a.prepAuths, r.Header.Get("X-Sbx-Agent-Token"))
		if a.prepToken == "" || r.Header.Get("X-Sbx-Agent-Token") != a.prepToken {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if a.prepFails > 0 {
			a.prepFails--
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ready": false, "prepared": !a.unprepared && a.seedError == "" && a.loadError == "", "seed_error": a.seedError, "load_error": a.loadError})
		return
	}
	if len(a.launches) == 0 {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	if r.Header.Get("X-Sbx-Agent-Token") != a.launches[len(a.launches)-1].AgentToken {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	enc := json.NewEncoder(w)
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/healthz":
		_ = enc.Encode(map[string]bool{"ready": !a.never})
	case r.Method == http.MethodPost && r.URL.Path == "/exec":
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		a.execs = append(a.execs, body)
		if hold := a.hold; hold != nil {
			a.mu.Unlock()
			<-hold
			a.mu.Lock()
		}
		_ = enc.Encode(map[string]string{"stdout": "hello "})
		_ = enc.Encode(map[string]string{"stderr": "warn\n"})
		_ = enc.Encode(map[string]string{"stdout": "world\n"})
		_ = enc.Encode(map[string]int{"exit": 3})
	case r.Method == http.MethodPost && r.URL.Path == "/deploy":
		body, _ := io.ReadAll(r.Body)
		a.deploys = append(a.deploys, r.Header.Get("X-Sbx-Revision")+" "+string(body))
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

func (a *fakeAgent) lastLaunch() provider.LaunchConfig {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.launches[len(a.launches)-1]
}

func harness(t *testing.T) (*Provider, *fakeVercel, *fakeAgent) {
	t.Helper()
	agent := &fakeAgent{}
	agentServer := httptest.NewServer(agent)
	t.Cleanup(agentServer.Close)
	fake := &fakeVercel{
		agent:     agent,
		agentURL:  agentServer.URL,
		sandboxes: map[string]*fakeSandbox{prepared: {Name: prepared, Status: "stopped", Tags: map[string]string{"sbx-repository": "theia", "sbx-key": string(key)}}},
		order:     []string{prepared},
		snapshots: []fakeSnapshot{{ID: "snap_ready", Sandbox: prepared, Status: "created", Method: "manual"}},
		clock:     start,
	}
	api := httptest.NewServer(fake)
	t.Cleanup(api.Close)
	p := &Provider{
		cfg: Config{
			Domain: "sbx.example.com",
			Repo:   "registry.example.com/theia/sandbox",
			VCR:    "vcr.vercel.com/theia-team/sandbox/theia",
			Arch:   "amd64",
			Agent:  []string{"/usr/local/bin/sbx-agent", "/opt/theia/sbx.toml"},
			VCPUs:  4,
		},
		token:          apiToken,
		team:           team,
		project:        project,
		api:            api.URL,
		poll:           time.Millisecond,
		ready:          2 * time.Second,
		prepareTimeout: 2 * time.Second,
		chunk:          uploadChunk,
		chunkRetry:     time.Millisecond,
		now:            fake.now,
		extensions:     map[string]*extension{},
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

// logs sends the default slog logger's JSON records to a buffer until the test ends.
func logs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

func providerError(t *testing.T, err error) *provider.Error {
	t.Helper()
	var got *provider.Error
	if !errors.As(err, &got) {
		t.Fatalf("error = %v (%T), want a *provider.Error", err, err)
	}
	return got
}

//----//
// TESTS FOR Capabilities (what vercel declares)
//----//

func TestCapabilitiesDeclareColdBootsAndNoRawTCP(t *testing.T) {
	p, _, _ := harness(t)
	want := provider.Capabilities{
		Isolation:      provider.IsolationVM,
		Hosting:        provider.HostingHosted,
		MemorySnapshot: false,
		AutoResume:     false,
		MaxLifetime:    0,
		RawTCP:         false,
		Archs:          []string{"amd64"},
		MemoryQuota:    "Vercel plan limits: concurrent sandboxes (10 on Hobby, 10,000 on Pro) and 2 GB per vCPU, at most 8 vCPUs on Pro",
	}
	if got := p.Capabilities(); !reflect.DeepEqual(got, want) {
		t.Fatalf("Capabilities = %+v, want %+v", got, want)
	}
}

//----//
// TESTS FOR Arch (the one architecture the provider is set to)
//----//

func TestAnArm64ProviderPublishesLaunchesAndReportsArm64InIAD1(t *testing.T) {
	p, fake, _ := harness(t)
	p.cfg.Arch = "arm64"
	src, _ := registries(t, p)
	fake.unprepare()
	ctx := context.Background()
	if got := p.Capabilities().Archs; !slices.Equal(got, []string{"arm64"}) {
		t.Errorf("Archs = %v, want arm64 only", got)
	}
	if err := p.Publish(ctx, key, "arm64"); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	dst := p.cfg.VCR + ":" + string(key) + "-arm64"
	want, err := crane.Digest(src)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := crane.Digest(dst, crane.WithAuth(&authn.Basic{Username: team, Password: apiToken})); err != nil || got != want {
		t.Errorf("VCR digest of %s = %s, %v; want %s", dst, got, err, want)
	}
	opts := theiaOptions(t)
	opts.Arch = "arm64"
	launched, err := p.Launch(ctx, opts)
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	if len(fake.creates) != 2 || fake.creates[0]["image"] != dst || fake.creates[1]["source"] == nil {
		t.Fatalf("creates = %v, want the prepare from %s then the launch from its snapshot", fake.creates, dst)
	}
	for _, create := range fake.creates {
		if create["region"] != "iad1" {
			t.Errorf("create of %v has region %v, want iad1", create["name"], create["region"])
		}
		if architecture, set := create["architecture"]; set {
			t.Errorf("create of %v has architecture %v, want none, which Vercel refuses beside a snapshot", create["name"], architecture)
		}
	}
	got, err := p.Get(ctx, launched.ID)
	if err != nil || launched.Arch != "arm64" || got.Arch != "arm64" {
		t.Errorf("Launch = %+v, Get = %+v, %v; want arm64 from both", launched, got, err)
	}
	listed, err := p.List(ctx)
	if err != nil || len(listed) != 2 || slices.ContainsFunc(listed, func(s provider.Sandbox) bool { return s.Arch != "arm64" }) {
		t.Errorf("List = %+v, %v; want the prepare and the launched sandbox on arm64", listed, err)
	}
}

func TestAnAmd64ProviderSendsNoRegion(t *testing.T) {
	p, fake, _ := harness(t)
	fake.snapshots = nil
	if _, err := p.Launch(context.Background(), theiaOptions(t)); err != nil {
		t.Fatalf("Launch: %v", err)
	}
	if len(fake.creates) != 2 {
		t.Fatalf("creates = %v, want the prepare then the launch", fake.creates)
	}
	for _, create := range fake.creates {
		if region, set := create["region"]; set {
			t.Errorf("create of %v has region %v, want none", create["name"], region)
		}
	}
}

func TestAnArm64ProviderRefusesAmd64BeforeAnyCall(t *testing.T) {
	p, fake, _ := harness(t)
	p.cfg.Arch = "arm64"
	_, vcr := registries(t, p)
	err := p.Publish(context.Background(), key, "amd64")
	if got := providerError(t, err); !strings.Contains(got.Error(), "runs arm64 only, not amd64") || len(vcr.auths) != 0 {
		t.Errorf("Publish amd64 = %v after %d VCR requests, want a refusal before any registry call", err, len(vcr.auths))
	}
	_, err = p.Launch(context.Background(), theiaOptions(t))
	if got := providerError(t, err); !strings.Contains(got.Error(), "runs arm64 only, not amd64") {
		t.Errorf("Launch on amd64 = %v, want a refusal", err)
	}
	if calls := fake.apiCalls(); len(calls) != 0 {
		t.Errorf("API calls = %v, want none", calls)
	}
}

//----//
// TESTS FOR the Provider interface (the Acceptance cases end to end against fakes)
//----//

func TestTheiaCasesThroughTheInterface(t *testing.T) {
	p, fake, agent := harness(t)
	var sbx provider.Provider = p
	ctx := context.Background()

	launched, err := sbx.Launch(ctx, theiaOptions(t))
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	id := launched.ID
	if !strings.HasPrefix(id, "sbx-") || len(id) != 20 || strings.ToLower(id) != id {
		t.Fatalf("sandbox id = %q, want sbx- and 16 lowercase hex", id)
	}
	want := provider.Sandbox{ID: id, State: provider.StateRunning, Image: key, Arch: "amd64", Expires: start.Add(15*time.Minute + p.ready)}
	if *launched != want {
		t.Fatalf("Launch = %+v, want %+v", *launched, want)
	}

	create := fake.creates[0]
	if create["projectId"] != project || create["name"] != id {
		t.Errorf("create project/name = %v %v", create["projectId"], create["name"])
	}
	if fmt.Sprint(create["ports"]) != "[19080]" || create["persistent"] != true {
		t.Errorf("create ports/persistent = %v %v", create["ports"], create["persistent"])
	}
	if create["timeout"] != float64((15*time.Minute+p.ready).Milliseconds()) || create["snapshotExpiration"] != float64((24*time.Hour).Milliseconds()) {
		t.Errorf("create timeout/snapshotExpiration = %v %v, want the spec's 15m idle plus the ready wait and its 3h45m raised to Vercel's one-day floor, in ms", create["timeout"], create["snapshotExpiration"])
	}
	if fmt.Sprint(create["keepLastSnapshots"]) != "map[count:1]" || fmt.Sprint(create["resources"]) != "map[vcpus:4]" {
		t.Errorf("create keepLastSnapshots/resources = %v %v", create["keepLastSnapshots"], create["resources"])
	}
	launch := agent.lastLaunch()
	if launch.ID != id || launch.Domain != "sbx.example.com" || launch.Secrets["WORKOS_API_KEY"] != "sk_test_x" || launch.Env["THEIA_ENV"] != "sandbox" || len(launch.AgentToken) < 32 {
		t.Errorf("launch config = %+v", launch)
	}
	tags := create["tags"].(map[string]any)
	if tags["sbx-repository"] != "theia" || tags["sbx-key"] != string(key) || tags["sbx-agent-token"] != launch.AgentToken || tags["sbx-idle"] != "15m0s" || tags["sbx-lifetime"] != "8h0m0s" {
		t.Errorf("create tags = %v", tags)
	}
	command := fake.commands[0]
	args := fmt.Sprint(command["args"])
	if command["command"] != "/bin/sh" || command["sudo"] != nil || !strings.HasSuffix(args, "sh /usr/local/bin/sbx-agent /opt/theia/sbx.toml]") || !strings.Contains(args, "/run/sbx/launch.json") {
		t.Errorf("start command = %v %v sudo=%v; want no sudo, since the image runs as root and has no sudo binary", command["command"], command["args"], command["sudo"])
	}

	got, err := sbx.Get(ctx, id)
	if err != nil || *got != want {
		t.Fatalf("Get = %+v, %v; want %+v", got, err, want)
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
		t.Fatalf("Deploy: %v", err)
	}
	if fmt.Sprint(agent.deploys) != "[abc123 tarball]" || progress.String() != "Running the deploy command\n" {
		t.Errorf("Deploy sent %q and wrote progress %q", agent.deploys, progress.String())
	}

	route, err := provider.Resolver(sbx, theia(t), "sbx.example.com")(ctx, "iot-"+id+".sbx.example.com", 8883)
	if err != nil {
		t.Fatalf("Resolve iot: %v", err)
	}
	wsURL := "ws" + strings.TrimPrefix(fake.agentURL, "http") + "/tcp/8883"
	if route.Endpoint != wsURL || route.Header.Get("X-Sbx-Agent-Token") != launch.AgentToken {
		t.Errorf("Route = %+v, want %s with the agent token", route, wsURL)
	}

	second, err := sbx.Launch(ctx, theiaOptions(t))
	if err != nil {
		t.Fatalf("second Launch: %v", err)
	}
	fake.sandboxes["foreign"] = &fakeSandbox{Name: "foreign", Status: "running", Tags: map[string]string{"sbx-repository": "other"}}
	fake.order = append(fake.order, "foreign")
	list, err := sbx.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 3 || list[0].ID != prepared || list[0].State != provider.StateSuspended || list[1].ID != id || list[2].ID != second.ID || list[1].Image != key || list[1].State != provider.StateRunning {
		t.Fatalf("List = %+v, want the prepare sandbox, %s and %s", list, id, second.ID)
	}
	if err := sbx.Terminate(ctx, list[0].ID); err != nil {
		t.Fatalf("Terminate of the prepare sandbox: %v", err)
	}
	if list, err := sbx.List(ctx); err != nil || len(list) != 2 || list[0].ID != id {
		t.Fatalf("List after terminating the prepare sandbox = %+v, %v; want %s and %s", list, err, id, second.ID)
	}

	if err := sbx.Terminate(ctx, id); err != nil {
		t.Fatalf("Terminate: %v", err)
	}
	if err := sbx.Terminate(ctx, id); err != nil {
		t.Fatalf("second Terminate: %v", err)
	}
	if fmt.Sprint(fake.deleted) != fmt.Sprintf("[%s %s]", prepared, id) {
		t.Fatalf("deleted = %v, want the prepare sandbox and %s once", fake.deleted, id)
	}
	var missing *provider.NotFoundError
	if _, err := sbx.Get(ctx, id); !errors.As(err, &missing) || missing.ID != id {
		t.Fatalf("Get after Terminate = %v, want a *provider.NotFoundError", err)
	}
}

func TestSuspendKeepsTheFilesystemAndResumeColdBootsTheAgent(t *testing.T) {
	p, fake, agent := harness(t)
	ctx := context.Background()
	launched, err := p.Launch(ctx, theiaOptions(t))
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	if err := p.Suspend(ctx, launched.ID); err != nil {
		t.Fatalf("Suspend: %v", err)
	}
	got, err := p.Get(ctx, launched.ID)
	if err != nil || got.State != provider.StateSuspended || !got.Expires.IsZero() {
		t.Fatalf("Get after Suspend = %+v, %v; want suspended with no expiry", got, err)
	}
	if err := p.Suspend(ctx, launched.ID); err != nil {
		t.Fatalf("second Suspend: %v", err)
	}
	_, err = p.Exec(ctx, launched.ID, []string{"true"}, nil, io.Discard, io.Discard)
	if got := providerError(t, err); !strings.Contains(got.Error(), "suspended") {
		t.Fatalf("Exec on a suspended sandbox = %v, want a refusal naming the state", err)
	}
	if _, err := p.Route(ctx, launched.ID, 8883); err == nil {
		t.Fatalf("Route to a suspended sandbox succeeded")
	}

	if err := p.Resume(ctx, launched.ID); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if len(fake.commands) != 2 || len(agent.launches) != 2 || !reflect.DeepEqual(agent.launches[1], agent.launches[0]) {
		t.Fatalf("Resume started the agent %d times with %d launches, want a second start with the same launch config", len(fake.commands), len(agent.launches))
	}
	if got, _ := p.Get(ctx, launched.ID); got.State != provider.StateRunning {
		t.Fatalf("state after Resume = %q", got.State)
	}
	if err := p.Resume(ctx, launched.ID); err != nil || len(fake.commands) != 2 {
		t.Fatalf("Resume of a running sandbox = %v after %d agent starts, want no new start", err, len(fake.commands))
	}
}

func TestGetRefusesMissingAndForeignSandboxes(t *testing.T) {
	p, fake, _ := harness(t)
	fake.sandboxes["foreign"] = &fakeSandbox{Name: "foreign", Status: "running", Tags: map[string]string{"sbx-repository": "other"}}
	for _, id := range []string{"sbx-missing", "foreign"} {
		_, err := p.Get(context.Background(), id)
		var missing *provider.NotFoundError
		if !errors.As(err, &missing) || missing.ID != id {
			t.Errorf("Get(%s) error = %v, want a *provider.NotFoundError", id, err)
		}
	}
	if err := p.Terminate(context.Background(), "foreign"); err != nil || len(fake.deleted) != 0 {
		t.Errorf("Terminate of a foreign sandbox = %v, deleted %v; want it left alone", err, fake.deleted)
	}
}

//----//
// TESTS FOR the idle policy (a short session, extended on use)
//----//

func TestUseExtendsTheSessionToIdleFromNow(t *testing.T) {
	p, fake, _ := harness(t)
	ctx := context.Background()
	launched, err := p.Launch(ctx, theiaOptions(t))
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	fake.advance(10 * time.Minute)
	if _, err := p.Exec(ctx, launched.ID, []string{"true"}, nil, io.Discard, io.Discard); err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if got, err := p.Get(ctx, launched.ID); err != nil || !got.Expires.Equal(start.Add(25*time.Minute)) {
		t.Fatalf("Get after an exec 10m in = %+v, %v; want the session to end 15m after the exec", got, err)
	}
	route, err := p.Route(ctx, launched.ID, 8883)
	if err != nil || route.Refresh != 5*time.Minute || len(fake.extended()) != 1 {
		t.Fatalf("Route right after an extend = %+v, %v after %v extends; want a 5m refresh and no second extend", route, err, fake.extended())
	}
	fake.advance(5 * time.Minute)
	if _, err := p.Route(ctx, launched.ID, 8883); err != nil || len(fake.extended()) != 2 {
		t.Fatalf("Route a refresh later = %v after %v extends; want a second extend", err, fake.extended())
	}
	if got, _ := p.Get(ctx, launched.ID); !got.Expires.Equal(start.Add(30 * time.Minute)) {
		t.Fatalf("session end after the second extend = %s, want %s", got.Expires, start.Add(30*time.Minute))
	}
}

func TestARefreshArrivingEarlyStillExtends(t *testing.T) {
	p, fake, _ := harness(t)
	ctx := context.Background()
	launched, err := p.Launch(ctx, theiaOptions(t))
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	fake.advance(10 * time.Minute)
	if _, err := p.Route(ctx, launched.ID, 8883); err != nil || len(fake.extended()) != 1 {
		t.Fatalf("Route 10m in = %v after %v extends; want one extend", err, fake.extended())
	}
	fake.advance(2 * time.Minute)
	if _, err := p.Route(ctx, launched.ID, 8883); err != nil || len(fake.extended()) != 1 {
		t.Fatalf("Route under half a refresh later = %v after %v extends; want no second extend", err, fake.extended())
	}
	fake.advance(3*time.Minute - time.Second)
	if _, err := p.Route(ctx, launched.ID, 8883); err != nil || len(fake.extended()) != 2 {
		t.Fatalf("Route a second short of a refresh after the extend = %v after %v extends; want a second extend", err, fake.extended())
	}
}

func (f *fakeVercel) awaitHeldExtend(t *testing.T) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		f.mu.Lock()
		held := f.extendsHeld
		f.mu.Unlock()
		if held > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("no extend reached Vercel in 5s")
		}
	}
}

func TestSimultaneousLookupsExtendOnce(t *testing.T) {
	for _, tc := range []struct {
		name string
		at   time.Duration
	}{
		{"before the session's end", 10 * time.Minute},
		{"past the session's end", 16 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, fake, _ := harness(t)
			ctx := context.Background()
			launched, err := p.Launch(ctx, theiaOptions(t))
			if err != nil {
				t.Fatalf("Launch: %v", err)
			}
			fake.advance(tc.at)
			fake.mu.Lock()
			fake.holdExtend = make(chan struct{})
			fake.mu.Unlock()
			var wg sync.WaitGroup
			errs := make(chan error, 6)
			for range 6 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					_, err := p.Route(ctx, launched.ID, 8883)
					errs <- err
				}()
			}
			fake.awaitHeldExtend(t)
			time.Sleep(200 * time.Millisecond)
			close(fake.holdExtend)
			wg.Wait()
			close(errs)
			for err := range errs {
				if err != nil {
					t.Fatalf("Route: %v", err)
				}
			}
			if n := len(fake.extended()); n != 1 {
				t.Fatalf("6 simultaneous lookups sent %d extends; want 1", n)
			}
			if got, _ := p.Get(ctx, launched.ID); !got.Expires.Equal(start.Add(tc.at + 15*time.Minute)) {
				t.Fatalf("session end = %s, want %s", got.Expires, start.Add(tc.at+15*time.Minute))
			}
		})
	}
}

func TestALookupWaitingOnAnExtendGivesUpWithItsContext(t *testing.T) {
	p, fake, _ := harness(t)
	ctx := context.Background()
	launched, err := p.Launch(ctx, theiaOptions(t))
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	fake.advance(10 * time.Minute)
	fake.mu.Lock()
	fake.holdExtend = make(chan struct{})
	fake.mu.Unlock()
	held := make(chan error, 1)
	go func() {
		_, err := p.Route(ctx, launched.ID, 8883)
		held <- err
	}()
	fake.awaitHeldExtend(t)
	waiting, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	gaveUp := make(chan error, 1)
	go func() {
		_, err := p.Route(waiting, launched.ID, 8883)
		gaveUp <- err
	}()
	select {
	case err := <-gaveUp:
		var perr *provider.Error
		if !errors.As(err, &perr) || perr.Op != "route" || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Route whose context ended while waiting = %v; want a provider.Error for route with the context's error", err)
		}
	case <-time.After(2 * time.Second):
		close(fake.holdExtend)
		t.Fatal("Route whose context ended kept waiting on the held extend")
	}
	close(fake.holdExtend)
	if err := <-held; err != nil {
		t.Fatalf("held Route: %v", err)
	}
	if n := len(fake.extended()); n != 1 {
		t.Fatalf("sent %d extends; want 1", n)
	}
}

func TestAnExtendFromAnotherProcessIsNotAddedAgain(t *testing.T) {
	p, fake, _ := harness(t)
	ctx := context.Background()
	launched, err := p.Launch(ctx, theiaOptions(t))
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	fake.advance(10 * time.Minute)
	if _, err := p.Route(ctx, launched.ID, 8883); err != nil {
		t.Fatalf("Route 10m in: %v", err)
	}
	fake.mu.Lock()
	fake.sandboxes[launched.ID].Timeout += 5 * time.Minute
	fake.mu.Unlock()
	fake.advance(10 * time.Minute)
	if _, err := p.Route(ctx, launched.ID, 8883); err != nil {
		t.Fatalf("Route 20m in: %v", err)
	}
	if got, _ := p.Get(ctx, launched.ID); !got.Expires.Equal(start.Add(35*time.Minute)) || fake.extended()[1] != 5*time.Minute {
		t.Fatalf("session end = %s after extends %v; want a 5m extend to %s", got.Expires, fake.extended(), start.Add(35*time.Minute))
	}
}

func TestARefusedExtendFailsTheCallBeforeTheAgent(t *testing.T) {
	p, fake, agent := harness(t)
	ctx := context.Background()
	launched, err := p.Launch(ctx, theiaOptions(t))
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	fake.mu.Lock()
	fake.refuseExtend = true
	fake.mu.Unlock()
	fake.advance(10 * time.Minute)
	_, err = p.Exec(ctx, launched.ID, []string{"true"}, nil, io.Discard, io.Discard)
	var perr *provider.Error
	if !errors.As(err, &perr) || perr.Op != "exec" || perr.Code != "forbidden" {
		t.Fatalf("Exec with extend refused = %v; want a provider.Error for exec with Vercel's code", err)
	}
	agent.mu.Lock()
	execs := len(agent.execs)
	agent.mu.Unlock()
	if execs != 0 {
		t.Fatalf("agent saw %d execs after a refused extend; want none", execs)
	}
	fake.mu.Lock()
	fake.refuseExtend = false
	fake.mu.Unlock()
	if _, err := p.Exec(ctx, launched.ID, []string{"true"}, nil, io.Discard, io.Discard); err != nil {
		t.Fatalf("Exec once extends are allowed again: %v", err)
	}
	if got, _ := p.Get(ctx, launched.ID); !got.Expires.Equal(start.Add(25*time.Minute)) || len(fake.extended()) != 1 {
		t.Fatalf("session end = %s after extends %v; want one extend to %s", got.Expires, fake.extended(), start.Add(25*time.Minute))
	}
}

func TestExtendingStopsAtTheMaxLifetime(t *testing.T) {
	p, fake, _ := harness(t)
	ctx := context.Background()
	launched, err := p.Launch(ctx, theiaOptions(t))
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	fake.advance(7*time.Hour + 50*time.Minute)
	if _, err := p.Exec(ctx, launched.ID, []string{"true"}, nil, io.Discard, io.Discard); err != nil {
		t.Fatalf("Exec: %v", err)
	}
	fake.advance(5 * time.Minute)
	if _, err := p.Exec(ctx, launched.ID, []string{"true"}, nil, io.Discard, io.Discard); err != nil {
		t.Fatalf("second Exec: %v", err)
	}
	if got, _ := p.Get(ctx, launched.ID); !got.Expires.Equal(start.Add(8*time.Hour)) || len(fake.extended()) != 1 {
		t.Fatalf("session end = %s after %v extends; want the spec's 8h max_lifetime after one extend", got.Expires, fake.extended())
	}
}

func TestWithoutAnIdlePolicyUseNeverExtends(t *testing.T) {
	p, fake, _ := harness(t)
	ctx := context.Background()
	opts := theiaOptions(t)
	opts.Spec.Policy = spec.Policy{}
	launched, err := p.Launch(ctx, opts)
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	fake.advance(23 * time.Hour)
	if _, err := p.Exec(ctx, launched.ID, []string{"true"}, nil, io.Discard, io.Discard); err != nil {
		t.Fatalf("Exec: %v", err)
	}
	route, err := p.Route(ctx, launched.ID, 8883)
	if err != nil || route.Refresh != 0 || len(fake.extended()) != 0 {
		t.Fatalf("Route = %+v, %v after %v extends; want no refresh and no extend", route, err, fake.extended())
	}
}

func TestALongCallKeepsExtendingTheSessionUntilItReturns(t *testing.T) {
	p, fake, agent := harness(t)
	fake.realTime = true
	p.ready = 200 * time.Millisecond
	ctx := context.Background()
	opts := theiaOptions(t)
	opts.Spec.Policy.Idle = 300 * time.Millisecond
	launched, err := p.Launch(ctx, opts)
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	release := make(chan struct{})
	agent.mu.Lock()
	agent.hold = release
	agent.mu.Unlock()
	done := make(chan error, 1)
	go func() {
		_, err := p.Exec(ctx, launched.ID, []string{"sleep", "60"}, nil, io.Discard, io.Discard)
		done <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	for len(fake.extended()) < 3 {
		if time.Now().After(deadline) {
			close(release)
			t.Fatalf("a held exec extended the session %d times in 5s; want at least 3", len(fake.extended()))
		}
		time.Sleep(10 * time.Millisecond)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("Exec: %v", err)
	}
	after := len(fake.extended())
	time.Sleep(400 * time.Millisecond)
	if n := len(fake.extended()); n != after {
		t.Fatalf("extends went from %d to %d after the exec returned; want none", after, n)
	}
}

//----//
// TESTS FOR Launch (refusals, Vercel's errors and cleanup)
//----//

func TestLaunchRefusesAnArchitectureVercelCannotRunBeforeAnyAPICall(t *testing.T) {
	p, fake, _ := harness(t)
	opts := theiaOptions(t)
	opts.Arch = "arm64"
	_, err := p.Launch(context.Background(), opts)
	if got := providerError(t, err); !strings.Contains(got.Error(), "amd64") || len(fake.apiCalls()) != 0 {
		t.Fatalf("Launch on arm64 = %v after %v, want a refusal before any API call", err, fake.apiCalls())
	}
}

func TestLaunchRefusesALifetimePastTheSessionCap(t *testing.T) {
	p, fake, _ := harness(t)
	opts := theiaOptions(t)
	opts.Spec.Policy.MaxLifetime = 25 * time.Hour
	if _, err := p.Launch(context.Background(), opts); !strings.Contains(fmt.Sprint(err), "24h0m0s") {
		t.Errorf("Launch past the session cap = %v, want a refusal naming 24h0m0s", err)
	}
	if calls := fake.apiCalls(); len(calls) != 0 {
		t.Fatalf("API calls = %v, want none", calls)
	}
}

func TestLaunchDefaultsTheSessionAndSnapshotLifetimes(t *testing.T) {
	p, fake, _ := harness(t)
	opts := theiaOptions(t)
	opts.Spec.Policy = spec.Policy{}
	p.cfg.VCPUs = 0
	if _, err := p.Launch(context.Background(), opts); err != nil {
		t.Fatalf("Launch: %v", err)
	}
	create := fake.creates[0]
	if create["timeout"] != float64((24 * time.Hour).Milliseconds()) {
		t.Errorf("default timeout = %v, want 24h in ms", create["timeout"])
	}
	if expiration, ok := create["snapshotExpiration"]; ok {
		t.Errorf("create snapshotExpiration = %v, want it omitted for Vercel's 30-day default", expiration)
	}
	if _, ok := create["resources"]; ok {
		t.Errorf("create resources = %v, want Vercel's default", create["resources"])
	}
	tags := create["tags"].(map[string]any)
	if _, ok := tags["sbx-idle"]; ok {
		t.Errorf("create tags = %v, want no sbx-idle without an idle policy", tags)
	}
}

func TestLaunchCapsAnIdleSessionAtTheLifetime(t *testing.T) {
	for _, c := range []struct {
		name     string
		policy   spec.Policy
		timeout  time.Duration
		lifetime string
	}{
		{"idle without max_lifetime", spec.Policy{Idle: 30 * time.Minute}, 35 * time.Minute, "24h0m0s"},
		{"idle and the ready wait past max_lifetime", spec.Policy{Idle: 2 * time.Hour, MaxLifetime: 2 * time.Hour}, 2 * time.Hour, "2h0m0s"},
		{"idle and the ready wait past the default lifetime", spec.Policy{Idle: 24 * time.Hour}, 24 * time.Hour, "24h0m0s"},
	} {
		t.Run(c.name, func(t *testing.T) {
			p, fake, _ := harness(t)
			p.ready = 5 * time.Minute
			opts := theiaOptions(t)
			opts.Spec.Policy = c.policy
			if _, err := p.Launch(context.Background(), opts); err != nil {
				t.Fatalf("Launch: %v", err)
			}
			create := fake.creates[0]
			tags := create["tags"].(map[string]any)
			if create["timeout"] != float64(c.timeout.Milliseconds()) || tags["sbx-lifetime"] != c.lifetime {
				t.Errorf("create timeout/sbx-lifetime = %v %v, want %s in ms and %s", create["timeout"], tags["sbx-lifetime"], c.timeout, c.lifetime)
			}
		})
	}
}

func TestMalformedIdleTagsRefuseUse(t *testing.T) {
	p, fake, agent := harness(t)
	ctx := context.Background()
	launched, err := p.Launch(ctx, theiaOptions(t))
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	fake.mu.Lock()
	fake.sandboxes[launched.ID].Tags["sbx-lifetime"] = "forever"
	fake.mu.Unlock()
	_, err = p.Exec(ctx, launched.ID, []string{"true"}, nil, io.Discard, io.Discard)
	var perr *provider.Error
	if !errors.As(err, &perr) || perr.Op != "exec" || !strings.Contains(perr.Message, "forever") {
		t.Fatalf("Exec with a malformed sbx-lifetime tag = %v; want a provider.Error for exec naming the tag's value", err)
	}
	agent.mu.Lock()
	defer agent.mu.Unlock()
	if len(agent.execs) != 0 {
		t.Fatalf("agent saw %d execs with malformed tags; want none", len(agent.execs))
	}
}

func TestLaunchRaisesASuspendedTTLUnderVercelsOneDayFloor(t *testing.T) {
	for _, c := range []struct {
		ttl, want time.Duration
	}{
		{time.Minute, 24 * time.Hour},
		{24 * time.Hour, 24 * time.Hour},
		{72 * time.Hour, 72 * time.Hour},
	} {
		p, fake, _ := harness(t)
		opts := theiaOptions(t)
		opts.Spec.Policy = spec.Policy{SuspendedTTL: c.ttl}
		if _, err := p.Launch(context.Background(), opts); err != nil {
			t.Fatalf("Launch with suspended_ttl %s: %v", c.ttl, err)
		}
		if got := fake.creates[0]["snapshotExpiration"]; got != float64(c.want.Milliseconds()) {
			t.Errorf("suspended_ttl %s sent snapshotExpiration %v, want %s in ms", c.ttl, got, c.want)
		}
	}
}

func TestLaunchErrorKeepsVercelsCodeAndMessage(t *testing.T) {
	p, fake, _ := harness(t)
	fake.createErrs = []int{http.StatusTooManyRequests}
	_, err := p.Launch(context.Background(), theiaOptions(t))
	got := providerError(t, err)
	reason := "You have reached the concurrent sandboxes limit of 10 for your plan."
	if got.Provider != "vercel" || got.Op != "launch" || got.Code != "concurrency_limit" || got.Message != reason || !strings.Contains(err.Error(), reason) {
		t.Fatalf("error = %+v (%v), want Vercel's code and message", got, err)
	}
	var api *apiError
	if !errors.As(err, &api) || api.Status != http.StatusTooManyRequests {
		t.Errorf("error does not keep Vercel's status as its cause: %v", err)
	}
}

func TestLaunchWaitsForVCRToPrepareTheImage(t *testing.T) {
	out := logs(t)
	p, fake, _ := harness(t)
	fake.unprepare()
	fake.createErrs = []int{http.StatusBadRequest, http.StatusBadRequest}
	if _, err := p.Launch(context.Background(), theiaOptions(t)); err != nil {
		t.Fatalf("Launch: %v", err)
	}
	if len(fake.creates) != 4 {
		t.Fatalf("creates = %d, want two image_not_ready answers, the prepare sandbox, then the launched one", len(fake.creates))
	}
	image := "vcr.vercel.com/theia-team/sandbox/theia:" + string(key) + "-amd64"
	if n := strings.Count(out.String(), `"msg":"VCR is still preparing the image; waiting","image":"`+image+`"`); n != 1 {
		t.Errorf("logs = %s, want one wait record naming the image", out)
	}

	p, fake, _ = harness(t)
	p.ready = 30 * time.Millisecond
	fake.unprepare()
	fake.createErrs = make([]int, 1000)
	for i := range fake.createErrs {
		fake.createErrs[i] = http.StatusBadRequest
	}
	_, err := p.Launch(context.Background(), theiaOptions(t))
	if got := providerError(t, err); got.Code != "image_not_ready" {
		t.Fatalf("Launch while the image never gets ready = %+v, want Vercel's image_not_ready", got)
	}
}

func TestLaunchDeletesASandboxThatNeverGetsReady(t *testing.T) {
	out := logs(t)
	p, fake, agent := harness(t)
	agent.never = true
	p.ready = 50 * time.Millisecond
	_, err := p.Launch(context.Background(), theiaOptions(t))
	if err == nil {
		t.Fatal("Launch succeeded with an agent that is never ready")
	}
	if len(fake.deleted) != 1 || fake.deleted[0] != fake.order[1] {
		t.Fatalf("deleted = %v, want the launched sandbox %s", fake.deleted, fake.order[1])
	}
	if !strings.Contains(out.String(), `"msg":"Abandoned a sandbox that never got ready","sandbox_id":"`+fake.order[1]+`","error":"vercel launch `+fake.order[1]) {
		t.Errorf("logs = %s, want the deleted sandbox's id and the launch error", out)
	}

	p, fake, _ = harness(t)
	fake.dropCreate = true
	_, err = p.Launch(context.Background(), theiaOptions(t))
	if err == nil || len(fake.deleted) != 1 || fake.deleted[0] != fake.order[1] {
		t.Fatalf("Launch whose create answer was lost = %v, deleted %v; want an error and the created sandbox %v deleted", err, fake.deleted, fake.order)
	}

	p, fake, _ = harness(t)
	fake.failOnCmd = "exited"
	_, err = p.Launch(context.Background(), theiaOptions(t))
	if !strings.Contains(fmt.Sprint(err), "suspended before ready: exited") || len(fake.deleted) != 1 {
		t.Fatalf("Launch of a sandbox that stops before ready = %v, deleted %v; want its stop reason and the sandbox deleted", err, fake.deleted)
	}

	p, fake, agent = harness(t)
	agent.never = true
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(20 * time.Millisecond); cancel() }()
	_, err = p.Launch(ctx, theiaOptions(t))
	if !errors.Is(err, context.Canceled) || len(fake.deleted) != 1 {
		t.Fatalf("cancelled Launch = %v, deleted %v; want context.Canceled and the sandbox deleted", err, fake.deleted)
	}
}

//----//
// TESTS FOR Publish (the builder's image copied into Vercel Container Registry)
//----//

// recordingRegistry is an in-memory OCI registry behind a Basic challenge, as VCR is, recording the credentials each request carried.
type recordingRegistry struct {
	mu        sync.Mutex
	next      http.Handler
	auths     []string
	puts      int
	patches   []string
	uploads   []string
	failPatch int
	failures  int
	redirect  int
	rotation  int
	issued    string
	stale     []string
}

type rotatingLocation struct {
	http.ResponseWriter
	session string
}

func (w rotatingLocation) WriteHeader(code int) {
	if location, err := url.Parse(w.Header().Get("Location")); err == nil && location.Path != "" {
		query := location.Query()
		query.Set("session", w.session)
		location.RawQuery = query.Encode()
		w.Header().Set("Location", location.String())
	}
	w.ResponseWriter.WriteHeader(code)
}

func (r *recordingRegistry) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	auth := req.Header.Get("Authorization")
	r.auths = append(r.auths, auth)
	if auth == "" {
		r.mu.Unlock()
		w.Header().Set("WWW-Authenticate", `Basic realm="vcr"`)
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	if req.Method == http.MethodPut && strings.Contains(req.URL.Path, "/manifests/") {
		r.puts++
	}
	if strings.Contains(req.URL.Path, "/blobs/uploads/") && (req.Method == http.MethodPost || req.Method == http.MethodPut) {
		r.uploads = append(r.uploads, req.Method)
	}
	if req.Method == http.MethodPost {
		r.issued = ""
	}
	if (req.Method == http.MethodPatch || req.Method == http.MethodPut) && strings.Contains(req.URL.Path, "/blobs/uploads/") && req.URL.Query().Get("session") != r.issued {
		r.stale = append(r.stale, req.Method+" "+req.URL.String())
	}
	if req.Method == http.MethodPatch {
		r.patches = append(r.patches, fmt.Sprintf("%s %d", req.Header.Get("Content-Range"), req.ContentLength))
		if len(r.patches) == r.redirect && req.URL.Query().Get("redirected") == "" {
			target := *req.URL
			query := target.Query()
			query.Set("redirected", "1")
			target.RawQuery = query.Encode()
			r.mu.Unlock()
			http.Redirect(w, req, target.String(), http.StatusTemporaryRedirect)
			return
		}
		if r.failures > 0 {
			r.failures--
			r.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(r.failPatch)
			fmt.Fprint(w, `{"errors":[{"code":"BLOB_UPLOAD_UNKNOWN","message":"the upload was refused"}]}`)
			return
		}
		r.rotation++
		r.issued = strconv.Itoa(r.rotation)
		w = rotatingLocation{ResponseWriter: w, session: r.issued}
	}
	r.mu.Unlock()
	r.next.ServeHTTP(w, req)
}

var quiet = registry.Logger(log.New(io.Discard, "", 0))

func registries(t *testing.T, p *Provider) (string, *recordingRegistry) {
	t.Helper()
	source := httptest.NewServer(registry.New(quiet))
	t.Cleanup(source.Close)
	vcr := &recordingRegistry{next: registry.New(quiet)}
	vcrServer := httptest.NewServer(vcr)
	t.Cleanup(vcrServer.Close)
	p.cfg.Repo = strings.TrimPrefix(source.URL, "http://") + "/theia/sandbox"
	p.cfg.VCR = strings.TrimPrefix(vcrServer.URL, "http://") + "/theia-team/sandbox/theia"
	img, err := random.Image(256, 2)
	if err != nil {
		t.Fatal(err)
	}
	src := p.cfg.Repo + ":" + string(key) + "-" + p.cfg.Arch
	if err := crane.Push(img, src); err != nil {
		t.Fatalf("push source: %v", err)
	}
	return src, vcr
}

func TestPublishCopiesTheBuiltImageIntoVCROnce(t *testing.T) {
	p, fake, _ := harness(t)
	src, vcr := registries(t, p)
	if err := p.Publish(context.Background(), key, "amd64"); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	dst := p.cfg.VCR + ":" + string(key) + "-amd64"
	want, _ := crane.Digest(src)
	if got, err := crane.Digest(dst, crane.WithAuth(&authn.Basic{Username: team, Password: apiToken})); err != nil || got != want {
		t.Fatalf("VCR digest = %s, %v; want %s", got, err, want)
	}
	if vcr.puts != 1 {
		t.Fatalf("VCR manifest puts = %d, want 1", vcr.puts)
	}
	basic := "Basic " + base64.StdEncoding.EncodeToString([]byte(team+":"+apiToken))
	for _, auth := range vcr.auths {
		if auth != "" && auth != basic {
			t.Fatalf("VCR request carried %q, want the team id and Vercel token", auth)
		}
	}
	if !slices.Contains(vcr.auths, basic) {
		t.Fatalf("no VCR request carried the team id and Vercel token: %v", vcr.auths)
	}

	if err := p.Publish(context.Background(), key, "amd64"); err != nil {
		t.Fatalf("second Publish: %v", err)
	}
	if vcr.puts != 1 || len(fake.creates) != 0 {
		t.Fatalf("second Publish put %d manifests and created %d sandboxes, want a cache hit", vcr.puts, len(fake.creates))
	}
}

func TestPublishUploadsEachMissingLayerInChunksOneAtATime(t *testing.T) {
	p, _, _ := harness(t)
	src, vcr := registries(t, p)
	p.chunk = 100
	img, err := crane.Pull(src)
	if err != nil {
		t.Fatal(err)
	}
	layers, err := img.Layers()
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.WriteLayer(mustRepository(t, p.cfg.VCR), layers[0], remote.WithAuth(&authn.Basic{Username: team, Password: apiToken})); err != nil {
		t.Fatalf("preload a layer: %v", err)
	}
	vcr.patches, vcr.uploads, vcr.rotation = nil, nil, 0
	if err := p.Publish(context.Background(), key, "amd64"); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	assertCopied(t, p, src)
	config, err := img.RawConfigFile()
	if err != nil {
		t.Fatal(err)
	}
	chunks := (len(config) + 99) / 100
	for _, layer := range layers[1:] {
		size, err := layer.Size()
		if err != nil {
			t.Fatal(err)
		}
		chunks += int((size + 99) / 100)
	}
	if len(vcr.patches) != chunks {
		t.Fatalf("VCR PATCH requests = %v, want %d chunks of at most 100 bytes of the missing layers and the config", vcr.patches, chunks)
	}
	for _, patch := range vcr.patches {
		var start, end, length int
		if _, err := fmt.Sscanf(patch, "%d-%d %d", &start, &end, &length); err != nil || end-start+1 != length || length > 100 {
			t.Errorf("PATCH %q, want a Content-Range matching its length of at most 100 bytes", patch)
		}
	}
	if want := slices.Repeat([]string{http.MethodPost, http.MethodPut}, len(layers)); !slices.Equal(vcr.uploads, want) {
		t.Fatalf("VCR upload sessions = %v, want %v: each missing layer, then the config, finished before the next starts", vcr.uploads, want)
	}
	if vcr.rotation != chunks || len(vcr.stale) != 0 {
		t.Fatalf("VCR rotated the upload Location %d times and got %v, want every PATCH and PUT at the latest Location", vcr.rotation, vcr.stale)
	}
}

func TestPublishRetriesAChunkTheRegistryTimedOut(t *testing.T) {
	p, _, _ := harness(t)
	src, vcr := registries(t, p)
	vcr.failPatch, vcr.failures = http.StatusRequestTimeout, 1
	if err := p.Publish(context.Background(), key, "amd64"); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	assertCopied(t, p, src)
	if want := slices.Repeat([]string{http.MethodPost, http.MethodPut}, 3); len(vcr.patches) != 4 || vcr.patches[0] != vcr.patches[1] || !slices.Equal(vcr.uploads, want) {
		t.Fatalf("VCR PATCH requests = %v, upload sessions = %v, want the timed-out chunk sent again in the same session", vcr.patches, vcr.uploads)
	}
}

func TestPublishFollowsARedirectedChunkWithinIt(t *testing.T) {
	p, _, _ := harness(t)
	src, vcr := registries(t, p)
	p.chunk = 100
	vcr.redirect = 2
	if err := p.Publish(context.Background(), key, "amd64"); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	assertCopied(t, p, src)
	if len(vcr.patches) < 3 || vcr.patches[1] != vcr.patches[2] || !strings.HasPrefix(vcr.patches[1], "100-") {
		t.Fatalf("VCR PATCH requests = %v, want the redirected second chunk sent again with its own range", vcr.patches)
	}
}

func TestPublishErrorsLeaveOutTheRequestURL(t *testing.T) {
	err := failPublish(&url.Error{Op: "Get", URL: "https://storage.example/blob?X-Amz-Signature=secret", Err: errors.New("connection refused")}, "reading %s", "src")
	if got := err.Error(); strings.Contains(got, "secret") || !strings.Contains(got, "reading src: connection refused") {
		t.Fatalf("failPublish = %q, want the network error without the signed URL", got)
	}
}

func TestPublishNamesTheLayerAndStatusOfAFailedUpload(t *testing.T) {
	p, _, _ := harness(t)
	src, vcr := registries(t, p)
	vcr.failPatch, vcr.failures = http.StatusRequestedRangeNotSatisfiable, 1000
	err := p.Publish(context.Background(), key, "amd64")
	img, perr := crane.Pull(src)
	if perr != nil {
		t.Fatal(perr)
	}
	layers, perr := img.Layers()
	if perr != nil {
		t.Fatal(perr)
	}
	first, perr := layers[0].Digest()
	if perr != nil {
		t.Fatal(perr)
	}
	got := providerError(t, err)
	if got.Code != "BLOB_UPLOAD_UNKNOWN" || !strings.Contains(got.Error(), "layer "+first.String()) || !strings.Contains(got.Error(), "HTTP 416") {
		t.Fatalf("Publish = %v (code %q), want the first layer's digest, the registry's code and its 416", err, got.Code)
	}
}

func TestPublishSkipsANondistributableLayer(t *testing.T) {
	p, _, _ := harness(t)
	src, vcr := registries(t, p)
	base, err := crane.Pull(src)
	if err != nil {
		t.Fatal(err)
	}
	foreign, err := random.Layer(64, types.DockerForeignLayer)
	if err != nil {
		t.Fatal(err)
	}
	img, err := mutate.Append(base, mutate.Addendum{Layer: foreign, URLs: []string{"https://foreign.invalid/blob"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := crane.Push(img, src); err != nil {
		t.Fatalf("push source: %v", err)
	}
	if err := p.Publish(context.Background(), key, "amd64"); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	assertCopied(t, p, src)
	if want := slices.Repeat([]string{http.MethodPost, http.MethodPut}, 3); !slices.Equal(vcr.uploads, want) {
		t.Fatalf("VCR upload sessions = %v, want %v: the two distributable layers and the config only", vcr.uploads, want)
	}
}

func TestChunkedUploadsRefusesASourceBlobThatEndsShort(t *testing.T) {
	var sent int
	body := &closeRecorder{}
	uploads := chunkedUploads{inner: roundTripper(func(*http.Request) (*http.Response, error) {
		sent++
		return &http.Response{StatusCode: http.StatusAccepted, Body: body}, nil
	}), size: 4, wait: time.Millisecond}
	req, err := http.NewRequest(http.MethodPatch, "https://vcr.example/v2/r/blobs/uploads/1", io.NopCloser(strings.NewReader("123456")))
	if err != nil {
		t.Fatal(err)
	}
	req.ContentLength = 10
	if _, err := uploads.RoundTrip(req); !errors.Is(err, io.ErrUnexpectedEOF) || sent != 1 || !body.closed {
		t.Fatalf("RoundTrip = %v after %d chunks (first response closed: %v), want io.ErrUnexpectedEOF before the short final chunk is sent", err, sent, body.closed)
	}
}

type closeRecorder struct{ closed bool }

func (c *closeRecorder) Read([]byte) (int, error) { return 0, io.EOF }

func (c *closeRecorder) Close() error {
	c.closed = true
	return nil
}

type roundTripper func(*http.Request) (*http.Response, error)

func (f roundTripper) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func assertCopied(t *testing.T, p *Provider, src string) {
	t.Helper()
	want, err := crane.Digest(src)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := crane.Digest(p.cfg.VCR+":"+string(key)+"-amd64", crane.WithAuth(&authn.Basic{Username: team, Password: apiToken})); err != nil || got != want {
		t.Fatalf("VCR digest = %s, %v; want %s", got, err, want)
	}
}

func mustRepository(t *testing.T, repo string) name.Repository {
	t.Helper()
	r, err := name.NewRepository(repo)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestPublishRefusesAnArchitectureAndAMissingImage(t *testing.T) {
	p, _, _ := harness(t)
	_, vcr := registries(t, p)
	err := p.Publish(context.Background(), key, "arm64")
	if got := providerError(t, err); !strings.Contains(got.Error(), "amd64") || len(vcr.auths) != 0 {
		t.Fatalf("Publish arm64 = %v after %d VCR requests, want a refusal before any registry call", err, len(vcr.auths))
	}
	err = p.Publish(context.Background(), otherKey, "amd64")
	if got := providerError(t, err); got.Code == "" || !strings.Contains(got.Error(), string(otherKey)) {
		t.Fatalf("Publish of an unbuilt key = %+v (%v), want the registry's code and the missing image named", got, err)
	}
}

//----//
// TESTS FOR prepare (one seeded filesystem snapshot per image key)
//----//

func TestPublishPreparesOnce(t *testing.T) {
	p, fake, agent := harness(t)
	registries(t, p)
	fake.unprepare()
	if err := p.Publish(context.Background(), key, "amd64"); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if len(fake.creates) != 1 {
		t.Fatalf("creates = %d, want the prepare sandbox", len(fake.creates))
	}
	create := fake.creates[0]
	name, _ := create["name"].(string)
	if !strings.HasPrefix(name, prepared+"-") || len(name) != len(prepared)+17 || create["image"] != p.cfg.VCR+":"+string(key)+"-amd64" || create["persistent"] != true {
		t.Errorf("prepare create name/image/persistent = %v %v %v", create["name"], create["image"], create["persistent"])
	}
	env, _ := create["env"].(map[string]any)
	token, _ := env["SBX_AGENT_TOKEN"].(string)
	if env["SBX_LAUNCH"] != nil || len(token) < 32 || len(env) != 1 {
		t.Errorf("prepare create env = %v, want only a fresh SBX_AGENT_TOKEN and no launch config", env)
	}
	if tags, _ := create["tags"].(map[string]any); fmt.Sprint(tags) != "map[sbx-key:"+string(key)+" sbx-repository:theia]" {
		t.Errorf("prepare create tags = %v, want the repository and key only, so the token is nowhere but the env", tags)
	}
	if len(agent.prepAuths) == 0 || slices.ContainsFunc(agent.prepAuths, func(h string) bool { return h != token }) {
		t.Errorf("prepare healthz tokens = %v, want every poll to carry %q", agent.prepAuths, token)
	}
	if args := fmt.Sprint(fake.commands[0]["args"]); !strings.HasSuffix(args, "sh /usr/local/bin/sbx-agent /opt/theia/sbx.toml]") {
		t.Errorf("prepare start args = %s, want the configured agent command unchanged", args)
	}
	if !slices.Contains(agent.paths, "/healthz") {
		t.Errorf("agent paths = %v, want healthz polled", agent.paths)
	}
	if len(fake.snapshotsTaken) != 1 || fake.snapshotsTaken[0]["expiration"] != float64((30*24*time.Hour).Milliseconds()) {
		t.Errorf("snapshots taken = %v, want one expiring in 30 days, in ms", fake.snapshotsTaken)
	}
	if s := fake.sandboxes[name]; s == nil || s.Status != "stopped" {
		t.Errorf("prepare sandbox = %+v, want it kept and stopped", s)
	}

	if err := p.Publish(context.Background(), key, "amd64"); err != nil {
		t.Fatalf("second Publish: %v", err)
	}
	if len(fake.creates) != 1 || len(fake.snapshotsTaken) != 1 {
		t.Errorf("second Publish created %d sandboxes and took %d snapshots, want none new", len(fake.creates)-1, len(fake.snapshotsTaken)-1)
	}
}

func TestLaunchCreatesFromTheSnapshot(t *testing.T) {
	p, fake, agent := harness(t)
	fake.snapshots = append(fake.snapshots, fakeSnapshot{ID: "snap_gone", Sandbox: prepared, Status: "deleted"})
	launched, err := p.Launch(context.Background(), theiaOptions(t))
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	if len(fake.creates) != 1 {
		t.Fatalf("creates = %d, want only the launched sandbox", len(fake.creates))
	}
	create := fake.creates[0]
	if fmt.Sprint(create["source"]) != "map[snapshotId:snap_ready type:snapshot]" {
		t.Errorf("create source = %v, want the prepared sandbox's latest created snapshot", create["source"])
	}
	if image, set := create["image"]; set {
		t.Errorf("create image = %v, want none beside the snapshot", image)
	}
	if env, _ := create["env"].(map[string]any); env["SBX_LAUNCH"] == nil || agent.lastLaunch().ID != launched.ID {
		t.Errorf("create env = %v, want the launch config", env)
	}
}

func TestLaunchPreparesWhenTheSnapshotIsGone(t *testing.T) {
	p, fake, _ := harness(t)
	fake.snapshots = nil
	if _, err := p.Launch(context.Background(), theiaOptions(t)); err != nil {
		t.Fatalf("Launch: %v", err)
	}
	if fmt.Sprint(fake.deleted) != "["+prepared+"]" {
		t.Errorf("deleted = %v, want the snapshotless prepare sandbox replaced", fake.deleted)
	}
	if len(fake.creates) != 2 || !strings.HasPrefix(fake.creates[0]["name"].(string), prepared+"-") {
		t.Fatalf("creates = %v, want the prepare sandbox then the launched one", fake.creates)
	}
	if fmt.Sprint(fake.creates[1]["source"]) != "map[snapshotId:snap_01 type:snapshot]" {
		t.Errorf("launch create source = %v, want the new snapshot", fake.creates[1]["source"])
	}
}

func TestPrepareRefusesWhileAnotherPrepareOfTheKeyRuns(t *testing.T) {
	p, fake, _ := harness(t)
	registries(t, p)
	fake.unprepare()
	running := prepared + "-0a0b0c0d0e0f0a0b"
	fake.sandboxes[running] = &fakeSandbox{Name: running, Status: "running", Tags: map[string]string{"sbx-repository": "theia", "sbx-key": string(key)}}
	fake.order = append(fake.order, running)
	err := p.Publish(context.Background(), key, "amd64")
	if got := providerError(t, err); got.Op != "publish" || !strings.Contains(got.Error(), "is still running; retry once it finishes") {
		t.Fatalf("Publish = %v, want a retryable refusal", err)
	}
	if len(fake.deleted) != 0 || len(fake.creates) != 0 {
		t.Errorf("deleted %v and created %d sandboxes, want the running prepare left alone", fake.deleted, len(fake.creates))
	}
}

func TestPrepareDeletesOnlyStoppedPrepareSandboxesWithoutASnapshot(t *testing.T) {
	out := logs(t)
	p, fake, _ := harness(t)
	fake.unprepare()
	add := func(name, status string, key build.ImageKey) {
		fake.sandboxes[name] = &fakeSandbox{Name: name, Status: status, Tags: map[string]string{"sbx-repository": "theia", "sbx-key": string(key)}}
		fake.order = append(fake.order, name)
	}
	add("sbx-prepared-fedcba9876543210-expired", "stopped", otherKey)
	add("sbx-prepared-fedcba9876543210-kept", "stopped", otherKey)
	add("sbx-prepared-fedcba9876543210-running", "running", otherKey)
	add("sbx-0123456789abcdef", "stopped", key)
	fake.snapshots = []fakeSnapshot{{ID: "snap_other", Sandbox: "sbx-prepared-fedcba9876543210-kept", Status: "created"}}
	if _, err := p.Launch(context.Background(), theiaOptions(t)); err != nil {
		t.Fatalf("Launch: %v", err)
	}
	if fmt.Sprint(fake.deleted) != "[sbx-prepared-fedcba9876543210-expired]" {
		t.Errorf("deleted = %v, want only the stopped prepare sandbox without a snapshot", fake.deleted)
	}
	if !strings.Contains(out.String(), `"msg":"Deleted a prepare sandbox left without a snapshot","sandbox_id":"sbx-prepared-fedcba9876543210-expired"`) {
		t.Errorf("logs = %s, want the deleted prepare sandbox named", out)
	}
}

func TestACacheHitUsesTheKeysSnapshotAndPrunesNothing(t *testing.T) {
	p, fake, _ := harness(t)
	expired := "sbx-prepared-fedcba9876543210-expired"
	running := prepared + "-0a0b0c0d0e0f0a0b"
	fake.sandboxes[expired] = &fakeSandbox{Name: expired, Status: "stopped", Tags: map[string]string{"sbx-repository": "theia", "sbx-key": string(otherKey)}}
	fake.sandboxes[running] = &fakeSandbox{Name: running, Status: "running", Tags: map[string]string{"sbx-repository": "theia", "sbx-key": string(key)}}
	fake.order = []string{expired, running, prepared}
	if _, err := p.Launch(context.Background(), theiaOptions(t)); err != nil {
		t.Fatalf("Launch: %v", err)
	}
	if fmt.Sprint(fake.creates[0]["source"]) != "map[snapshotId:snap_ready type:snapshot]" {
		t.Errorf("create source = %v, want the key's snapshot despite the running prepare", fake.creates[0]["source"])
	}
	if lookups := slices.Index(fake.calls, "GET /v2/sandboxes/snapshots"); len(fake.deleted) != 0 || lookups < 0 || slices.Contains(fake.calls[lookups+1:], "GET /v2/sandboxes/snapshots") {
		t.Errorf("deleted %v with calls %v, want one snapshot lookup and nothing pruned", fake.deleted, fake.calls)
	}
}

func TestPrepareReplacesAFailedOrUnseededPrepareOfTheKey(t *testing.T) {
	for _, tc := range []struct {
		name, status string
		snapshots    []fakeSnapshot
	}{
		{"failed", "failed", nil},
		{"aborted", "aborted", nil},
		{"stopped with only an automatic snapshot", "stopped", []fakeSnapshot{{ID: "snap_auto", Sandbox: prepared, Status: "created", Method: "automatic"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, fake, _ := harness(t)
			fake.sandboxes[prepared].Status = tc.status
			fake.snapshots = tc.snapshots
			if _, err := p.Launch(context.Background(), theiaOptions(t)); err != nil {
				t.Fatalf("Launch: %v", err)
			}
			if fmt.Sprint(fake.deleted) != "["+prepared+"]" || len(fake.creates) != 2 || fmt.Sprint(fake.creates[1]["source"]) != "map[snapshotId:snap_01 type:snapshot]" {
				t.Errorf("deleted %v, creates %v; want the old prepare deleted and the launch from a new prepare's snapshot", fake.deleted, fake.creates)
			}
		})
	}
}

func TestPublishFailsWhenPrepareTimesOut(t *testing.T) {
	p, fake, agent := harness(t)
	registries(t, p)
	fake.unprepare()
	agent.unprepared = true
	p.prepareTimeout = 50 * time.Millisecond
	err := p.Publish(context.Background(), key, "amd64")
	if got := providerError(t, err); got.Op != "publish" || !strings.Contains(got.Error(), "not prepared within 50ms") {
		t.Fatalf("Publish = %v, want the prepare timeout named", err)
	}
	if fmt.Sprint(fake.deleted) != fmt.Sprintf("[%s]", fake.creates[0]["name"]) || len(fake.snapshotsTaken) != 0 {
		t.Errorf("deleted %v and took %d snapshots, want the prepare sandbox deleted and no snapshot", fake.deleted, len(fake.snapshotsTaken))
	}
}

func TestPublishFailsAtOnceWithThePrepareFailure(t *testing.T) {
	for _, tc := range []struct{ name, seed, load string }{
		{"seed", "Seed exited with code 2: the database is down", ""},
		{"load", "", "postgres: docker load -i /sbx/images/0.tar: exit status 1: no such file"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, fake, agent := harness(t)
			registries(t, p)
			fake.unprepare()
			agent.seedError, agent.loadError = tc.seed, tc.load
			err := p.Publish(context.Background(), key, "amd64")
			name := fake.creates[0]["name"]
			want := fmt.Sprintf("vercel publish %s: %s", name, cmp.Or(tc.seed, tc.load))
			if got := providerError(t, err); got.Op != "publish" || got.Error() != want {
				t.Errorf("Publish = %v, want %s", err, want)
			}
			if len(agent.prepAuths) != 1 {
				t.Errorf("polled the prepare's /healthz %d times, want it to stop at the first %s error", len(agent.prepAuths), tc.name)
			}
			if fmt.Sprint(fake.deleted) != fmt.Sprintf("[%s]", name) || len(fake.snapshotsTaken) != 0 {
				t.Errorf("deleted %v and took %d snapshots, want the prepare sandbox deleted and no snapshot", fake.deleted, len(fake.snapshotsTaken))
			}
		})
	}
}

func TestPublishSnapshotsAfterATransientPrepareHealthError(t *testing.T) {
	p, fake, agent := harness(t)
	registries(t, p)
	fake.snapshots = nil
	agent.prepFails = 1
	if err := p.Publish(context.Background(), key, "amd64"); err != nil {
		t.Fatalf("Publish = %v, want the prepare to recover from a 502", err)
	}
	if len(agent.prepAuths) != 2 || len(fake.snapshotsTaken) != 1 {
		t.Errorf("polled the prepare's /healthz %d times and took %d snapshots, want 2 polls and one snapshot", len(agent.prepAuths), len(fake.snapshotsTaken))
	}
}

func TestEachPrepareGetsItsOwnToken(t *testing.T) {
	p, fake, _ := harness(t)
	registries(t, p)
	fake.unprepare()
	if err := p.Publish(context.Background(), key, "amd64"); err != nil {
		t.Fatalf("first Publish: %v", err)
	}
	fake.snapshots = nil
	if err := p.Publish(context.Background(), key, "amd64"); err != nil {
		t.Fatalf("second Publish: %v", err)
	}
	if len(fake.creates) != 2 {
		t.Fatalf("creates = %d, want two prepares", len(fake.creates))
	}
	var tokens []string
	for _, create := range fake.creates {
		env, _ := create["env"].(map[string]any)
		token, _ := env["SBX_AGENT_TOKEN"].(string)
		tokens = append(tokens, token)
	}
	if tokens[0] == "" || tokens[0] == tokens[1] {
		t.Errorf("prepare tokens = %q, want two different fresh tokens", tokens)
	}
}

func TestPublishDeletesThePrepareWhenVercelRejectsTheSnapshot(t *testing.T) {
	p, fake, _ := harness(t)
	registries(t, p)
	fake.unprepare()
	fake.rejectSnapshot = true
	err := p.Publish(context.Background(), key, "amd64")
	if got := providerError(t, err); got.Op != "publish" || got.Code != "snapshot_failed" {
		t.Fatalf("Publish = %v, want Vercel's snapshot_failed", err)
	}
	if fmt.Sprint(fake.deleted) != fmt.Sprintf("[%s]", fake.creates[0]["name"]) || len(fake.snapshots) != 0 {
		t.Errorf("deleted %v and kept snapshots %v, want the prepare sandbox deleted and no snapshot", fake.deleted, fake.snapshots)
	}
}

func TestPublishNamesThePrepareTimeoutWhenItEndsDuringAStatusRequest(t *testing.T) {
	p, fake, _ := harness(t)
	registries(t, p)
	fake.unprepare()
	fake.stallPrepared = true
	p.prepareTimeout = 50 * time.Millisecond
	err := p.Publish(context.Background(), key, "amd64")
	if got := providerError(t, err); got.Op != "publish" || !strings.Contains(got.Error(), "not prepared within 50ms") {
		t.Fatalf("Publish = %v, want the prepare timeout named", err)
	}
}

//----//
// TESTS FOR New (configuration and credentials from the environment)
//----//

func TestNewReadsCredentialsFromTheEnvironment(t *testing.T) {
	good := Config{Domain: "sbx.example.com", VCR: "vcr.vercel.com/theia-team/sandbox/theia", Agent: []string{"sbx-agent", "/opt/theia/sbx.toml"}}
	t.Setenv("VERCEL_TOKEN", apiToken)
	t.Setenv("VERCEL_TEAM_ID", team)
	t.Setenv("VERCEL_PROJECT_ID", project)
	p, err := New(good)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if p.token != apiToken || p.team != team || p.project != project || p.api != "https://api.vercel.com" || p.prepareTimeout+p.ready > 45*time.Minute {
		t.Fatalf("New = token %q team %q project %q api %q prepare %s; want a default prepare session within Hobby's 45 minutes", p.token, p.team, p.project, p.api, p.prepareTimeout+p.ready)
	}
	slow := good
	slow.PrepareTimeout = "2h"
	if p, err := New(slow); err != nil || p.prepareTimeout != 2*time.Hour {
		t.Errorf("New with prepare_timeout 2h = %v; want a 2h prepare timeout", err)
	}
	if p, err := New(Config{Domain: good.Domain, VCR: good.VCR}); err != nil || fmt.Sprint(p.cfg.Agent) != "[/usr/local/bin/sbx-agent /sbx/sbx.toml]" {
		t.Errorf("New without Agent = %v; want the image's own guest command", err)
	}
	for set, want := range map[string]string{"": "amd64", "amd64": "amd64", "arm64": "arm64"} {
		cfg := good
		cfg.Arch = set
		p, err := New(cfg)
		if err != nil {
			t.Errorf("New with arch %q: %v", set, err)
			continue
		}
		if got := p.Capabilities().Archs; !slices.Equal(got, []string{want}) || p.image(key) != good.VCR+":"+string(key)+"-"+want {
			t.Errorf("New with arch %q runs %v from %s, want %s", set, got, p.image(key), want)
		}
	}
	unknown := good
	unknown.Arch = "x86_64"
	if _, err := New(unknown); err == nil || !strings.Contains(err.Error(), `arch "x86_64" must be amd64 or arm64`) {
		t.Errorf("New with arch x86_64 = %v, want an error naming arch and both values", err)
	}
	for _, bad := range []Config{
		{VCR: good.VCR, Agent: good.Agent},
		{Domain: good.Domain, Agent: good.Agent},
		{Domain: good.Domain, VCR: "vcr.vercel.com/Not A Repo", Agent: good.Agent},
		{Domain: good.Domain, VCR: good.VCR, Agent: good.Agent, PrepareTimeout: "soon"},
		{Domain: good.Domain, VCR: good.VCR, Agent: good.Agent, PrepareTimeout: "-1m"},
	} {
		if _, err := New(bad); err == nil {
			t.Errorf("New(%+v) succeeded", bad)
		}
	}
	for _, unset := range []string{"VERCEL_TOKEN", "VERCEL_TEAM_ID", "VERCEL_PROJECT_ID"} {
		t.Setenv(unset, "")
		if _, err := New(good); err == nil || !strings.Contains(err.Error(), unset) {
			t.Errorf("New without %s = %v, want an error naming it", unset, err)
		}
		t.Setenv(unset, "set")
	}
}

func TestStartScriptScopesTheUmaskToTheLaunchFile(t *testing.T) {
	dir := t.TempDir()
	script := strings.ReplaceAll(startScript, "/run/sbx", dir+"/sbx")
	want, err := exec.Command("sh", "-c", "umask").Output()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", "-c", script, "sh", "sh", "-c", "umask")
	cmd.Env = append(os.Environ(), "SBX_LAUNCH={}")
	got, err := cmd.Output()
	if err != nil {
		t.Fatalf("start script: %v", err)
	}
	if string(got) != string(want) {
		t.Errorf("agent umask = %s; want the inherited %s, since a 077 umask makes every deployed directory unreadable to the service user", got, want)
	}
	info, err := os.Stat(dir + "/sbx/launch.json")
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o077 != 0 {
		t.Errorf("launch.json mode = %v; want no group or world access", info.Mode().Perm())
	}
}
