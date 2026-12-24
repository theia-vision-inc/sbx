// Package lambdamicrovm runs sandboxes as AWS Lambda MicroVMs in your own account: arm64 only, each image
// version a memory snapshot, suspended when idle and resumed by AWS on traffic, for at most eight hours.
package lambdamicrovm

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/lambdamicrovms"
	"github.com/aws/aws-sdk-go-v2/service/lambdamicrovms/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sts"
	"github.com/aws/smithy-go"
	"github.com/theia-vision-inc/sbx/agent"
	"github.com/theia-vision-inc/sbx/build"
	"github.com/theia-vision-inc/sbx/provider"
)

const (
	name             = "lambda-microvm"
	arch             = "arm64"
	agentPort        = 19080
	maxPayload       = 4096
	maxLifetime      = 8 * time.Hour
	defaultIdle      = 15 * time.Minute
	defaultSuspended = 13500 * time.Second
	readyHook        = 3600 * time.Second
	keptVersions     = 10
	internalError    = "Internal service error."
)

var imageName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// Config is the CLI config's [providers.lambda-microvm] table: the AWS resources used, the publish ones only to publish.
type Config struct {
	Region           string   `toml:"region"`
	Image            string   `toml:"image"`
	Domain           string   `toml:"domain"`
	Egress           []string `toml:"egress"`
	Repo             string   `toml:"repo"`
	Bucket           string   `toml:"bucket"`
	BuildRole        string   `toml:"build_role"`
	BaseImage        string   `toml:"base_image"`
	BaseImageVersion string   `toml:"base_image_version"`
	MemoryMiB        int32    `toml:"memory_mib"`
}

type microvmAPI interface {
	RunMicrovm(ctx context.Context, in *lambdamicrovms.RunMicrovmInput, opts ...func(*lambdamicrovms.Options)) (*lambdamicrovms.RunMicrovmOutput, error)
	GetMicrovm(ctx context.Context, in *lambdamicrovms.GetMicrovmInput, opts ...func(*lambdamicrovms.Options)) (*lambdamicrovms.GetMicrovmOutput, error)
	ListMicrovms(ctx context.Context, in *lambdamicrovms.ListMicrovmsInput, opts ...func(*lambdamicrovms.Options)) (*lambdamicrovms.ListMicrovmsOutput, error)
	TerminateMicrovm(ctx context.Context, in *lambdamicrovms.TerminateMicrovmInput, opts ...func(*lambdamicrovms.Options)) (*lambdamicrovms.TerminateMicrovmOutput, error)
	SuspendMicrovm(ctx context.Context, in *lambdamicrovms.SuspendMicrovmInput, opts ...func(*lambdamicrovms.Options)) (*lambdamicrovms.SuspendMicrovmOutput, error)
	ResumeMicrovm(ctx context.Context, in *lambdamicrovms.ResumeMicrovmInput, opts ...func(*lambdamicrovms.Options)) (*lambdamicrovms.ResumeMicrovmOutput, error)
	CreateMicrovmAuthToken(ctx context.Context, in *lambdamicrovms.CreateMicrovmAuthTokenInput, opts ...func(*lambdamicrovms.Options)) (*lambdamicrovms.CreateMicrovmAuthTokenOutput, error)
	ListMicrovmImageVersions(ctx context.Context, in *lambdamicrovms.ListMicrovmImageVersionsInput, opts ...func(*lambdamicrovms.Options)) (*lambdamicrovms.ListMicrovmImageVersionsOutput, error)
	GetMicrovmImageVersion(ctx context.Context, in *lambdamicrovms.GetMicrovmImageVersionInput, opts ...func(*lambdamicrovms.Options)) (*lambdamicrovms.GetMicrovmImageVersionOutput, error)
	DeleteMicrovmImageVersion(ctx context.Context, in *lambdamicrovms.DeleteMicrovmImageVersionInput, opts ...func(*lambdamicrovms.Options)) (*lambdamicrovms.DeleteMicrovmImageVersionOutput, error)
	GetMicrovmImage(ctx context.Context, in *lambdamicrovms.GetMicrovmImageInput, opts ...func(*lambdamicrovms.Options)) (*lambdamicrovms.GetMicrovmImageOutput, error)
	CreateMicrovmImage(ctx context.Context, in *lambdamicrovms.CreateMicrovmImageInput, opts ...func(*lambdamicrovms.Options)) (*lambdamicrovms.CreateMicrovmImageOutput, error)
	UpdateMicrovmImage(ctx context.Context, in *lambdamicrovms.UpdateMicrovmImageInput, opts ...func(*lambdamicrovms.Options)) (*lambdamicrovms.UpdateMicrovmImageOutput, error)
}

type s3API interface {
	PutObject(ctx context.Context, in *s3.PutObjectInput, opts ...func(*s3.Options)) (*s3.PutObjectOutput, error)
}

type stsAPI interface {
	GetCallerIdentity(ctx context.Context, in *sts.GetCallerIdentityInput, opts ...func(*sts.Options)) (*sts.GetCallerIdentityOutput, error)
}

// Provider is the lambda-microvm provider.
type Provider struct {
	cfg   Config
	vms   microvmAPI
	s3    s3API
	sts   stsAPI
	poll  time.Duration
	ready time.Duration
	build time.Duration
	mu    sync.Mutex
	arn   string
}

var _ provider.Provider = (*Provider)(nil)

// New returns a provider for cfg, with credentials from the AWS SDK's default chain.
func New(ctx context.Context, cfg Config) (*Provider, error) {
	switch {
	case cfg.Region == "":
		return nil, refuse("config", "", "needs an AWS region")
	case !imageName.MatchString(cfg.Image):
		return nil, refuse("config", "", "image %q must be a MicroVM image name: 1 to 64 letters, digits, - or _", cfg.Image)
	case cfg.Domain == "":
		return nil, refuse("config", "", "needs the public domain sandboxes are named under")
	}
	awsCfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(cfg.Region))
	if err != nil {
		return nil, fail("config", "", err)
	}
	return &Provider{
		cfg:   cfg,
		vms:   lambdamicrovms.NewFromConfig(awsCfg),
		s3:    s3.NewFromConfig(awsCfg),
		sts:   sts.NewFromConfig(awsCfg),
		poll:  250 * time.Millisecond,
		ready: 2 * time.Minute,
		build: readyHook + 10*time.Minute,
	}, nil
}

func fail(op, id string, err error) error {
	e := &provider.Error{Provider: name, Op: op, ID: id, Err: err}
	var api smithy.APIError
	if errors.As(err, &api) {
		e.Code, e.Message = api.ErrorCode(), api.ErrorMessage()
	}
	return e
}

func refuse(op, id, format string, args ...any) error {
	return &provider.Error{Provider: name, Op: op, ID: id, Message: fmt.Sprintf(format, args...)}
}

func missing(err error) bool {
	var notFound *types.ResourceNotFoundException
	return errors.As(err, &notFound)
}

func ending(state types.MicrovmState) bool {
	return state == types.MicrovmStateTerminating || state == types.MicrovmStateTerminated
}

func token() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}

// Capabilities reports AWS's eight-hour lifetime cap and the account quota that bounds running memory.
func (p *Provider) Capabilities() provider.Capabilities {
	return provider.Capabilities{
		Isolation:      provider.IsolationVM,
		Hosting:        provider.HostingSelf,
		MemorySnapshot: true,
		AutoResume:     true,
		MaxLifetime:    maxLifetime,
		RawTCP:         false,
		Archs:          []string{arch},
		MemoryQuota:    "AWS Service Quotas L-CD1C0CC4: ARM MicroVM memory per account and region",
	}
}

func (p *Provider) imageARN(ctx context.Context, op string) (*string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.arn == "" {
		out, err := p.sts.GetCallerIdentity(ctx, &sts.GetCallerIdentityInput{})
		if err != nil {
			return nil, fail(op, "", err)
		}
		p.arn = "arn:aws:lambda:" + p.cfg.Region + ":" + aws.ToString(out.Account) + ":microvm-image:" + p.cfg.Image
	}
	return aws.String(p.arn), nil
}

func (p *Provider) imageVersions(ctx context.Context, op string) ([]types.MicrovmImageVersionSummary, error) {
	image, err := p.imageARN(ctx, op)
	if err != nil {
		return nil, err
	}
	var items []types.MicrovmImageVersionSummary
	in := &lambdamicrovms.ListMicrovmImageVersionsInput{ImageIdentifier: image}
	for {
		out, err := p.vms.ListMicrovmImageVersions(ctx, in)
		if err != nil {
			return nil, fail(op, "", err)
		}
		items = append(items, out.Items...)
		if out.NextToken == nil {
			return items, nil
		}
		in.NextToken = out.NextToken
	}
}

func usable(v types.MicrovmImageVersionSummary) bool {
	return v.State == types.MicrovmImageVersionStateSuccessful && v.Status == types.MicrovmImageVersionStatusActive
}

func building(v types.MicrovmImageVersionSummary) bool {
	return v.State == types.MicrovmImageVersionStatePending || v.State == types.MicrovmImageVersionStateInProgress
}

func (p *Provider) version(ctx context.Context, op string, key build.ImageKey) (active, inFlight string, versions []types.MicrovmImageVersionSummary, err error) {
	versions, err = p.imageVersions(ctx, op)
	if err != nil {
		return "", "", nil, err
	}
	for _, v := range versions {
		if aws.ToString(v.Description) != string(key) {
			continue
		}
		if usable(v) {
			return aws.ToString(v.ImageVersion), "", versions, nil
		}
		if building(v) {
			inFlight = aws.ToString(v.ImageVersion)
		}
	}
	return "", inFlight, versions, nil
}

// Publish turns the builder's <Repo>:<key>-arm64 image into a MicroVM image version described by the key, unless one is active or building, clearing old versions first.
func (p *Provider) Publish(ctx context.Context, key build.ImageKey, imageArch string) error {
	if imageArch != arch {
		return refuse("publish", "", "runs %s only, not %s", arch, imageArch)
	}
	if p.cfg.Repo == "" || p.cfg.Bucket == "" || p.cfg.BuildRole == "" || p.cfg.BaseImage == "" {
		return refuse("publish", "", "needs the image repository, artifact bucket, build role and base image")
	}
	active, inFlight, versions, err := p.version(ctx, "publish", key)
	if err != nil || active != "" {
		return err
	}
	if inFlight != "" {
		return p.awaitBuild(ctx, inFlight)
	}
	dockerfile := fmt.Sprintf("FROM %s:%s-%s\nENTRYPOINT [%q, %q, %q, %q]\n", p.cfg.Repo, key, arch, build.AgentPath, "--hooks", name, build.SpecPath)
	artifact, err := dockerfileZip(dockerfile)
	if err != nil {
		return fail("publish", "", err)
	}
	object := "sbx/" + string(key) + ".zip"
	_, err = p.s3.PutObject(ctx, &s3.PutObjectInput{Bucket: aws.String(p.cfg.Bucket), Key: aws.String(object), Body: bytes.NewReader(artifact)})
	if err != nil {
		return fail("publish", "", err)
	}
	code := &types.CodeArtifactMemberUri{Value: "s3://" + p.cfg.Bucket + "/" + object}
	cpu := []types.CpuConfiguration{{Architecture: types.ArchitectureArm64}}
	var resources []types.Resources
	if p.cfg.MemoryMiB > 0 {
		resources = []types.Resources{{MinimumMemoryInMiB: aws.Int32(p.cfg.MemoryMiB)}}
	}
	hooks := &types.Hooks{
		Port:              aws.Int32(agentPort),
		MicrovmHooks:      &types.MicrovmHooks{Run: types.HookStateEnabled, RunTimeoutInSeconds: aws.Int32(60)},
		MicrovmImageHooks: &types.MicrovmImageHooks{Ready: types.HookStateEnabled, ReadyTimeoutInSeconds: aws.Int32(int32(readyHook.Seconds())), Validate: types.HookStateDisabled},
	}
	capabilities := []types.Capability{types.CapabilityAll}
	image, err := p.imageARN(ctx, "publish")
	if err != nil {
		return err
	}
	var built *string
	if len(versions) > 0 {
		if err := p.clearVersions(ctx, image, versions); err != nil {
			slog.WarnContext(ctx, "Publish stopped clearing old image versions", "image", p.cfg.Image, "error", err)
		}
		out, err := p.vms.UpdateMicrovmImage(ctx, &lambdamicrovms.UpdateMicrovmImageInput{
			ImageIdentifier: image, Description: aws.String(string(key)), ClientToken: aws.String(token()),
			BaseImageArn: aws.String(p.cfg.BaseImage), BaseImageVersion: optional(p.cfg.BaseImageVersion), BuildRoleArn: aws.String(p.cfg.BuildRole),
			CodeArtifact: code, CpuConfigurations: cpu, Resources: resources, Hooks: hooks, AdditionalOsCapabilities: capabilities,
		})
		if err != nil {
			return fail("publish", "", err)
		}
		built = out.ImageVersion
	} else {
		out, err := p.vms.CreateMicrovmImage(ctx, &lambdamicrovms.CreateMicrovmImageInput{
			Name: aws.String(p.cfg.Image), Description: aws.String(string(key)), ClientToken: aws.String(token()),
			BaseImageArn: aws.String(p.cfg.BaseImage), BaseImageVersion: optional(p.cfg.BaseImageVersion), BuildRoleArn: aws.String(p.cfg.BuildRole),
			CodeArtifact: code, CpuConfigurations: cpu, Resources: resources, Hooks: hooks, AdditionalOsCapabilities: capabilities,
		})
		if err != nil {
			return fail("publish", "", err)
		}
		built = out.ImageVersion
	}
	return p.awaitBuild(ctx, aws.ToString(built))
}

func (p *Provider) clearVersions(ctx context.Context, image *string, versions []types.MicrovmImageVersionSummary) error {
	sandboxes, err := p.List(ctx)
	if err != nil {
		return err
	}
	used := map[build.ImageKey]bool{}
	for _, s := range sandboxes {
		used[s.Image] = true
	}
	slices.SortFunc(versions, func(a, b types.MicrovmImageVersionSummary) int {
		return aws.ToTime(b.CreatedAt).Compare(aws.ToTime(a.CreatedAt))
	})
	var old []string
	kept := 0
	for _, v := range versions {
		if usable(v) && kept < keptVersions {
			kept++
			continue
		}
		switch v.State {
		case types.MicrovmImageVersionStateFailed:
			old = append(old, aws.ToString(v.ImageVersion))
		case types.MicrovmImageVersionStateSuccessful, types.MicrovmImageVersionStateDeleteFailed:
			if !used[build.ImageKey(aws.ToString(v.Description))] {
				old = append(old, aws.ToString(v.ImageVersion))
			}
		}
	}
	for _, version := range slices.Backward(old) {
		_, err := p.vms.DeleteMicrovmImageVersion(ctx, &lambdamicrovms.DeleteMicrovmImageVersionInput{ImageIdentifier: image, ImageVersion: aws.String(version)})
		if err != nil {
			return fail("publish", "", err)
		}
		if err := p.awaitDelete(ctx, image, version); err != nil {
			return err
		}
	}
	return nil
}

func (p *Provider) awaitDelete(ctx context.Context, image *string, version string) error {
	waiting, cancel := context.WithTimeout(ctx, p.ready)
	defer cancel()
	for {
		out, err := p.vms.GetMicrovmImage(waiting, &lambdamicrovms.GetMicrovmImageInput{ImageIdentifier: image})
		if err != nil {
			return fail("publish", "", err)
		}
		if out.State != types.MicrovmImageStateUpdating {
			break
		}
		if err := sleep(waiting, p.poll); err != nil {
			return &provider.Error{Provider: name, Op: "publish", Message: fmt.Sprintf("image still UPDATING %s after deleting version %s", p.ready, version), Err: err}
		}
	}
	out, err := p.vms.GetMicrovmImageVersion(waiting, &lambdamicrovms.GetMicrovmImageVersionInput{ImageIdentifier: image, ImageVersion: aws.String(version)})
	if missing(err) {
		return nil
	}
	if err != nil {
		return fail("publish", "", err)
	}
	if out.State == types.MicrovmImageVersionStateDeleteFailed {
		return refuse("publish", "", "image version %s %s: %s", version, out.State, aws.ToString(out.StateReason))
	}
	return nil
}

func optional(s string) *string {
	if s == "" {
		return nil
	}
	return aws.String(s)
}

func dockerfileZip(dockerfile string) ([]byte, error) {
	var buf bytes.Buffer
	archive := zip.NewWriter(&buf)
	w, err := archive.CreateHeader(&zip.FileHeader{Name: "Dockerfile", Method: zip.Deflate})
	if err != nil {
		return nil, err
	}
	if _, err := io.WriteString(w, dockerfile); err != nil {
		return nil, err
	}
	if err := archive.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func (p *Provider) awaitBuild(ctx context.Context, version string) error {
	image, err := p.imageARN(ctx, "publish")
	if err != nil {
		return err
	}
	deadline := time.Now().Add(p.build)
	for {
		out, err := p.vms.GetMicrovmImageVersion(ctx, &lambdamicrovms.GetMicrovmImageVersionInput{ImageIdentifier: image, ImageVersion: aws.String(version)})
		if err != nil {
			return fail("publish", "", err)
		}
		switch out.State {
		case types.MicrovmImageVersionStateSuccessful:
			if out.Status == types.MicrovmImageVersionStatusActive {
				return nil
			}
			return refuse("publish", "", "image version %s built but is %s", version, out.Status)
		case types.MicrovmImageVersionStatePending, types.MicrovmImageVersionStateInProgress:
		default:
			return refuse("publish", "", "image version %s %s: %s", version, out.State, aws.ToString(out.StateReason))
		}
		if time.Now().After(deadline) {
			return refuse("publish", "", "image version %s still building after %s; AWS carries on with it", version, p.build)
		}
		if err := sleep(ctx, p.poll); err != nil {
			return fail("publish", "", err)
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

func seconds(d, fallback time.Duration) *int32 {
	if d == 0 {
		d = fallback
	}
	return aws.Int32(int32(d / time.Second))
}

// Launch runs the published image for opts.Image and returns once the guest agent reports ready.
func (p *Provider) Launch(ctx context.Context, opts provider.LaunchOptions) (*provider.Sandbox, error) {
	if opts.Arch != arch {
		return nil, refuse("launch", "", "runs %s only, not %s", arch, opts.Arch)
	}
	policy := opts.Spec.Policy
	if policy.MaxLifetime > maxLifetime {
		return nil, refuse("launch", "", "max_lifetime %s is past AWS's cap of %s", policy.MaxLifetime, maxLifetime)
	}
	launch, err := opts.Config("", p.cfg.Domain, "")
	if err != nil {
		return nil, refuse("launch", "", "%v", err)
	}
	payload, err := json.Marshal(launch)
	if err != nil {
		return nil, fail("launch", "", err)
	}
	if len(payload) > maxPayload {
		return nil, refuse("launch", "", "launch config is %d bytes, past the run hook's %d", len(payload), maxPayload)
	}
	version, _, _, err := p.version(ctx, "launch", opts.Image)
	if err != nil {
		return nil, err
	}
	if version == "" {
		return nil, refuse("launch", "", "image %s has no active version of MicroVM image %s; publish it first", opts.Image, p.cfg.Image)
	}
	image, err := p.imageARN(ctx, "launch")
	if err != nil {
		return nil, err
	}
	in := &lambdamicrovms.RunMicrovmInput{
		ImageIdentifier:          image,
		ImageVersion:             aws.String(version),
		IngressNetworkConnectors: []string{"arn:aws:lambda:" + p.cfg.Region + ":aws:network-connector:aws-network-connector:HTTP_INGRESS"},
		EgressNetworkConnectors:  p.cfg.Egress,
		IdlePolicy: &types.IdlePolicy{
			MaxIdleDurationSeconds:   seconds(policy.Idle, defaultIdle),
			SuspendedDurationSeconds: seconds(policy.SuspendedTTL, defaultSuspended),
			AutoResumeEnabled:        aws.Bool(true),
		},
		MaximumDurationInSeconds: seconds(policy.MaxLifetime, maxLifetime),
		RunHookPayload:           aws.String(string(payload)),
	}
	for attempt := 0; ; attempt++ {
		in.ClientToken = aws.String(token())
		out, err := p.vms.RunMicrovm(ctx, in)
		if err != nil {
			return nil, fail("launch", "", err)
		}
		id := aws.ToString(out.MicrovmId)
		sandbox, reason, err := p.awaitReady(ctx, id, opts.Image)
		if reason == internalError && attempt == 0 {
			slog.WarnContext(ctx, "MicroVM ended before ready; launching another", "microvm_id", id, "reason", reason)
			continue
		}
		return sandbox, err
	}
}

func (p *Provider) awaitReady(ctx context.Context, id string, key build.ImageKey) (*provider.Sandbox, string, error) {
	waiting, cancel := context.WithTimeout(ctx, p.ready)
	defer cancel()
	var guest *agent.Client
	var last error
	for {
		vm, err := p.vms.GetMicrovm(waiting, &lambdamicrovms.GetMicrovmInput{MicrovmIdentifier: aws.String(id)})
		if err != nil {
			return nil, "", p.abandon(ctx, id, fail("launch", id, err))
		}
		if ending(vm.State) {
			reason := aws.ToString(vm.StateReason)
			return nil, reason, refuse("launch", id, "MicroVM %s before ready: %s", strings.ToLower(string(vm.State)), reason)
		}
		if guest == nil {
			guest, err = p.agent(waiting, "launch", id, aws.ToString(vm.Endpoint))
			if err != nil && vm.State != types.MicrovmStatePending {
				return nil, "", p.abandon(ctx, id, err)
			}
			last = err
		}
		if guest != nil && vm.State == types.MicrovmStateRunning {
			ready, err := guest.Ready(waiting)
			if ready {
				sandbox := p.sandbox(id, string(vm.State), key, vm.StartedAt, vm.MaximumDurationInSeconds)
				return &sandbox, "", nil
			}
			if err != nil {
				last = err
			}
		}
		if err := sleep(waiting, p.poll); err != nil {
			e := &provider.Error{Provider: name, Op: "launch", ID: id, Message: fmt.Sprintf("not ready within %s (last agent error: %v)", p.ready, last), Err: err}
			return nil, "", p.abandon(ctx, id, e)
		}
	}
}

func (p *Provider) abandon(ctx context.Context, id string, err error) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if terr := p.Terminate(cleanup, id); terr != nil {
		err = errors.Join(err, terr)
	}
	slog.WarnContext(ctx, "Launch abandoned a MicroVM that never got ready", "microvm_id", id, "error", err)
	return err
}

func (p *Provider) sandbox(id, state string, key build.ImageKey, started *time.Time, maxSeconds *int32) provider.Sandbox {
	s := provider.Sandbox{ID: id, State: strings.ToLower(state), Image: key, Arch: arch}
	if started != nil && maxSeconds != nil {
		s.Expires = started.Add(time.Duration(*maxSeconds) * time.Second)
	}
	return s
}

func (p *Provider) microvm(ctx context.Context, op, id string) (*lambdamicrovms.GetMicrovmOutput, error) {
	vm, err := p.vms.GetMicrovm(ctx, &lambdamicrovms.GetMicrovmInput{MicrovmIdentifier: aws.String(id)})
	if missing(err) {
		return nil, &provider.NotFoundError{ID: id}
	}
	if err != nil {
		return nil, fail(op, id, err)
	}
	if !strings.HasSuffix(aws.ToString(vm.ImageArn), ":microvm-image:"+p.cfg.Image) {
		return nil, &provider.NotFoundError{ID: id}
	}
	return vm, nil
}

func (p *Provider) live(ctx context.Context, op, id string) (*lambdamicrovms.GetMicrovmOutput, error) {
	vm, err := p.microvm(ctx, op, id)
	if err == nil && ending(vm.State) {
		return nil, &provider.NotFoundError{ID: id}
	}
	return vm, err
}

// Get returns the sandbox, a terminated one included while AWS still reports it.
func (p *Provider) Get(ctx context.Context, id string) (*provider.Sandbox, error) {
	vm, err := p.microvm(ctx, "get", id)
	if err != nil {
		return nil, err
	}
	version, err := p.vms.GetMicrovmImageVersion(ctx, &lambdamicrovms.GetMicrovmImageVersionInput{ImageIdentifier: vm.ImageArn, ImageVersion: vm.ImageVersion})
	if err != nil {
		return nil, fail("get", id, err)
	}
	sandbox := p.sandbox(id, string(vm.State), build.ImageKey(aws.ToString(version.Description)), vm.StartedAt, vm.MaximumDurationInSeconds)
	return &sandbox, nil
}

// List returns the image's sandboxes that are not terminating or terminated; AWS's listing gives no expiry.
func (p *Provider) List(ctx context.Context) ([]provider.Sandbox, error) {
	versions, err := p.imageVersions(ctx, "list")
	if err != nil {
		return nil, err
	}
	keys := map[string]build.ImageKey{}
	for _, v := range versions {
		keys[aws.ToString(v.ImageVersion)] = build.ImageKey(aws.ToString(v.Description))
	}
	image, err := p.imageARN(ctx, "list")
	if err != nil {
		return nil, err
	}
	sandboxes := []provider.Sandbox{}
	in := &lambdamicrovms.ListMicrovmsInput{ImageIdentifier: image}
	for {
		out, err := p.vms.ListMicrovms(ctx, in)
		if err != nil {
			return nil, fail("list", "", err)
		}
		for _, item := range out.Items {
			if !ending(item.State) {
				sandboxes = append(sandboxes, p.sandbox(aws.ToString(item.MicrovmId), string(item.State), keys[aws.ToString(item.ImageVersion)], nil, nil))
			}
		}
		if out.NextToken == nil {
			return sandboxes, nil
		}
		in.NextToken = out.NextToken
	}
}

// Suspend suspends a running sandbox.
func (p *Provider) Suspend(ctx context.Context, id string) error {
	if _, err := p.live(ctx, "suspend", id); err != nil {
		return err
	}
	if _, err := p.vms.SuspendMicrovm(ctx, &lambdamicrovms.SuspendMicrovmInput{MicrovmIdentifier: aws.String(id)}); err != nil {
		return fail("suspend", id, err)
	}
	return nil
}

// Resume resumes a suspended sandbox.
func (p *Provider) Resume(ctx context.Context, id string) error {
	if _, err := p.live(ctx, "resume", id); err != nil {
		return err
	}
	if _, err := p.vms.ResumeMicrovm(ctx, &lambdamicrovms.ResumeMicrovmInput{MicrovmIdentifier: aws.String(id)}); err != nil {
		return fail("resume", id, err)
	}
	return nil
}

// Terminate ends the sandbox; a sandbox that is gone or already ending is left as it is.
func (p *Provider) Terminate(ctx context.Context, id string) error {
	vm, err := p.microvm(ctx, "terminate", id)
	var gone *provider.NotFoundError
	if errors.As(err, &gone) {
		return nil
	}
	if err != nil || ending(vm.State) {
		return err
	}
	_, err = p.vms.TerminateMicrovm(ctx, &lambdamicrovms.TerminateMicrovmInput{MicrovmIdentifier: aws.String(id)})
	if err != nil && !missing(err) {
		return fail("terminate", id, err)
	}
	return nil
}

func (p *Provider) ingress(ctx context.Context, op, id, endpoint string) (*url.URL, http.Header, error) {
	if !strings.Contains(endpoint, "://") {
		endpoint = "https://" + endpoint
	}
	u, err := url.Parse(strings.TrimSuffix(endpoint, "/"))
	if err != nil {
		return nil, nil, fail(op, id, err)
	}
	out, err := p.vms.CreateMicrovmAuthToken(ctx, &lambdamicrovms.CreateMicrovmAuthTokenInput{
		MicrovmIdentifier:   aws.String(id),
		ExpirationInMinutes: aws.Int32(60),
		AllowedPorts:        []types.PortSpecification{&types.PortSpecificationMemberPort{Value: agentPort}},
	})
	if missing(err) {
		return nil, nil, &provider.NotFoundError{ID: id}
	}
	if err != nil {
		return nil, nil, fail(op, id, err)
	}
	header := http.Header{}
	for k, v := range out.AuthToken {
		header.Set(k, v)
	}
	header.Set("X-aws-proxy-port", strconv.Itoa(agentPort))
	return u, header, nil
}

func (p *Provider) agent(ctx context.Context, op, id, endpoint string) (*agent.Client, error) {
	u, header, err := p.ingress(ctx, op, id, endpoint)
	if err != nil {
		return nil, err
	}
	return agent.NewClient(u.String(), header), nil
}

func (p *Provider) liveAgent(ctx context.Context, op, id string) (*agent.Client, error) {
	vm, err := p.live(ctx, op, id)
	if err != nil {
		return nil, err
	}
	return p.agent(ctx, op, id, aws.ToString(vm.Endpoint))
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

// Deploy sends a gzip tar of project files to the guest agent as revision, writing its progress lines to progress.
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

// Route reaches a guest port through AWS's ingress to the guest agent's TCP-over-WebSocket bridge.
func (p *Provider) Route(ctx context.Context, id string, guestPort int) (provider.Route, error) {
	vm, err := p.live(ctx, "route", id)
	if err != nil {
		return provider.Route{}, err
	}
	u, header, err := p.ingress(ctx, "route", id, aws.ToString(vm.Endpoint))
	if err != nil {
		return provider.Route{}, err
	}
	scheme := "wss"
	if u.Scheme == "http" {
		scheme = "ws"
	}
	return provider.Route{Endpoint: fmt.Sprintf("%s://%s/tcp/%d", scheme, u.Host, guestPort), Header: header}, nil
}
