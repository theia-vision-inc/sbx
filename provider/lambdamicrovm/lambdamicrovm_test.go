package lambdamicrovm

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/lambdamicrovms"
	"github.com/aws/aws-sdk-go-v2/service/lambdamicrovms/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"
	"github.com/theia-vision-inc/sbx/build"
	"github.com/theia-vision-inc/sbx/provider"
	"github.com/theia-vision-inc/sbx/spec"
)

const (
	key      build.ImageKey = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	otherKey build.ImageKey = "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
	imageARN                = "arn:aws:lambda:us-east-1:111122223333:microvm-image:sbx-theia"
)

// maxVersions is AWS's default quota "Versions per MicroVM Image" (L-F8BECE9C).
const maxVersions = 50

var started = time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)

// fakeAWS keeps MicroVMs, image versions and S3 objects in memory and records every call.
type fakeAWS struct {
	mu          sync.Mutex
	calls       []string
	vms         map[string]*lambdamicrovms.GetMicrovmOutput
	ids         []string
	endpoint    string
	runs        []*lambdamicrovms.RunMicrovmInput
	onRun       func(n int, vm *lambdamicrovms.GetMicrovmOutput)
	runErr      error
	terminated  []string
	imageExists bool
	versions    []types.MicrovmImageVersionSummary
	buildStates []types.MicrovmImageVersionState
	buildReason string
	creates     []*lambdamicrovms.CreateMicrovmImageInput
	updates     []*lambdamicrovms.UpdateMicrovmImageInput
	puts        map[string][]byte
	pending     int
	pendingAuth bool
	identityErr error
	tokenErr    error
	listVMsErr  error
	deleteErr   error
	deleted     []string
	deleteFails string
	pollImage   func(ctx context.Context) error
	settle      int
	updating    int
}

func newFake(endpoint string) *fakeAWS {
	return &fakeAWS{
		vms:         map[string]*lambdamicrovms.GetMicrovmOutput{},
		endpoint:    endpoint,
		imageExists: true,
		versions:    []types.MicrovmImageVersionSummary{version("1", key, types.MicrovmImageVersionStateSuccessful)},
		puts:        map[string][]byte{},
		settle:      2,
	}
}

// version is created v hours after started, so versions age in number order.
func version(v string, k build.ImageKey, state types.MicrovmImageVersionState) types.MicrovmImageVersionSummary {
	hours, _ := strconv.ParseFloat(v, 64)
	return types.MicrovmImageVersionSummary{
		CreatedAt:    aws.Time(started.Add(time.Duration(hours) * time.Hour)),
		ImageArn:     aws.String(imageARN),
		ImageVersion: aws.String(v),
		Description:  aws.String(string(k)),
		State:        state,
		Status:       types.MicrovmImageVersionStatusActive,
	}
}

func (f *fakeAWS) record(call string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, call)
}

func (f *fakeAWS) GetCallerIdentity(_ context.Context, _ *sts.GetCallerIdentityInput, _ ...func(*sts.Options)) (*sts.GetCallerIdentityOutput, error) {
	f.record("GetCallerIdentity")
	if f.identityErr != nil {
		return nil, f.identityErr
	}
	return &sts.GetCallerIdentityOutput{Account: aws.String("111122223333")}, nil
}

func checkImage(identifier *string) error {
	if aws.ToString(identifier) != imageARN {
		return &types.ValidationException{Message: aws.String("Invalid ARN format: " + aws.ToString(identifier))}
	}
	return nil
}

func notFound() error {
	return &types.ResourceNotFoundException{Message: aws.String("The resource you requested does not exist.")}
}

func (f *fakeAWS) RunMicrovm(_ context.Context, in *lambdamicrovms.RunMicrovmInput, _ ...func(*lambdamicrovms.Options)) (*lambdamicrovms.RunMicrovmOutput, error) {
	f.record("RunMicrovm")
	f.mu.Lock()
	defer f.mu.Unlock()
	f.runs = append(f.runs, in)
	if err := checkImage(in.ImageIdentifier); err != nil {
		return nil, err
	}
	if f.runErr != nil {
		return nil, f.runErr
	}
	id := fmt.Sprintf("microvm-%08d-0000-4000-8000-000000000000", len(f.runs))
	vm := &lambdamicrovms.GetMicrovmOutput{
		MicrovmId:                aws.String(id),
		ImageArn:                 aws.String(imageARN),
		ImageVersion:             in.ImageVersion,
		Endpoint:                 aws.String(f.endpoint),
		State:                    types.MicrovmStateRunning,
		StartedAt:                aws.Time(started),
		MaximumDurationInSeconds: in.MaximumDurationInSeconds,
	}
	if f.pending > 0 {
		vm.State = types.MicrovmStatePending
	}
	if f.onRun != nil {
		f.onRun(len(f.runs), vm)
	}
	f.vms[id] = vm
	f.ids = append(f.ids, id)
	return &lambdamicrovms.RunMicrovmOutput{MicrovmId: vm.MicrovmId, State: types.MicrovmStatePending}, nil
}

func (f *fakeAWS) GetMicrovm(_ context.Context, in *lambdamicrovms.GetMicrovmInput, _ ...func(*lambdamicrovms.Options)) (*lambdamicrovms.GetMicrovmOutput, error) {
	f.record("GetMicrovm")
	f.mu.Lock()
	defer f.mu.Unlock()
	vm, ok := f.vms[aws.ToString(in.MicrovmIdentifier)]
	if !ok {
		return nil, notFound()
	}
	out := *vm
	if vm.State == types.MicrovmStatePending && f.pending > 0 {
		if f.pending--; f.pending == 0 {
			vm.State = types.MicrovmStateRunning
		}
	}
	return &out, nil
}

func (f *fakeAWS) ListMicrovms(_ context.Context, in *lambdamicrovms.ListMicrovmsInput, _ ...func(*lambdamicrovms.Options)) (*lambdamicrovms.ListMicrovmsOutput, error) {
	f.record("ListMicrovms")
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := checkImage(in.ImageIdentifier); err != nil {
		return nil, err
	}
	if f.listVMsErr != nil {
		return nil, f.listVMsErr
	}
	i := 0
	if in.NextToken != nil {
		i, _ = strconv.Atoi(*in.NextToken)
	}
	if i >= len(f.ids) {
		return &lambdamicrovms.ListMicrovmsOutput{}, nil
	}
	vm := f.vms[f.ids[i]]
	out := &lambdamicrovms.ListMicrovmsOutput{Items: []types.MicrovmItem{{
		MicrovmId: vm.MicrovmId, ImageArn: vm.ImageArn, ImageVersion: vm.ImageVersion, State: vm.State, StartedAt: vm.StartedAt,
	}}}
	if i+1 < len(f.ids) {
		out.NextToken = aws.String(strconv.Itoa(i + 1))
	}
	return out, nil
}

func (f *fakeAWS) TerminateMicrovm(_ context.Context, in *lambdamicrovms.TerminateMicrovmInput, _ ...func(*lambdamicrovms.Options)) (*lambdamicrovms.TerminateMicrovmOutput, error) {
	f.record("TerminateMicrovm")
	f.mu.Lock()
	defer f.mu.Unlock()
	id := aws.ToString(in.MicrovmIdentifier)
	vm, ok := f.vms[id]
	if !ok {
		return nil, notFound()
	}
	f.terminated = append(f.terminated, id)
	vm.State = types.MicrovmStateTerminated
	return &lambdamicrovms.TerminateMicrovmOutput{}, nil
}

func (f *fakeAWS) setState(id string, state types.MicrovmState) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	vm, ok := f.vms[id]
	if !ok {
		return notFound()
	}
	vm.State = state
	return nil
}

func (f *fakeAWS) SuspendMicrovm(_ context.Context, in *lambdamicrovms.SuspendMicrovmInput, _ ...func(*lambdamicrovms.Options)) (*lambdamicrovms.SuspendMicrovmOutput, error) {
	f.record("SuspendMicrovm")
	return &lambdamicrovms.SuspendMicrovmOutput{}, f.setState(aws.ToString(in.MicrovmIdentifier), types.MicrovmStateSuspended)
}

func (f *fakeAWS) ResumeMicrovm(_ context.Context, in *lambdamicrovms.ResumeMicrovmInput, _ ...func(*lambdamicrovms.Options)) (*lambdamicrovms.ResumeMicrovmOutput, error) {
	f.record("ResumeMicrovm")
	return &lambdamicrovms.ResumeMicrovmOutput{}, f.setState(aws.ToString(in.MicrovmIdentifier), types.MicrovmStateRunning)
}

func (f *fakeAWS) CreateMicrovmAuthToken(_ context.Context, in *lambdamicrovms.CreateMicrovmAuthTokenInput, _ ...func(*lambdamicrovms.Options)) (*lambdamicrovms.CreateMicrovmAuthTokenOutput, error) {
	f.record("CreateMicrovmAuthToken")
	if f.tokenErr != nil {
		return nil, f.tokenErr
	}
	f.mu.Lock()
	vm, ok := f.vms[aws.ToString(in.MicrovmIdentifier)]
	refused := ok && vm.State == types.MicrovmStatePending && !f.pendingAuth
	f.mu.Unlock()
	if refused {
		return nil, &types.ConflictException{Message: aws.String("The MicroVM is not running.")}
	}
	port := in.AllowedPorts[0].(*types.PortSpecificationMemberPort).Value
	token := fmt.Sprintf("token-%s-%d", aws.ToString(in.MicrovmIdentifier), port)
	return &lambdamicrovms.CreateMicrovmAuthTokenOutput{AuthToken: map[string]string{"X-aws-proxy-auth": token}}, nil
}

func (f *fakeAWS) ListMicrovmImageVersions(_ context.Context, in *lambdamicrovms.ListMicrovmImageVersionsInput, _ ...func(*lambdamicrovms.Options)) (*lambdamicrovms.ListMicrovmImageVersionsOutput, error) {
	f.record("ListMicrovmImageVersions")
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := checkImage(in.ImageIdentifier); err != nil {
		return nil, err
	}
	if !f.imageExists {
		return &lambdamicrovms.ListMicrovmImageVersionsOutput{}, nil
	}
	i := 0
	if in.NextToken != nil {
		i, _ = strconv.Atoi(*in.NextToken)
	}
	if i >= len(f.versions) {
		return &lambdamicrovms.ListMicrovmImageVersionsOutput{}, nil
	}
	out := &lambdamicrovms.ListMicrovmImageVersionsOutput{Items: f.versions[i : i+1]}
	if i+1 < len(f.versions) {
		out.NextToken = aws.String(strconv.Itoa(i + 1))
	}
	return out, nil
}

func (f *fakeAWS) GetMicrovmImageVersion(_ context.Context, in *lambdamicrovms.GetMicrovmImageVersionInput, _ ...func(*lambdamicrovms.Options)) (*lambdamicrovms.GetMicrovmImageVersionOutput, error) {
	f.record("GetMicrovmImageVersion")
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := checkImage(in.ImageIdentifier); err != nil {
		return nil, err
	}
	for i, v := range f.versions {
		if aws.ToString(v.ImageVersion) != aws.ToString(in.ImageVersion) {
			continue
		}
		if len(f.buildStates) > 0 && building(v) {
			f.versions[i].State, f.buildStates = f.buildStates[0], f.buildStates[1:]
			f.versions[i].StateReason = aws.String(f.buildReason)
		}
		v = f.versions[i]
		return &lambdamicrovms.GetMicrovmImageVersionOutput{
			ImageArn: v.ImageArn, ImageVersion: v.ImageVersion, Description: v.Description, State: v.State, Status: v.Status, StateReason: v.StateReason,
		}, nil
	}
	return nil, notFound()
}

func (f *fakeAWS) GetMicrovmImage(ctx context.Context, in *lambdamicrovms.GetMicrovmImageInput, _ ...func(*lambdamicrovms.Options)) (*lambdamicrovms.GetMicrovmImageOutput, error) {
	f.record("GetMicrovmImage")
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := checkImage(in.ImageIdentifier); err != nil {
		return nil, err
	}
	if f.pollImage != nil {
		if err := f.pollImage(ctx); err != nil {
			return nil, err
		}
	}
	if f.updating > 0 {
		f.updating--
		return &lambdamicrovms.GetMicrovmImageOutput{ImageArn: aws.String(imageARN), State: types.MicrovmImageStateUpdating}, nil
	}
	for i, v := range f.versions {
		if v.State == types.MicrovmImageVersionStateDeleting && f.deleteFails != "" {
			f.versions[i].State, f.versions[i].StateReason = types.MicrovmImageVersionStateDeleteFailed, aws.String(f.deleteFails)
		}
	}
	f.versions = slices.DeleteFunc(f.versions, func(v types.MicrovmImageVersionSummary) bool {
		return v.State == types.MicrovmImageVersionStateDeleting
	})
	return &lambdamicrovms.GetMicrovmImageOutput{ImageArn: aws.String(imageARN), State: types.MicrovmImageStateUpdated}, nil
}

func (f *fakeAWS) DeleteMicrovmImageVersion(_ context.Context, in *lambdamicrovms.DeleteMicrovmImageVersionInput, _ ...func(*lambdamicrovms.Options)) (*lambdamicrovms.DeleteMicrovmImageVersionOutput, error) {
	f.record("DeleteMicrovmImageVersion")
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := checkImage(in.ImageIdentifier); err != nil {
		return nil, err
	}
	if f.deleteErr != nil {
		return nil, f.deleteErr
	}
	if f.updating > 0 {
		return nil, &types.ConflictException{Message: aws.String("MicroVM Image is already in state: UPDATING")}
	}
	for i, v := range f.versions {
		if aws.ToString(v.ImageVersion) == aws.ToString(in.ImageVersion) {
			f.versions[i].State = types.MicrovmImageVersionStateDeleting
			f.deleted = append(f.deleted, aws.ToString(in.ImageVersion))
			f.updating = f.settle
			return &lambdamicrovms.DeleteMicrovmImageVersionOutput{ImageIdentifier: in.ImageIdentifier, ImageVersion: in.ImageVersion, State: types.MicrovmImageVersionStateDeleting}, nil
		}
	}
	return nil, notFound()
}

func (f *fakeAWS) addVersion(description *string) string {
	v := strconv.Itoa(len(f.versions) + len(f.deleted) + 1)
	f.versions = append(f.versions, version(v, build.ImageKey(aws.ToString(description)), types.MicrovmImageVersionStatePending))
	return v
}

func (f *fakeAWS) CreateMicrovmImage(_ context.Context, in *lambdamicrovms.CreateMicrovmImageInput, _ ...func(*lambdamicrovms.Options)) (*lambdamicrovms.CreateMicrovmImageOutput, error) {
	f.record("CreateMicrovmImage")
	f.mu.Lock()
	defer f.mu.Unlock()
	f.creates = append(f.creates, in)
	f.imageExists = true
	v := f.addVersion(in.Description)
	return &lambdamicrovms.CreateMicrovmImageOutput{ImageArn: aws.String(imageARN), ImageVersion: aws.String(v)}, nil
}

func (f *fakeAWS) UpdateMicrovmImage(ctx context.Context, in *lambdamicrovms.UpdateMicrovmImageInput, _ ...func(*lambdamicrovms.Options)) (*lambdamicrovms.UpdateMicrovmImageOutput, error) {
	f.record("UpdateMicrovmImage")
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f.updates = append(f.updates, in)
	if err := checkImage(in.ImageIdentifier); err != nil {
		return nil, err
	}
	if f.updating > 0 {
		return nil, &types.ValidationException{Message: aws.String("Cannot update MicroVM Image in its current state")}
	}
	if len(f.versions) >= maxVersions {
		return nil, &types.ServiceQuotaExceededException{Message: aws.String("Image " + imageARN + " has reached the maximum number of versions allowed.")}
	}
	v := f.addVersion(in.Description)
	return &lambdamicrovms.UpdateMicrovmImageOutput{ImageArn: aws.String(imageARN), ImageVersion: aws.String(v)}, nil
}

func (f *fakeAWS) PutObject(_ context.Context, in *s3.PutObjectInput, _ ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	f.record("PutObject")
	body, err := io.ReadAll(in.Body)
	if err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.puts[aws.ToString(in.Bucket)+"/"+aws.ToString(in.Key)] = body
	return &s3.PutObjectOutput{}, nil
}

// fakeAgent serves the guest agent API behind AWS's ingress headers.
type fakeAgent struct {
	ready   atomic.Bool
	mu      sync.Mutex
	execs   []map[string]any
	deploys []string
}

func (a *fakeAgent) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-aws-proxy-port") != "19080" || !strings.HasPrefix(r.Header.Get("X-aws-proxy-auth"), "token-microvm-") {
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

func harness(t *testing.T) (*Provider, *fakeAWS, *fakeAgent) {
	t.Helper()
	agent := &fakeAgent{}
	agent.ready.Store(true)
	server := httptest.NewServer(agent)
	t.Cleanup(server.Close)
	fake := newFake(server.URL)
	p := &Provider{
		cfg: Config{
			Region:           "us-east-1",
			Image:            "sbx-theia",
			Domain:           "sbx.example.com",
			Egress:           []string{"arn:aws:lambda:us-east-1:111122223333:network-connector:egress"},
			Repo:             "111122223333.dkr.ecr.us-east-1.amazonaws.com/sbx-theia",
			Bucket:           "sbx-artifacts",
			BuildRole:        "arn:aws:iam::111122223333:role/sbx-image-build",
			BaseImage:        "arn:aws:lambda:us-east-1:aws:microvm-image:al2023-1",
			BaseImageVersion: "3",
			MemoryMiB:        8192,
		},
		vms:   fake,
		s3:    fake,
		sts:   fake,
		poll:  time.Millisecond,
		ready: 2 * time.Second,
		build: 2 * time.Second,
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
		Arch:  "arm64",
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

// logs sends the default slog logger's JSON records to a buffer until the test ends.
func logs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

//----//
// TESTS FOR Capabilities (what lambda-microvm declares)
//----//

func TestCapabilitiesReportTheEightHourCap(t *testing.T) {
	p, _, _ := harness(t)
	got := p.Capabilities()
	want := provider.Capabilities{
		Isolation:      provider.IsolationVM,
		Hosting:        provider.HostingSelf,
		MemorySnapshot: true,
		AutoResume:     true,
		MaxLifetime:    8 * time.Hour,
		RawTCP:         false,
		Archs:          []string{"arm64"},
		MemoryQuota:    "AWS Service Quotas L-CD1C0CC4: ARM MicroVM memory per account and region",
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Capabilities = %+v, want %+v", got, want)
	}
}

//----//
// TESTS FOR the Provider interface (Theia's cloud cases end to end against fakes)
//----//

func TestTheiaCloudCasesThroughTheInterface(t *testing.T) {
	p, fake, agent := harness(t)
	var sbx provider.Provider = p
	ctx := context.Background()

	launched, err := sbx.Launch(ctx, theiaOptions(t))
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	id := "microvm-00000001-0000-4000-8000-000000000000"
	want := provider.Sandbox{ID: id, State: provider.StateRunning, Image: key, Arch: "arm64", Expires: started.Add(8 * time.Hour)}
	if *launched != want {
		t.Fatalf("Launch = %+v, want %+v", *launched, want)
	}
	run := fake.runs[0]
	if aws.ToString(run.ImageIdentifier) != imageARN || aws.ToString(run.ImageVersion) != "1" {
		t.Errorf("RunMicrovm image = %s:%s, want %s:1", aws.ToString(run.ImageIdentifier), aws.ToString(run.ImageVersion), imageARN)
	}
	if got := run.IngressNetworkConnectors; len(got) != 1 || got[0] != "arn:aws:lambda:us-east-1:aws:network-connector:aws-network-connector:HTTP_INGRESS" {
		t.Errorf("ingress connectors = %v", got)
	}
	if got := run.EgressNetworkConnectors; len(got) != 1 || got[0] != p.cfg.Egress[0] {
		t.Errorf("egress connectors = %v", got)
	}
	idle := run.IdlePolicy
	if aws.ToInt32(idle.MaxIdleDurationSeconds) != 900 || aws.ToInt32(idle.SuspendedDurationSeconds) != 13500 || !aws.ToBool(idle.AutoResumeEnabled) {
		t.Errorf("idle policy = %d/%d/%v, want 900/13500/true", aws.ToInt32(idle.MaxIdleDurationSeconds), aws.ToInt32(idle.SuspendedDurationSeconds), aws.ToBool(idle.AutoResumeEnabled))
	}
	if aws.ToInt32(run.MaximumDurationInSeconds) != 28800 {
		t.Errorf("maximum duration = %d, want 28800", aws.ToInt32(run.MaximumDurationInSeconds))
	}
	if len(aws.ToString(run.ClientToken)) < 32 {
		t.Errorf("client token = %q, want a fresh random token", aws.ToString(run.ClientToken))
	}
	var payload provider.LaunchConfig
	if err := json.Unmarshal([]byte(aws.ToString(run.RunHookPayload)), &payload); err != nil {
		t.Fatalf("run hook payload: %v", err)
	}
	if payload.ID != "" || payload.Domain != "sbx.example.com" || payload.Secrets["WORKOS_API_KEY"] != "sk_test_x" || payload.Env["THEIA_ENV"] != "sandbox" {
		t.Errorf("run hook payload = %+v", payload)
	}

	got, err := sbx.Get(ctx, id)
	if err != nil || *got != want {
		t.Fatalf("Get = %+v, %v; want %+v", got, err, want)
	}

	if err := sbx.Suspend(ctx, id); err != nil {
		t.Fatalf("Suspend: %v", err)
	}
	if got, _ := sbx.Get(ctx, id); got.State != provider.StateSuspended {
		t.Fatalf("state after Suspend = %q", got.State)
	}
	if err := sbx.Resume(ctx, id); err != nil {
		t.Fatalf("Resume: %v", err)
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
	if err := sbx.Deploy(ctx, "microvm-99999999-0000-4000-8000-000000000000", "abc123", strings.NewReader("tarball"), io.Discard); !errors.As(err, new(*provider.NotFoundError)) {
		t.Errorf("Deploy to a missing sandbox = %v, want not found", err)
	}

	route, err := sbx.Route(ctx, id, 4443)
	if err != nil {
		t.Fatalf("Route: %v", err)
	}
	wsURL := "ws" + strings.TrimPrefix(fake.endpoint, "http") + "/tcp/4443"
	if route.Endpoint != wsURL || route.Header.Get("X-aws-proxy-port") != "19080" || route.Header.Get("X-aws-proxy-auth") != "token-"+id+"-19080" {
		t.Errorf("Route = %+v, want %s with a token scoped to 19080", route, wsURL)
	}

	second, err := sbx.Launch(ctx, theiaOptions(t))
	if err != nil {
		t.Fatalf("second Launch: %v", err)
	}
	if err := fake.setState(second.ID, types.MicrovmStateTerminated); err != nil {
		t.Fatal(err)
	}
	list, err := sbx.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(list) != 1 || list[0].ID != id || list[0].Image != key || list[0].State != provider.StateRunning {
		t.Fatalf("List = %+v, want only the live sandbox %s", list, id)
	}

	if err := sbx.Terminate(ctx, id); err != nil {
		t.Fatalf("Terminate: %v", err)
	}
	if err := sbx.Terminate(ctx, id); err != nil {
		t.Fatalf("second Terminate: %v", err)
	}
	if err := sbx.Terminate(ctx, "microvm-99999999-0000-4000-8000-000000000000"); err != nil {
		t.Fatalf("Terminate of a missing sandbox: %v", err)
	}
	if len(fake.terminated) != 1 || fake.terminated[0] != id {
		t.Fatalf("TerminateMicrovm calls = %v, want one for %s", fake.terminated, id)
	}
	if n := strings.Count(strings.Join(fake.calls, " "), "GetCallerIdentity"); n != 1 {
		t.Errorf("GetCallerIdentity called %d times, want the account resolved once", n)
	}
}

func TestAnAccountLookupFailureIsTheOperationsError(t *testing.T) {
	ctx := context.Background()
	for op, call := range map[string]func(*Provider) error{
		"publish": func(p *Provider) error { return p.Publish(ctx, key, "arm64") },
		"launch":  func(p *Provider) error { _, err := p.Launch(ctx, theiaOptions(t)); return err },
		"list":    func(p *Provider) error { _, err := p.List(ctx); return err },
	} {
		p, fake, _ := harness(t)
		fake.identityErr = &smithy.GenericAPIError{Code: "ExpiredToken", Message: "The security token included in the request is expired"}
		got := providerError(t, call(p))
		if got.Op != op || got.Code != "ExpiredToken" || !strings.Contains(got.Error(), "expired") {
			t.Errorf("%s error = %+v, want the %s op with STS's code and message", op, got, op)
		}
	}
}

func TestPolicyDefaultsAndLifetimeCap(t *testing.T) {
	p, fake, _ := harness(t)
	opts := theiaOptions(t)
	opts.Spec.Policy = spec.Policy{}
	if _, err := p.Launch(context.Background(), opts); err != nil {
		t.Fatalf("Launch: %v", err)
	}
	run := fake.runs[0]
	if aws.ToInt32(run.IdlePolicy.MaxIdleDurationSeconds) != 900 || aws.ToInt32(run.IdlePolicy.SuspendedDurationSeconds) != 13500 || aws.ToInt32(run.MaximumDurationInSeconds) != 28800 {
		t.Errorf("defaults = %d/%d/%d, want 900/13500/28800", aws.ToInt32(run.IdlePolicy.MaxIdleDurationSeconds), aws.ToInt32(run.IdlePolicy.SuspendedDurationSeconds), aws.ToInt32(run.MaximumDurationInSeconds))
	}

	p, fake, _ = harness(t)
	opts.Spec.Policy = spec.Policy{MaxLifetime: 9 * time.Hour}
	_, err := p.Launch(context.Background(), opts)
	if !strings.Contains(fmt.Sprint(err), "8h0m0s") || len(fake.calls) != 0 {
		t.Fatalf("Launch past the cap = %v after %v, want a refusal naming 8h0m0s before any AWS call", err, fake.calls)
	}
}

func TestLaunchSendsTheSpecPolicy(t *testing.T) {
	p, fake, _ := harness(t)
	opts := theiaOptions(t)
	opts.Spec.Policy = spec.Policy{Idle: 5 * time.Minute, SuspendedTTL: time.Hour, MaxLifetime: 2 * time.Hour}
	if _, err := p.Launch(context.Background(), opts); err != nil {
		t.Fatalf("Launch: %v", err)
	}
	run := fake.runs[0]
	if aws.ToInt32(run.IdlePolicy.MaxIdleDurationSeconds) != 300 || aws.ToInt32(run.IdlePolicy.SuspendedDurationSeconds) != 3600 || aws.ToInt32(run.MaximumDurationInSeconds) != 7200 {
		t.Errorf("policy = %d/%d/%d, want 300/3600/7200", aws.ToInt32(run.IdlePolicy.MaxIdleDurationSeconds), aws.ToInt32(run.IdlePolicy.SuspendedDurationSeconds), aws.ToInt32(run.MaximumDurationInSeconds))
	}
}

func TestGetRefusesMissingAndForeignMicroVMs(t *testing.T) {
	p, fake, _ := harness(t)
	fake.vms["microvm-foreign"] = &lambdamicrovms.GetMicrovmOutput{
		MicrovmId: aws.String("microvm-foreign"), ImageArn: aws.String("arn:aws:lambda:us-east-1:111122223333:microvm-image:other"),
		ImageVersion: aws.String("1"), State: types.MicrovmStateRunning,
	}
	for _, id := range []string{"microvm-missing", "microvm-foreign"} {
		_, err := p.Get(context.Background(), id)
		var missing *provider.NotFoundError
		if !errors.As(err, &missing) || missing.ID != id {
			t.Errorf("Get(%s) error = %v, want a *provider.NotFoundError", id, err)
		}
	}
}

func TestRouteOfAMicroVMEndingBetweenCallsIsNotFound(t *testing.T) {
	p, fake, _ := harness(t)
	fake.vms["microvm-ending"] = &lambdamicrovms.GetMicrovmOutput{
		MicrovmId: aws.String("microvm-ending"), ImageArn: aws.String(imageARN),
		ImageVersion: aws.String("1"), Endpoint: aws.String(fake.endpoint), State: types.MicrovmStateRunning,
	}
	fake.tokenErr = notFound()
	_, err := p.Route(context.Background(), "microvm-ending", 4443)
	var missing *provider.NotFoundError
	if !errors.As(err, &missing) || missing.ID != "microvm-ending" {
		t.Errorf("Route error = %v, want a *provider.NotFoundError", err)
	}
}

//----//
// TESTS FOR Launch (the run hook payload, AWS refusals, retry and cleanup)
//----//

func TestLaunchRefusesAnOversizedRunHookPayloadBeforeAnyAWSCall(t *testing.T) {
	p, fake, _ := harness(t)
	opts := theiaOptions(t)
	opts.Secrets["WORKOS_API_KEY"] = strings.Repeat("x", 4097)
	_, err := p.Launch(context.Background(), opts)
	if !strings.Contains(fmt.Sprint(err), "4096") || len(fake.calls) != 0 {
		t.Fatalf("Launch = %v after %v, want a 4096-byte refusal before any AWS call", err, fake.calls)
	}
}

func TestLaunchRefusesWrongSecretsAndArchBeforeAnyAWSCall(t *testing.T) {
	p, fake, _ := harness(t)
	opts := theiaOptions(t)
	delete(opts.Secrets, "WORKOS_CLIENT_ID")
	if _, err := p.Launch(context.Background(), opts); err == nil {
		t.Errorf("Launch with a missing secret succeeded")
	}
	opts = theiaOptions(t)
	opts.Arch = "amd64"
	if _, err := p.Launch(context.Background(), opts); err == nil {
		t.Errorf("Launch on amd64 succeeded")
	}
	if len(fake.calls) != 0 {
		t.Fatalf("AWS calls = %v, want none", fake.calls)
	}
}

func TestLaunchOfAnUnpublishedKeyNamesTheKey(t *testing.T) {
	p, fake, _ := harness(t)
	opts := theiaOptions(t)
	opts.Image = otherKey
	_, err := p.Launch(context.Background(), opts)
	if !strings.Contains(fmt.Sprint(err), string(otherKey)) || len(fake.runs) != 0 {
		t.Fatalf("Launch = %v with %d runs, want an error naming the unpublished key and no run", err, len(fake.runs))
	}
}

func TestQuotaRefusalSurfacesAWSReason(t *testing.T) {
	p, fake, _ := harness(t)
	reason := "You have exceeded the ARM MicroVM memory quota for this account."
	fake.runErr = &types.ServiceQuotaExceededException{Message: aws.String(reason), QuotaCode: aws.String("L-CD1C0CC4")}
	_, err := p.Launch(context.Background(), theiaOptions(t))
	got := providerError(t, err)
	if got.Code != "ServiceQuotaExceededException" || got.Message != reason || !strings.Contains(err.Error(), reason) {
		t.Fatalf("error = %+v (%v), want AWS's code and reason", got, err)
	}
	var quota *types.ServiceQuotaExceededException
	if !errors.As(err, &quota) {
		t.Errorf("error does not keep the AWS cause")
	}
}

func TestLaunchRetriesOnceOnInternalServiceError(t *testing.T) {
	out := logs(t)
	p, fake, _ := harness(t)
	fake.onRun = func(n int, vm *lambdamicrovms.GetMicrovmOutput) {
		if n == 1 {
			vm.State, vm.StateReason = types.MicrovmStateTerminated, aws.String("Internal service error.")
		}
	}
	got, err := p.Launch(context.Background(), theiaOptions(t))
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	if len(fake.runs) != 2 || got.ID != "microvm-00000002-0000-4000-8000-000000000000" {
		t.Fatalf("runs = %d, sandbox %s; want the second launch", len(fake.runs), got.ID)
	}
	if !strings.Contains(out.String(), `"microvm_id":"microvm-00000001-0000-4000-8000-000000000000","reason":"Internal service error."`) {
		t.Errorf("logs = %s, want the ended MicroVM's id and reason", out)
	}

	p, fake, _ = harness(t)
	fake.onRun = func(_ int, vm *lambdamicrovms.GetMicrovmOutput) {
		vm.State, vm.StateReason = types.MicrovmStateTerminated, aws.String("Internal service error.")
	}
	_, err = p.Launch(context.Background(), theiaOptions(t))
	if !strings.Contains(fmt.Sprint(err), "Internal service error.") || len(fake.runs) != 2 {
		t.Fatalf("Launch = %v after %d runs, want AWS's reason after exactly two", err, len(fake.runs))
	}
}

func TestLaunchDoesNotRetryOtherEndings(t *testing.T) {
	p, fake, _ := harness(t)
	fake.onRun = func(_ int, vm *lambdamicrovms.GetMicrovmOutput) {
		vm.State, vm.StateReason = types.MicrovmStateTerminating, aws.String("Run hook failed.")
	}
	_, err := p.Launch(context.Background(), theiaOptions(t))
	if !strings.Contains(fmt.Sprint(err), "Run hook failed.") || len(fake.runs) != 1 {
		t.Fatalf("Launch = %v after %d runs, want AWS's reason after one", err, len(fake.runs))
	}
}

func TestLaunchTerminatesAMicroVMThatNeverGetsReady(t *testing.T) {
	out := logs(t)
	p, fake, agent := harness(t)
	agent.ready.Store(false)
	p.ready = 50 * time.Millisecond
	_, err := p.Launch(context.Background(), theiaOptions(t))
	if err == nil {
		t.Fatal("Launch succeeded with an agent that is never ready")
	}
	if len(fake.terminated) != 1 || fake.terminated[0] != "microvm-00000001-0000-4000-8000-000000000000" {
		t.Fatalf("terminated = %v, want the launched MicroVM", fake.terminated)
	}
	if !strings.Contains(out.String(), `"microvm_id":"microvm-00000001-0000-4000-8000-000000000000","error":"lambda-microvm launch microvm-00000001`) {
		t.Errorf("logs = %s, want the terminated MicroVM's id and the launch error", out)
	}

	p, fake, agent = harness(t)
	agent.ready.Store(false)
	ctx, cancel := context.WithCancel(context.Background())
	fake.onRun = func(int, *lambdamicrovms.GetMicrovmOutput) {
		go func() { time.Sleep(20 * time.Millisecond); cancel() }()
	}
	_, err = p.Launch(ctx, theiaOptions(t))
	if !errors.Is(err, context.Canceled) || len(fake.terminated) != 1 {
		t.Fatalf("cancelled Launch = %v, terminated %v; want context.Canceled and the MicroVM terminated", err, fake.terminated)
	}
}

func TestLaunchWaitsForRunningAsWellAsTheAgentsReady(t *testing.T) {
	for _, tc := range []struct {
		name        string
		pendingAuth bool
	}{
		{name: "a restored snapshot's agent answers ready while PENDING", pendingAuth: true},
		{name: "AWS refuses ingress tokens while PENDING"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, fake, _ := harness(t)
			fake.pending, fake.pendingAuth = 3, tc.pendingAuth
			got, err := p.Launch(context.Background(), theiaOptions(t))
			if err != nil || got.State != provider.StateRunning || len(fake.terminated) != 0 {
				t.Fatalf("Launch = %+v, %v, terminated %v; want the sandbox once RUNNING, nothing terminated", got, err, fake.terminated)
			}
			if gets := strings.Count(strings.Join(fake.calls, " "), "GetMicrovm"); gets < 4 {
				t.Errorf("GetMicrovm called %d times, want the wait to outlast the 3 PENDING reads", gets)
			}
		})
	}

	p, fake, _ := harness(t)
	fake.pending = 1 << 30
	p.ready = 50 * time.Millisecond
	_, err := p.Launch(context.Background(), theiaOptions(t))
	if !strings.Contains(fmt.Sprint(err), "The MicroVM is not running.") || len(fake.terminated) != 1 {
		t.Fatalf("Launch of a MicroVM stuck in PENDING = %v, terminated %v; want the token refusal named and the MicroVM terminated", err, fake.terminated)
	}
}

//----//
// TESTS FOR recreate-on-expiry (provider.Recreate over lambda-microvm)
//----//

func TestRecreateAfterTheEightHourCapRelaunchesTheSameImageKey(t *testing.T) {
	p, fake, _ := harness(t)
	ctx := context.Background()
	old, err := p.Launch(ctx, theiaOptions(t))
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	fake.vms[old.ID].State = types.MicrovmStateTerminated
	fake.vms[old.ID].StateReason = aws.String("The MicroVM reached its maximum duration.")
	expired, err := p.Get(ctx, old.ID)
	if err != nil || expired.State != provider.StateTerminated || expired.Image != key || !expired.Expires.Equal(started.Add(8*time.Hour)) {
		t.Fatalf("Get after expiry = %+v, %v", expired, err)
	}
	opts := theiaOptions(t)
	opts.Image = otherKey
	fresh, err := provider.Recreate(ctx, p, *expired, opts)
	if err != nil {
		t.Fatalf("Recreate: %v", err)
	}
	if fresh.Image != key || fresh.ID == old.ID || aws.ToString(fake.runs[1].ImageVersion) != "1" {
		t.Fatalf("Recreate = %+v on version %s, want a new sandbox on %s", fresh, aws.ToString(fake.runs[1].ImageVersion), key)
	}
	if len(fake.terminated) != 0 {
		t.Fatalf("terminated = %v, want nothing: the expired MicroVM had already ended", fake.terminated)
	}
}

func TestRecreateNearTheCapTerminatesTheOldSandbox(t *testing.T) {
	p, fake, _ := harness(t)
	ctx := context.Background()
	old, err := p.Launch(ctx, theiaOptions(t))
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	if _, err := provider.Recreate(ctx, p, *old, theiaOptions(t)); err != nil {
		t.Fatalf("Recreate: %v", err)
	}
	if len(fake.terminated) != 1 || fake.terminated[0] != old.ID {
		t.Fatalf("terminated = %v, want %s", fake.terminated, old.ID)
	}
}

//----//
// TESTS FOR Publish (an OCI image to a MicroVM image version)
//----//

func TestPublishIsACacheHitForAnActiveVersion(t *testing.T) {
	p, fake, _ := harness(t)
	fake.versions = append([]types.MicrovmImageVersionSummary{version("0", otherKey, types.MicrovmImageVersionStateSuccessful)}, fake.versions...)
	if err := p.Publish(context.Background(), key, "arm64"); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	for _, call := range fake.calls {
		if call != "GetCallerIdentity" && call != "ListMicrovmImageVersions" {
			t.Fatalf("calls = %v, want only the account lookup and the version listing", fake.calls)
		}
	}
}

func TestPublishAwaitsAVersionOfTheKeyThatIsStillBuilding(t *testing.T) {
	for _, state := range []types.MicrovmImageVersionState{types.MicrovmImageVersionStatePending, types.MicrovmImageVersionStateInProgress} {
		p, fake, _ := harness(t)
		fake.versions = []types.MicrovmImageVersionSummary{version("1", otherKey, types.MicrovmImageVersionStateFailed), version("2", key, state)}
		fake.buildStates = []types.MicrovmImageVersionState{types.MicrovmImageVersionStateInProgress, types.MicrovmImageVersionStateSuccessful}
		if err := p.Publish(context.Background(), key, "arm64"); err != nil {
			t.Fatalf("Publish with version 2 %s: %v", state, err)
		}
		if len(fake.creates) != 0 || len(fake.updates) != 0 || len(fake.puts) != 0 || len(fake.deleted) != 0 || fake.versions[1].State != types.MicrovmImageVersionStateSuccessful {
			t.Fatalf("Publish with version 2 %s: creates %d, updates %d, puts %d, deleted %v, version 2 %s; want version 2 awaited, nothing built and nothing deleted", state, len(fake.creates), len(fake.updates), len(fake.puts), fake.deleted, fake.versions[1].State)
		}
	}
}

func TestPublishCreatesTheImageFromTheBuiltOCIImage(t *testing.T) {
	p, fake, _ := harness(t)
	fake.imageExists = false
	fake.versions = nil
	fake.buildStates = []types.MicrovmImageVersionState{types.MicrovmImageVersionStateInProgress, types.MicrovmImageVersionStateSuccessful}
	if err := p.Publish(context.Background(), key, "arm64"); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	object := "sbx-artifacts/sbx/" + string(key) + ".zip"
	archive, err := zip.NewReader(bytes.NewReader(fake.puts[object]), int64(len(fake.puts[object])))
	if err != nil || len(archive.File) != 1 || archive.File[0].Name != "Dockerfile" {
		t.Fatalf("artifact %s = %v, %v; want a zip holding one Dockerfile", object, archive, err)
	}
	r, _ := archive.File[0].Open()
	dockerfile, _ := io.ReadAll(r)
	if want := "FROM " + p.cfg.Repo + ":" + string(key) + "-arm64\n" + `ENTRYPOINT ["/usr/local/bin/sbx-agent", "--hooks", "lambda-microvm", "/sbx/sbx.toml"]` + "\n"; string(dockerfile) != want {
		t.Errorf("Dockerfile = %q, want %q", dockerfile, want)
	}
	if len(fake.creates) != 1 || len(fake.updates) != 0 {
		t.Fatalf("creates %d, updates %d; want one create", len(fake.creates), len(fake.updates))
	}
	in := fake.creates[0]
	uri, _ := in.CodeArtifact.(*types.CodeArtifactMemberUri)
	if aws.ToString(in.Name) != "sbx-theia" || aws.ToString(in.Description) != string(key) || uri == nil || uri.Value != "s3://"+object {
		t.Errorf("CreateMicrovmImage = name %s, description %s, artifact %v", aws.ToString(in.Name), aws.ToString(in.Description), in.CodeArtifact)
	}
	if aws.ToString(in.BaseImageArn) != p.cfg.BaseImage || aws.ToString(in.BaseImageVersion) != "3" || aws.ToString(in.BuildRoleArn) != p.cfg.BuildRole {
		t.Errorf("CreateMicrovmImage base/role = %s %s %s", aws.ToString(in.BaseImageArn), aws.ToString(in.BaseImageVersion), aws.ToString(in.BuildRoleArn))
	}
	if len(in.CpuConfigurations) != 1 || in.CpuConfigurations[0].Architecture != types.ArchitectureArm64 || aws.ToInt32(in.Resources[0].MinimumMemoryInMiB) != 8192 {
		t.Errorf("CreateMicrovmImage cpu/memory = %v %v", in.CpuConfigurations, in.Resources)
	}
	hooks := in.Hooks
	if aws.ToInt32(hooks.Port) != 19080 || hooks.MicrovmHooks.Run != types.HookStateEnabled || hooks.MicrovmImageHooks.Ready != types.HookStateEnabled {
		t.Errorf("hooks = %+v", hooks)
	}
	if len(aws.ToString(in.ClientToken)) < 32 {
		t.Errorf("client token = %q", aws.ToString(in.ClientToken))
	}
}

func TestImageReadyHookUsesTheMaximumTimeout(t *testing.T) {
	p, fake, _ := harness(t)
	fake.imageExists = false
	fake.versions = nil
	fake.buildStates = []types.MicrovmImageVersionState{types.MicrovmImageVersionStateSuccessful}
	if err := p.Publish(context.Background(), key, "arm64"); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if got := aws.ToInt32(fake.creates[0].Hooks.MicrovmImageHooks.ReadyTimeoutInSeconds); got != 3600 {
		t.Errorf("ReadyTimeoutInSeconds = %d, want 3600", got)
	}
}

func TestPublishUpdatesAnExistingImageAndReportsAFailedBuild(t *testing.T) {
	p, fake, _ := harness(t)
	fake.versions = []types.MicrovmImageVersionSummary{version("1", otherKey, types.MicrovmImageVersionStateSuccessful)}
	fake.buildStates = []types.MicrovmImageVersionState{types.MicrovmImageVersionStateFailed}
	fake.buildReason = "Ready hook timed out."
	err := p.Publish(context.Background(), key, "arm64")
	if len(fake.updates) != 1 || len(fake.creates) != 0 {
		t.Fatalf("updates %d, creates %d; want one update", len(fake.updates), len(fake.creates))
	}
	if got := providerError(t, err); !strings.Contains(got.Error(), "Ready hook timed out.") {
		t.Fatalf("Publish error = %v, want the build's state reason", err)
	}
}

// published is n usable versions of keys key-1 to key-n, oldest first.
func published(n int) []types.MicrovmImageVersionSummary {
	var versions []types.MicrovmImageVersionSummary
	for i := 1; i <= n; i++ {
		versions = append(versions, version(strconv.Itoa(i), build.ImageKey(fmt.Sprintf("key-%d", i)), types.MicrovmImageVersionStateSuccessful))
	}
	return versions
}

func TestPublishSucceedsWhenTheImageHoldsAsManyVersionsAsAWSAllows(t *testing.T) {
	p, fake, _ := harness(t)
	fake.versions = published(maxVersions)
	fake.buildStates = []types.MicrovmImageVersionState{types.MicrovmImageVersionStateSuccessful}
	if err := p.Publish(context.Background(), key, "arm64"); err != nil {
		t.Fatalf("Publish to an image with %d versions: %v", maxVersions, err)
	}
}

func TestPublishKeepsTheNewestTenUsableVersions(t *testing.T) {
	p, fake, _ := harness(t)
	failed := []int{1, 8, 15, 21, 29, 45}
	fake.versions = nil
	for i := range 50 {
		n, state := i*7%50+1, types.MicrovmImageVersionStateSuccessful
		if slices.Contains(failed, n) {
			state = types.MicrovmImageVersionStateFailed
		}
		fake.versions = append(fake.versions, version(fmt.Sprintf("%d.0", n), otherKey, state))
	}
	fake.buildStates = []types.MicrovmImageVersionState{types.MicrovmImageVersionStateSuccessful}
	if err := p.Publish(context.Background(), key, "arm64"); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	var want []string
	for n := 1; n <= 39; n++ {
		want = append(want, fmt.Sprintf("%d.0", n))
	}
	want = append(want, "45.0")
	if !slices.Equal(fake.deleted, want) {
		t.Errorf("deleted %v, want %v, oldest first", fake.deleted, want)
	}
	if n := len(fake.versions); n != 11 || aws.ToString(fake.versions[n-1].Description) != string(key) {
		t.Errorf("%d versions left, want the newest 10 usable ones and the new one", n)
	}
}

func TestPublishKeepsVersionsThatLiveSandboxesUse(t *testing.T) {
	p, fake, _ := harness(t)
	fake.versions = published(14)
	for v, state := range map[string]types.MicrovmState{
		"1":  types.MicrovmStateRunning,
		"2":  types.MicrovmStateSuspended,
		"3":  types.MicrovmStateTerminated,
		"14": types.MicrovmStateRunning,
	} {
		fake.ids = append(fake.ids, v)
		fake.vms[v] = &lambdamicrovms.GetMicrovmOutput{MicrovmId: aws.String(v), ImageArn: aws.String(imageARN), ImageVersion: aws.String(v), State: state}
	}
	fake.buildStates = []types.MicrovmImageVersionState{types.MicrovmImageVersionStateSuccessful}
	if err := p.Publish(context.Background(), key, "arm64"); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	if want := []string{"3", "4"}; !slices.Equal(fake.deleted, want) {
		t.Errorf("deleted %v, want %v: 1 and 2 are in use, 3's sandbox has ended, and 14 takes one of the ten places", fake.deleted, want)
	}
}

func TestPublishDeletesAnOldVersionOnlyInAStateItKnowsIsFinished(t *testing.T) {
	inactive := version("1", otherKey, types.MicrovmImageVersionStateSuccessful)
	inactive.Status = types.MicrovmImageVersionStatusInactive
	inactive.CreatedAt = aws.Time(started.Add(100 * time.Hour))
	for _, tc := range []struct {
		name string
		old  types.MicrovmImageVersionSummary
		goes bool
	}{
		{name: "delete failed", old: version("1", otherKey, types.MicrovmImageVersionStateDeleteFailed), goes: true},
		{name: "inactive, though the newest", old: inactive, goes: true},
		{name: "pending", old: version("1", otherKey, types.MicrovmImageVersionStatePending)},
		{name: "in progress", old: version("1", otherKey, types.MicrovmImageVersionStateInProgress)},
		{name: "a state sbx does not know", old: version("1", otherKey, "ARCHIVING")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, fake, _ := harness(t)
			fake.versions = append([]types.MicrovmImageVersionSummary{tc.old}, published(11)[1:]...)
			fake.buildStates = []types.MicrovmImageVersionState{types.MicrovmImageVersionStateSuccessful}
			if err := p.Publish(context.Background(), key, "arm64"); err != nil {
				t.Fatalf("Publish: %v", err)
			}
			if goes := slices.Equal(fake.deleted, []string{"1"}); goes != tc.goes || len(fake.deleted) > 1 {
				t.Errorf("deleted %v, want version 1 deleted: %t", fake.deleted, tc.goes)
			}
		})
	}
}

func TestPublishCarriesOnWhenOldVersionsCannotBeCleared(t *testing.T) {
	denied := &types.AccessDeniedException{Message: aws.String("The role is not authorized to do that.")}
	for _, tc := range []struct {
		name    string
		breaks  func(p *Provider, fake *fakeAWS)
		deletes int
		reason  string
		err     string
	}{
		{name: "the MicroVM listing is refused", breaks: func(_ *Provider, fake *fakeAWS) { fake.listVMsErr = denied }, deletes: 0, reason: "AccessDeniedException: The role is not authorized to do that."},
		{name: "a delete is refused", breaks: func(_ *Provider, fake *fakeAWS) { fake.deleteErr = denied }, deletes: 1, reason: "AccessDeniedException: The role is not authorized to do that."},
		{name: "the image stays UPDATING", breaks: func(p *Provider, fake *fakeAWS) { p.ready, fake.settle = 20*time.Millisecond, 1<<30 }, deletes: 1, reason: "still UPDATING", err: "Cannot update MicroVM Image in its current state"},
		{name: "an accepted delete fails", breaks: func(_ *Provider, fake *fakeAWS) { fake.deleteFails = "The version could not be deleted." }, deletes: 1, reason: "DELETE_FAILED: The version could not be deleted."},
		{name: "reading the image is refused", breaks: func(_ *Provider, fake *fakeAWS) {
			fake.settle, fake.pollImage = 0, func(context.Context) error { return denied }
		}, deletes: 1, reason: "AccessDeniedException: The role is not authorized to do that."},
		{name: "reading the image hangs", breaks: func(p *Provider, fake *fakeAWS) {
			p.ready, fake.settle = 20*time.Millisecond, 0
			fake.pollImage = func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }
		}, deletes: 1, reason: "context deadline exceeded"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out := logs(t)
			p, fake, _ := harness(t)
			fake.versions = published(13)
			fake.buildStates = []types.MicrovmImageVersionState{types.MicrovmImageVersionStateSuccessful}
			tc.breaks(p, fake)
			err := p.Publish(context.Background(), key, "arm64")
			if tc.err == "" && err != nil || tc.err != "" && !strings.Contains(fmt.Sprint(err), tc.err) {
				t.Errorf("Publish = %v, want %q", err, tc.err)
			}
			deletes := 0
			for _, call := range fake.calls {
				if call == "DeleteMicrovmImageVersion" {
					deletes++
				}
			}
			if deletes != tc.deletes || len(fake.updates) != 1 {
				t.Errorf("%d delete calls and %d updates, want %d and 1", deletes, len(fake.updates), tc.deletes)
			}
			if strings.Count(out.String(), "\n") != 1 || !strings.Contains(out.String(), `"level":"WARN"`) || !strings.Contains(out.String(), tc.reason) {
				t.Errorf("logs = %s, want one warning with %q", out, tc.reason)
			}
		})
	}
}

func TestPublishCancelledWhileClearingReturnsAtOnce(t *testing.T) {
	out := logs(t)
	p, fake, _ := harness(t)
	fake.versions = published(13)
	fake.settle = 1 << 30
	p.ready = time.Minute
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	begun := time.Now()
	if err := p.Publish(ctx, key, "arm64"); !errors.Is(err, context.DeadlineExceeded) || time.Since(begun) > 10*time.Second {
		t.Fatalf("Publish = %v after %s, want the caller's deadline at once", err, time.Since(begun))
	}
	if len(fake.deleted) != 1 || len(fake.updates) != 0 {
		t.Errorf("deleted %v, updates %d; want one delete and no update", fake.deleted, len(fake.updates))
	}
	if want := "image still UPDATING after deleting version 1: context deadline exceeded"; !strings.Contains(out.String(), want) {
		t.Errorf("logs = %s, want %q", out, want)
	}
}

func TestPublishRefusesAnArchitectureItCannotRun(t *testing.T) {
	p, fake, _ := harness(t)
	if err := p.Publish(context.Background(), key, "amd64"); err == nil || len(fake.calls) != 0 {
		t.Fatalf("Publish amd64 = %v after %v, want a refusal before any AWS call", err, fake.calls)
	}
}

//----//
// TESTS FOR New (configuration checks)
//----//

func TestNewChecksTheConfig(t *testing.T) {
	t.Setenv("AWS_CONFIG_FILE", t.TempDir()+"/none")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", t.TempDir()+"/none")
	t.Setenv("AWS_PROFILE", "")
	good := Config{Region: "us-east-1", Image: "sbx-theia", Domain: "sbx.example.com"}
	p, err := New(context.Background(), good)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if p.build <= time.Hour {
		t.Errorf("build wait = %s; want past the ready hook's 3600 s so a build that uses it all can finish", p.build)
	}
	for _, bad := range []Config{
		{Region: "us-east-1", Image: "sbx theia", Domain: "sbx.example.com"},
		{Region: "us-east-1", Image: strings.Repeat("a", 65), Domain: "sbx.example.com"},
		{Region: "us-east-1", Image: "sbx-theia"},
		{Image: "sbx-theia", Domain: "sbx.example.com"},
	} {
		if _, err := New(context.Background(), bad); err == nil {
			t.Errorf("New(%+v) succeeded", bad)
		}
	}
}
