package agent_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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

const fakeDockerScript = `#!/bin/sh
dir=$(dirname "$0")
printf 'docker %s\n' "$*" >> "$dir/calls"
case "$1" in
version)
	[ -z "$FAKE_DOCKER_DAEMON" ] || [ -f "$FAKE_DOCKER_DAEMON" ] || { echo "Cannot connect to the Docker daemon" >&2; exit 1; } ;;
stop)
	[ -f "$dir/started" ] || { echo "Error response from daemon: No such container" >&2; exit 1; } ;;
run)
	env > "$dir/env"
	[ -z "$FAKE_DOCKER_FAIL_RUN" ] || { echo "run failed" >&2; exit 125; }
	[ -z "$FAKE_DOCKER_RUN_AFTER" ] || [ -f "$FAKE_DOCKER_RUN_AFTER" ] || { echo "Cannot connect to the Docker daemon" >&2; exit 1; }
	while [ -n "$FAKE_DOCKER_RUN_GATE" ] && [ ! -f "$FAKE_DOCKER_RUN_GATE" ]; do sleep 0.05; done
	if [ -n "$FAKE_DOCKER_RUN_BARRIER" ] && [ -n "$API_KEY" ]; then
		prev=; for arg; do [ "$prev" != --name ] || touch "$FAKE_DOCKER_RUN_BARRIER/$arg"; prev=$arg; done
		while [ "$(ls "$FAKE_DOCKER_RUN_BARRIER" | wc -l)" -lt 2 ]; do sleep 0.05; done
	fi
	printf '%s\n' "${API_KEY:-none}" >> "$dir/started" ;;
image)
	[ -n "$FAKE_DOCKER_IMAGES_PRESENT" ] || { echo "Error: No such image: $5" >&2; exit 1; } ;;
load)
	while [ -n "$FAKE_DOCKER_LOAD_GATE" ] && [ ! -f "$FAKE_DOCKER_LOAD_GATE" ]; do sleep 0.05; done
	[ -z "$FAKE_DOCKER_FAIL_LOAD" ] || { echo "Loading layer" >&2; echo "Error: open $3: no such file" >&2; exit 1; } ;;
logs)
	[ -z "$FAKE_DOCKER_FAIL_LOGS" ] || { echo "Error: No such container: sbx-db" >&2; exit 1; }
	echo "db up"
	echo "db warning" >&2 ;;
esac
`

type fakeDocker struct{ dir string }

func installFakeDocker(t *testing.T) *fakeDocker {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "docker"), []byte(fakeDockerScript), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return &fakeDocker{dir: dir}
}

func (f *fakeDocker) read(t *testing.T, name string) []string {
	t.Helper()
	body, err := os.ReadFile(filepath.Join(f.dir, name))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(body), "\n"), "\n")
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
	return agent.Config{Spec: s, Launch: &agent.Launch{ID: "abc", Domain: "sbx.example.com"}, Dir: t.TempDir(), State: t.TempDir()}
}

func boot(t *testing.T, cfg agent.Config) *sandbox {
	t.Helper()
	logs := &syncBuffer{}
	docker := installFakeDocker(t)
	cfg.Log = slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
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
	if cfg.Launch != nil && cfg.Launch.AgentToken != "" {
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

func readyFailures(log string) []string {
	var reasons []string
	for _, m := range regexp.MustCompile(`msg="Ready check failed" reason=("[^"]*"|\S+)`).FindAllStringSubmatch(log, -1) {
		reasons = append(reasons, strings.Trim(m[1], `"`))
	}
	return reasons
}

func TestFailingReadyCheckLogsItsLastLineEachTimeItChanges(t *testing.T) {
	s := processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}})
	s.Ready = []string{"sh", "-c", `n=$(($(cat polls 2>/dev/null || echo 0) + 1)); echo $n > polls
case $n in
1|2) echo early; echo connecting >&2 ;;
3|4) echo early >&2; echo "auth failed" ;;
*) echo connecting ;;
esac
exit 1`}
	sb := boot(t, config(t, s))
	eventually(t, "three failures logged", func() bool { return len(readyFailures(sb.log.String())) >= 3 })
	time.Sleep(1200 * time.Millisecond)
	if got, want := readyFailures(sb.log.String()), []string{"connecting", "auth failed", "connecting"}; !slices.Equal(got, want) {
		t.Errorf("ready failures logged = %q; want %q", got, want)
	}
}

func TestFailingReadyCheckWithNoOutputLogsItsError(t *testing.T) {
	for name, ready := range map[string][]string{
		"silent exit":     {"sh", "-c", "exit 3"},
		"missing program": {"/nonexistent-ready-probe"},
	} {
		t.Run(name, func(t *testing.T) {
			s := processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}})
			s.Ready = ready
			sb := boot(t, config(t, s))
			eventually(t, "the failure logged", func() bool { return len(readyFailures(sb.log.String())) > 0 })
			want := map[string]string{"silent exit": "exit status 3", "missing program": "/nonexistent-ready-probe"}[name]
			if got := readyFailures(sb.log.String())[0]; !strings.Contains(got, want) {
				t.Errorf("reason = %q; want it to contain %q", got, want)
			}
		})
	}
}

func TestFailingReadyCheckRedactsLaunchSecrets(t *testing.T) {
	s := processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}})
	s.Secrets = []string{"API_KEY"}
	s.Ready = []string{"sh", "-c", `echo "auth failed for $API_KEY"; exit 1`}
	cfg := config(t, s)
	cfg.Launch.Secrets = map[string]string{"API_KEY": secret}
	sb := boot(t, cfg)
	eventually(t, "the failure logged", func() bool { return len(readyFailures(sb.log.String())) > 0 })
	if got := readyFailures(sb.log.String())[0]; got != "auth failed for [redacted]" {
		t.Errorf("reason = %q; want the secret redacted", got)
	}
	if strings.Contains(sb.log.String(), secret) {
		t.Errorf("the agent's log holds the secret:\n%s", sb.log.String())
	}
}

func TestReadyCheckIsNotHeldOpenByABackgroundChild(t *testing.T) {
	s := processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}})
	s.Ready = []string{"sh", "-c", "sleep 30 & echo started; exit 0"}
	sb := boot(t, config(t, s))
	started := time.Now()
	waitReady(t, sb)
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Errorf("ready took %v; want it as soon as the command exits", elapsed)
	}
}

func TestReadyCheckStoppedByShutdownLogsNoFailure(t *testing.T) {
	s := processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}})
	s.Ready = []string{"sh", "-c", "touch probing; echo still starting; sleep 30"}
	cfg := config(t, s)
	sb := boot(t, cfg)
	eventually(t, "a probe in flight", func() bool { _, err := os.Stat(filepath.Join(cfg.Dir, "probing")); return err == nil })
	sb.stop()
	if got := readyFailures(sb.log.String()); len(got) > 0 {
		t.Errorf("ready failures logged at shutdown = %q; want none", got)
	}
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
	eventually(t, "docker stop, rm then run", func() bool { return len(sb.docker.read(t, "started")) == 1 })

	calls := sb.docker.read(t, "calls")
	want := []string{
		"docker version",
		"docker stop --time 5 sbx-db",
		"docker rm --force sbx-db",
		"docker run --detach --name sbx-db --restart unless-stopped --network host" +
			" --env SBX_ID --env SBX_DOMAIN --env POSTGRES_DB --env STAGE --env API_KEY" +
			" --volume /var/lib/sbx/db:/var/lib/postgresql/data docker.io/library/postgres@sha256:" + strings.Repeat("a", 64),
	}
	if !slices.Equal(calls, want) {
		t.Fatalf("docker calls = %q\nwant           %q", calls, want)
	}
	env := sb.docker.read(t, "env")
	for _, kv := range []string{"API_KEY=" + secret, "POSTGRES_DB=app", "STAGE=dev", "SBX_ID=abc", "SBX_DOMAIN=sbx.example.com"} {
		if !slices.Contains(env, kv) {
			t.Errorf("docker run env lacks %q", kv)
		}
	}

	got := logLines(t, sb, "db")
	if got != "db up\ndb warning\n" && got != "db warning\ndb up\n" {
		t.Errorf("container logs = %q", got)
	}
	if last := sb.docker.read(t, "calls")[4]; last != "docker logs --tail 1000 sbx-db" {
		t.Errorf("docker logs call = %q", last)
	}
}

func TestContainerThatFailsToStartLeavesTheAgentServing(t *testing.T) {
	s := processSpec(map[string]spec.Service{"db": {Image: "img@sha256:" + strings.Repeat("b", 64)}})
	t.Setenv("FAKE_DOCKER_FAIL_RUN", "1")
	sb := boot(t, config(t, s))
	waitReady(t, sb)
	eventually(t, "the failure logged", func() bool { return strings.Contains(sb.log.String(), "Container failed to start") })
}

func TestContainerStartIsRetriedUntilDockerRunsIt(t *testing.T) {
	daemon := filepath.Join(t.TempDir(), "dockerd-up")
	t.Setenv("FAKE_DOCKER_RUN_AFTER", daemon)
	sb := boot(t, config(t, processSpec(map[string]spec.Service{"db": {Image: "img@sha256:" + strings.Repeat("e", 64)}})))
	eventually(t, "the failed start", func() bool { return strings.Contains(sb.log.String(), "Container failed to start") })
	if err := os.WriteFile(daemon, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the retried start", func() bool { return strings.Contains(sb.log.String(), "Container started") })
}

func TestAgentServesWhileAContainerIsStarting(t *testing.T) {
	gate := filepath.Join(t.TempDir(), "run")
	t.Setenv("FAKE_DOCKER_RUN_GATE", gate)
	sb := boot(t, config(t, processSpec(map[string]spec.Service{"db": {Image: "img@sha256:" + strings.Repeat("f", 64)}})))
	defer os.WriteFile(gate, nil, 0o644)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := sb.client.Ready(ctx); err != nil {
		t.Fatalf("Ready while docker run hangs = %v; want an answer", err)
	}
}

func TestAgentStartsAndSupervisesDockerdWhenNoDaemonAnswers(t *testing.T) {
	bin := t.TempDir()
	daemon := filepath.Join(bin, "daemon-up")
	runs := filepath.Join(bin, "dockerd.runs")
	dockerd := "#!/bin/sh\necho run >> " + runs + "\n[ \"$(wc -l < " + runs + ")\" -ge 2 ] || exit 1\ntouch " + daemon + "\nexec sleep 60\n"
	if err := os.WriteFile(filepath.Join(bin, "dockerd"), []byte(dockerd), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_DOCKER_DAEMON", daemon)
	t.Setenv("FAKE_DOCKER_RUN_AFTER", daemon)
	sb := boot(t, config(t, processSpec(map[string]spec.Service{"db": {Image: "img@sha256:" + strings.Repeat("c", 64)}})))
	eventually(t, "the container started", func() bool { return len(sb.docker.read(t, "started")) == 1 })

	if got := strings.Count(readFile(t, runs), "run\n"); got != 2 {
		t.Errorf("dockerd ran %d times; want it restarted once after its first exit", got)
	}
	log := sb.log.String()
	if !strings.Contains(log, "starting dockerd") || !strings.Contains(log, "service=dockerd") {
		t.Errorf("agent log = %q; want dockerd's start and exit logged", log)
	}
	if strings.Contains(log, "Container failed to start") {
		t.Errorf("agent log = %q; want no docker run before the daemon answers", log)
	}
}

func TestStaleDockerPidIsRemoved(t *testing.T) {
	bin := t.TempDir()
	daemon := filepath.Join(bin, "daemon-up")
	cfg := config(t, processSpec(map[string]spec.Service{"db": {Image: "img@sha256:" + strings.Repeat("e", 64)}}))
	pidfile := filepath.Join(cfg.State, "docker.pid")
	if err := os.WriteFile(pidfile, []byte("1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	dockerd := "#!/bin/sh\necho \"$@\" > " + filepath.Join(bin, "dockerd.args") + "\n[ -e " + pidfile + " ] && echo stale > " + filepath.Join(bin, "dockerd.saw") + "\ntouch " + daemon + "\nexec sleep 60\n"
	if err := os.WriteFile(filepath.Join(bin, "dockerd"), []byte(dockerd), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_DOCKER_DAEMON", daemon)
	sb := boot(t, cfg)
	eventually(t, "the container started", func() bool { return len(sb.docker.read(t, "started")) == 1 })
	if got := strings.TrimSpace(readFile(t, filepath.Join(bin, "dockerd.args"))); got != "--pidfile "+pidfile {
		t.Errorf("dockerd args = %q; want its pid file in the agent's state directory", got)
	}
	if _, err := os.Stat(filepath.Join(bin, "dockerd.saw")); err == nil {
		t.Error("dockerd started with the stale pid file still in place")
	}
}

func TestAgentSaysWhyContainersCannotStartWithoutDockerd(t *testing.T) {
	tools := t.TempDir()
	for _, tool := range []string{"dirname", "env", "true"} {
		path, err := exec.LookPath(tool)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(path, filepath.Join(tools, tool)); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", tools)
	t.Setenv("FAKE_DOCKER_DAEMON", filepath.Join(tools, "never"))
	sb := boot(t, config(t, processSpec(map[string]spec.Service{"db": {Image: "img@sha256:" + strings.Repeat("d", 64)}})))
	eventually(t, "the reason logged", func() bool { return strings.Contains(sb.log.String(), "the guest has no dockerd") })
}

func TestServeStartsNoDockerdForAProcessOnlySpec(t *testing.T) {
	t.Setenv("FAKE_DOCKER_DAEMON", filepath.Join(t.TempDir(), "never"))
	sb := boot(t, config(t, processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}})))
	waitReady(t, sb)
	if calls := sb.docker.read(t, "calls"); calls != nil {
		t.Errorf("docker calls = %v; want none for a spec without containers", calls)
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
// TESTS FOR NewClientWith (an agent reached through the caller's HTTP client)
//----//

func TestClientWithSendsEveryCallThroughTheGivenHTTPClient(t *testing.T) {
	cfg := config(t, processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}}))
	cfg.Launch.AgentToken = "tok-123"
	sb := boot(t, cfg)
	waitReady(t, sb)
	var dials atomic.Int32
	via := &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		dials.Add(1)
		var d net.Dialer
		return d.DialContext(ctx, network, addr)
	}}}
	client := agent.NewClientWith(sb.base, http.Header{agent.TokenHeader: {"tok-123"}}, via)
	if ready, err := client.Ready(context.Background()); err != nil || !ready || dials.Load() == 0 {
		t.Errorf("Ready through the given client = %v, %v after %d dials; want ready, carrying the token", ready, err, dials.Load())
	}

	refused := errors.New("the transport refused")
	failing := &http.Client{Transport: &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) { return nil, refused }}}
	_, err := agent.NewClientWith(sb.base, nil, failing).Ready(context.Background())
	var agentErr *agent.Error
	if !errors.As(err, &agentErr) || !errors.Is(err, refused) {
		t.Errorf("Ready through a failing client = %v; want an *agent.Error keeping the transport's error", err)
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
	dir, err := filepath.EvalSymlinks(cfg.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if stderr.String() != "oops\n"+dir+"\n" {
		t.Errorf("stderr = %q; want oops and the project directory", stderr.String())
	}
}

func TestExecKeepsACharacterSplitAcrossReadsWhole(t *testing.T) {
	sb := boot(t, config(t, processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}})))
	var stdout bytes.Buffer
	code, err := sb.client.Exec(context.Background(), []string{"sh", "-c", `printf 'caf\303'; sleep 0.2; printf '\251'`}, nil, &stdout, io.Discard)
	if err != nil || code != 0 {
		t.Fatalf("Exec = %d, %v", code, err)
	}
	if stdout.String() != "café" {
		t.Errorf("stdout = %q; want %q", stdout.String(), "café")
	}
}

func TestExecKillsTheCommandsChildrenWhenItsClientLeaves(t *testing.T) {
	cfg := config(t, processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}}))
	sb := boot(t, cfg)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := sb.client.Exec(ctx, []string{"sh", "-c", orphanScript}, nil, io.Discard, io.Discard)
		done <- err
	}()
	pid := childPID(t, cfg.Dir)
	cancel()
	<-done
	eventually(t, "the child to die", func() bool { return !alive(pid) })
}

// orphanScript starts a child that ignores SIGTERM, records its pid and waits, so only a group SIGKILL ends it.
const orphanScript = `(trap '' TERM; exec sleep 300 >/dev/null 2>&1) & echo $! > child.tmp; mv child.tmp child.pid; wait`

func childPID(t *testing.T, dir string) int {
	t.Helper()
	var pid int
	eventually(t, "the child's pid", func() bool {
		body, err := os.ReadFile(filepath.Join(dir, "child.pid"))
		if err != nil {
			return false
		}
		pid, err = strconv.Atoi(strings.TrimSpace(string(body)))
		return err == nil
	})
	return pid
}

func alive(pid int) bool {
	out, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	return err == nil && !strings.HasPrefix(strings.TrimSpace(string(out)), "Z")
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

func TestLogsOfAContainerDockerCannotReadCarryDockersReason(t *testing.T) {
	t.Setenv("FAKE_DOCKER_FAIL_LOGS", "1")
	sb := boot(t, config(t, processSpec(map[string]spec.Service{"db": {Image: "img@sha256:" + strings.Repeat("d", 64)}})))
	if got := logLines(t, sb, "db"); !strings.Contains(got, "No such container") {
		t.Fatalf("Logs = %q; want docker's reason", got)
	}
}
