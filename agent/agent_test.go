package agent_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/theia-vision-inc/sbx/agent"
	"github.com/theia-vision-inc/sbx/spec"
)

const secret = "s3cr3t-value-7f1c9a"

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type dockerCall struct {
	args []string
	env  []string
}

type fakeDocker struct {
	mu       sync.Mutex
	calls    []dockerCall
	fail     error
	failLogs error
}

func (f *fakeDocker) run(_ context.Context, args, env []string, stdout, stderr io.Writer) error {
	f.mu.Lock()
	f.calls = append(f.calls, dockerCall{args: slices.Clone(args), env: slices.Clone(env)})
	fail, failLogs := f.fail, f.failLogs
	f.mu.Unlock()
	if args[1] == "logs" && failLogs != nil {
		return failLogs
	}
	if args[1] == "logs" {
		if _, err := io.WriteString(stdout, "db up\n"); err != nil {
			return err
		}
		if _, err := io.WriteString(stderr, "db warning\n"); err != nil {
			return err
		}
	}
	if args[1] == "run" && fail != nil {
		return fail
	}
	return nil
}

func (f *fakeDocker) recorded() []dockerCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

type sandbox struct {
	client *agent.Client
	base   string
	dir    string
	log    *syncBuffer
	docker *fakeDocker
	stop   func()
}

func config(t *testing.T, s *spec.Spec) agent.Config {
	t.Helper()
	return agent.Config{
		Spec:         s,
		Launch:       agent.Launch{ID: "abc", Domain: "sbx.example.com"},
		Dir:          t.TempDir(),
		ReadyTimeout: 10 * time.Second,
	}
}

func boot(t *testing.T, cfg agent.Config) *sandbox {
	t.Helper()
	logs := &syncBuffer{}
	docker := &fakeDocker{}
	cfg.Log = slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	if cfg.Docker == nil {
		cfg.Docker = docker.run
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- agent.Serve(ctx, l, cfg) }()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			if err := <-done; err != nil {
				t.Errorf("Serve: %v", err)
			}
		})
	}
	t.Cleanup(stop)
	headers := http.Header{}
	if cfg.Launch.AgentToken != "" {
		headers.Set(agent.TokenHeader, cfg.Launch.AgentToken)
	}
	return &sandbox{
		client: agent.NewClient("http://"+l.Addr().String(), headers),
		base:   "http://" + l.Addr().String(),
		dir:    cfg.Dir,
		log:    logs,
		docker: docker,
		stop:   stop,
	}
}

func eventually(t *testing.T, what string, check func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !check() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func waitReady(t *testing.T, sb *sandbox) {
	t.Helper()
	eventually(t, "ready", func() bool {
		ready, err := sb.client.Ready(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return ready
	})
}

func logLines(t *testing.T, sb *sandbox, service string) string {
	t.Helper()
	var out bytes.Buffer
	if err := sb.client.Logs(context.Background(), service, false, &out); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

func processSpec(services map[string]spec.Service) *spec.Spec {
	return &spec.Spec{Name: "demo", Services: services, Ready: []string{"true"}}
}

//----//
// TESTS FOR Serve (boot and the ready check)
//----//

func TestReadyReportsTheReadyCheck(t *testing.T) {
	s := processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}})
	s.Ready = []string{"test", "-f", "up"}
	cfg := config(t, s)
	sb := boot(t, cfg)
	ready, err := sb.client.Ready(context.Background())
	if err != nil || ready {
		t.Fatalf("Ready before the check passes = %v, %v; want false", ready, err)
	}
	if err := os.WriteFile(filepath.Join(cfg.Dir, "up"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	waitReady(t, sb)
}

func TestServeRefusesLaunchSecretsThatDifferFromTheSpec(t *testing.T) {
	s := processSpec(map[string]spec.Service{"web": {Command: []string{"true"}}})
	s.Secrets = []string{"API_KEY", "DB_PASSWORD"}
	cfg := config(t, s)
	cfg.Launch.Secrets = map[string]string{"API_KEY": "x", "EXTRA": "y"}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	err = agent.Serve(context.Background(), l, cfg)
	if err == nil || !strings.Contains(err.Error(), "DB_PASSWORD") || !strings.Contains(err.Error(), "EXTRA") {
		t.Fatalf("Serve = %v; want an error naming DB_PASSWORD and EXTRA", err)
	}
}

func TestProcessServiceRestartsAfterExiting(t *testing.T) {
	sb := boot(t, config(t, processSpec(map[string]spec.Service{
		"flaky": {Command: []string{"sh", "-c", "echo run; exit 3"}},
	})))
	eventually(t, "a restart", func() bool { return strings.Count(logLines(t, sb, "flaky"), "run\n") >= 2 })
	if !strings.Contains(sb.log.String(), "exit_code=3") {
		t.Errorf("agent log = %q; want the exit code logged", sb.log.String())
	}
}

func TestContainerServiceRunsThroughTheDockerCLI(t *testing.T) {
	s := processSpec(map[string]spec.Service{
		"db": {
			Image:   "docker.io/library/postgres@sha256:" + strings.Repeat("a", 64),
			Env:     map[string]string{"POSTGRES_DB": "app"},
			Volumes: []string{"/var/lib/sbx/db:/var/lib/postgresql/data"},
		},
	})
	s.Secrets = []string{"API_KEY"}
	cfg := config(t, s)
	cfg.Launch.Secrets = map[string]string{"API_KEY": secret}
	cfg.Launch.Env = map[string]string{"STAGE": "dev"}
	sb := boot(t, cfg)
	waitReady(t, sb)

	calls := sb.docker.recorded()
	if len(calls) != 2 {
		t.Fatalf("docker calls = %v; want rm then run", calls)
	}
	if got := strings.Join(calls[0].args, " "); got != "docker rm --force sbx-db" {
		t.Errorf("first docker call = %q", got)
	}
	want := "docker run --detach --name sbx-db --restart unless-stopped --network host" +
		" --env SBX_ID --env SBX_DOMAIN --env POSTGRES_DB --env STAGE --env API_KEY" +
		" --volume /var/lib/sbx/db:/var/lib/postgresql/data docker.io/library/postgres@sha256:" + strings.Repeat("a", 64)
	if got := strings.Join(calls[1].args, " "); got != want {
		t.Errorf("docker run = %q\nwant        %q", got, want)
	}
	for _, kv := range []string{"API_KEY=" + secret, "POSTGRES_DB=app", "STAGE=dev", "SBX_ID=abc", "SBX_DOMAIN=sbx.example.com"} {
		if !slices.Contains(calls[1].env, kv) {
			t.Errorf("docker run env %v lacks %q", calls[1].env, kv)
		}
	}

	got := logLines(t, sb, "db")
	if got != "db up\ndb warning\n" && got != "db warning\ndb up\n" {
		t.Errorf("container logs = %q", got)
	}
	last := sb.docker.recorded()[2]
	if strings.Join(last.args, " ") != "docker logs sbx-db" {
		t.Errorf("docker logs call = %v", last.args)
	}
}

func TestContainerThatFailsToStartLeavesTheAgentServing(t *testing.T) {
	s := processSpec(map[string]spec.Service{"db": {Image: "img@sha256:" + strings.Repeat("b", 64)}})
	cfg := config(t, s)
	docker := &fakeDocker{fail: &agent.DockerError{Args: []string{"docker", "run"}, ExitCode: 125, Err: errors.New("exit status 125")}}
	cfg.Docker = docker.run
	sb := boot(t, cfg)
	waitReady(t, sb)
	if !strings.Contains(sb.log.String(), "Container failed to start") {
		t.Errorf("agent log = %q; want the failure logged", sb.log.String())
	}
}

//----//
// TESTS FOR the agent token
//----//

func TestTokenIsRequiredOnlyWhenConfigured(t *testing.T) {
	cfg := config(t, processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}}))
	cfg.Launch.AgentToken = "tok-123"
	sb := boot(t, cfg)
	waitReady(t, sb)
	for _, header := range []string{"", "wrong"} {
		h := http.Header{}
		if header != "" {
			h.Set(agent.TokenHeader, header)
		}
		_, err := agent.NewClient(sb.base, h).Ready(context.Background())
		var agentErr *agent.Error
		if !errors.As(err, &agentErr) || agentErr.Status != http.StatusForbidden {
			t.Errorf("Ready with token %q = %v; want a 403 *agent.Error", header, err)
		}
	}

	open := boot(t, config(t, processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}})))
	if _, err := agent.NewClient(open.base, nil).Ready(context.Background()); err != nil {
		t.Errorf("Ready with no token configured = %v", err)
	}
}

//----//
// TESTS FOR exec
//----//

func TestExecStreamsOutputAndTheExitCode(t *testing.T) {
	s := processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}})
	s.Secrets = []string{"API_KEY"}
	cfg := config(t, s)
	cfg.Launch.Secrets = map[string]string{"API_KEY": secret}
	sb := boot(t, cfg)
	var stdout, stderr bytes.Buffer
	code, err := sb.client.Exec(context.Background(),
		[]string{"sh", "-c", `printf '%s %s' "$API_KEY" "$GREETING"; echo oops >&2; pwd >&2; exit 7`},
		map[string]string{"GREETING": "hi"}, &stdout, &stderr)
	if err != nil || code != 7 {
		t.Fatalf("Exec = %d, %v; want 7", code, err)
	}
	if stdout.String() != secret+" hi" {
		t.Errorf("stdout = %q", stdout.String())
	}
	if stderr.String() != "oops\n"+cfg.Dir+"\n" {
		t.Errorf("stderr = %q; want oops and the project directory", stderr.String())
	}
}

func TestExecReportsACommandThatCannotStart(t *testing.T) {
	sb := boot(t, config(t, processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}})))
	_, err := sb.client.Exec(context.Background(), []string{"/no/such/program"}, nil, io.Discard, io.Discard)
	var agentErr *agent.Error
	if !errors.As(err, &agentErr) || !strings.Contains(agentErr.Message, "/no/such/program") {
		t.Fatalf("Exec = %v; want an *agent.Error naming the program", err)
	}
}

//----//
// TESTS FOR logs
//----//

func TestLogsServeAndFollowAProcessService(t *testing.T) {
	cfg := config(t, processSpec(map[string]spec.Service{
		"web": {Command: []string{"sh", "-c", "echo one; echo two >&2; while [ ! -f next ]; do sleep 0.05; done; echo three; exec sleep 60"}},
	}))
	sb := boot(t, cfg)
	eventually(t, "two lines", func() bool { return strings.Count(logLines(t, sb, "web"), "\n") == 2 })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	followed := &syncBuffer{}
	done := make(chan error, 1)
	go func() { done <- sb.client.Logs(ctx, "web", true, followed) }()
	eventually(t, "the buffered lines", func() bool { return strings.Count(followed.String(), "\n") == 2 })
	if err := os.WriteFile(filepath.Join(cfg.Dir, "next"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the followed line", func() bool { return strings.HasSuffix(followed.String(), "three\n") })
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("Logs after cancel = %v; want context.Canceled", err)
	}
}

func TestLogsOfAnUnknownServiceIs404(t *testing.T) {
	sb := boot(t, config(t, processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}})))
	err := sb.client.Logs(context.Background(), "nope", false, io.Discard)
	var agentErr *agent.Error
	if !errors.As(err, &agentErr) || agentErr.Status != http.StatusNotFound {
		t.Fatalf("Logs = %v; want a 404 *agent.Error", err)
	}
}

func TestLogsOfAContainerDockerCannotReadIs502(t *testing.T) {
	cfg := config(t, processSpec(map[string]spec.Service{"db": {Image: "img@sha256:" + strings.Repeat("d", 64)}}))
	docker := &fakeDocker{failLogs: &agent.DockerError{Args: []string{"docker", "logs", "sbx-db"}, ExitCode: 1, Stderr: "No such container: sbx-db", Err: errors.New("exit status 1")}}
	cfg.Docker = docker.run
	sb := boot(t, cfg)
	err := sb.client.Logs(context.Background(), "db", false, io.Discard)
	var agentErr *agent.Error
	if !errors.As(err, &agentErr) || agentErr.Status != http.StatusBadGateway || !strings.Contains(agentErr.Message, "No such container") {
		t.Fatalf("Logs = %v; want a 502 *agent.Error with docker's reason", err)
	}
}

//----//
// TESTS FOR DockerExec (the docker CLI seam)
//----//

func TestDockerExecKeepsTheExitStatusAndStderr(t *testing.T) {
	err := agent.DockerExec(context.Background(), []string{"sh", "-c", "echo noise >&2; echo boom >&2; exit 7"}, []string{"X=1"}, io.Discard, io.Discard)
	var dockerErr *agent.DockerError
	if !errors.As(err, &dockerErr) {
		t.Fatalf("DockerExec = %v; want a *agent.DockerError", err)
	}
	if dockerErr.ExitCode != 7 || dockerErr.Stderr != "boom" || !strings.Contains(err.Error(), "exit status 7") {
		t.Errorf("DockerError = %+v (%q)", dockerErr, err)
	}
	var out bytes.Buffer
	if err := agent.DockerExec(context.Background(), []string{"sh", "-c", `printf %s "$X"`}, []string{"X=1"}, &out, io.Discard); err != nil || out.String() != "1" {
		t.Errorf("DockerExec = %v, %q; want the extra environment passed", err, out.String())
	}
}
