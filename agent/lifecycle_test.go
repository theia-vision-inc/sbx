package agent_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/theia-vision-inc/sbx/agent"
	"github.com/theia-vision-inc/sbx/spec"
)

// bootHandle boots cfg and returns the agent handle Serve hands to Config.Hooks.
func bootHandle(t *testing.T, cfg agent.Config) (*sandbox, *agent.Agent) {
	t.Helper()
	handle := make(chan *agent.Agent, 1)
	cfg.Hooks = func(a *agent.Agent) http.Handler {
		handle <- a
		return http.NotFoundHandler()
	}
	sb := boot(t, cfg)
	select {
	case a := <-handle:
		return sb, a
	case <-time.After(10 * time.Second):
		t.Fatal("Serve never handed over its agent")
		return nil, nil
	}
}

func prepareConfig(t *testing.T, s *spec.Spec) agent.Config {
	t.Helper()
	return agent.Config{Spec: s, Dir: t.TempDir(), State: t.TempDir()}
}

func launchWith(token string) agent.Launch {
	return agent.Launch{
		ID: "vm-1", Domain: "sbx.example.com", AgentToken: token,
		Secrets: map[string]string{"API_KEY": secret}, Env: map[string]string{"STAGE": "dev"},
	}
}

// filesHolding names every regular file under dirs whose content holds text.
func filesHolding(t *testing.T, text string, dirs ...string) []string {
	t.Helper()
	var holding []string
	for _, dir := range dirs {
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || !d.Type().IsRegular() {
				return err
			}
			if strings.Contains(readFile(t, path), text) {
				holding = append(holding, path)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	return holding
}

//----//
// TESTS FOR prepare and Deliver (the prepared snapshot's guest half)
//----//

func TestPreparedGuestIsReadyWithinTwentySecondsOfItsLaunchConfig(t *testing.T) {
	for name, docker := range map[string]bool{"without docker": false, "with docker": true} {
		t.Run(name, func(t *testing.T) {
			services := map[string]spec.Service{
				"web": {Command: []string{"sh", "-c", `echo "$API_KEY $SBX_ID $GREETING" > web.out; exec sleep 60`}, Env: map[string]string{"GREETING": "hi"}},
			}
			if docker {
				services["db"] = spec.Service{Image: "img@sha256:" + strings.Repeat("a", 64)}
			}
			s := processSpec(services)
			s.Secrets = []string{"API_KEY"}
			s.Seed = []string{"sh", "-c", `echo "seeded $API_KEY" >> seed.log`}
			s.Ready = []string{"sh", "-c", `test "$(cat web.out)" = "$API_KEY $SBX_ID hi"`}
			cfg := prepareConfig(t, s)
			sb, a := bootHandle(t, cfg)

			eventually(t, "prepared", a.Prepared)
			if ready, err := sb.client.Ready(context.Background()); err != nil || ready {
				t.Fatalf("Ready while prepared = %v, %v; want false until the launch config arrives", ready, err)
			}
			if got := readFile(t, filepath.Join(cfg.Dir, "web.out")); got != "  hi\n" {
				t.Errorf("web.out in prepare = %q; want the service running with no secret and no id", got)
			}
			if docker {
				eventually(t, "the prepared container", func() bool { return len(sb.docker.read(t, "started")) == 1 })
				if env := sb.docker.read(t, "env"); slices.ContainsFunc(env, func(kv string) bool { return strings.HasPrefix(kv, "API_KEY=") }) {
					t.Error("the prepared container's env holds API_KEY")
				}
			}
			if holding := filesHolding(t, secret, cfg.Dir, cfg.State, sb.docker.dir); len(holding) > 0 {
				t.Fatalf("before delivery %v hold the secret", holding)
			}

			started := time.Now()
			if err := a.Deliver(launchWith("")); err != nil {
				t.Fatalf("Deliver = %v", err)
			}
			for ready, _ := sb.client.Ready(context.Background()); !ready; ready, _ = sb.client.Ready(context.Background()) {
				if time.Since(started) > 20*time.Second {
					t.Fatal("not ready within 20 s of the launch config")
				}
				time.Sleep(20 * time.Millisecond)
			}
			t.Logf("ready %s after the launch config", time.Since(started))
			if got := readFile(t, filepath.Join(cfg.Dir, "web.out")); got != secret+" vm-1 hi\n" {
				t.Errorf("web.out after delivery = %q; want the restarted service holding the secret and the id", got)
			}
			if got := readFile(t, filepath.Join(cfg.Dir, "seed.log")); got != "seeded \n" {
				t.Errorf("seed.log = %q; want one seed, run before delivery", got)
			}
			if docker {
				calls := sb.docker.read(t, "calls")
				if runs := slices.DeleteFunc(slices.Clone(calls), func(c string) bool { return !strings.HasPrefix(c, "docker run ") }); len(runs) != 2 {
					t.Errorf("docker calls = %v; want the container run in prepare and again on delivery", calls)
				}
				if env := sb.docker.read(t, "env"); !slices.Contains(env, "API_KEY="+secret) || !slices.Contains(env, "SBX_ID=vm-1") {
					t.Error("the recreated container's env lacks the secret or the id")
				}
			}
		})
	}
}

func TestPreparedReportsAFailedSeedWithItsReason(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		seed       []string
	}{
		{"exits nonzero", "Seed exited with code 2: the database is down", []string{"sh", "-c", "echo loading; echo the database is down >&2; exit 2"}},
		{"cannot start", "Seed failed to start: ", []string{filepath.Join(t.TempDir(), "missing")}},
		{"exits 0 with its output held open", "Seed failed: exec: WaitDelay expired before I/O complete", []string{"sh", "-c", "sleep 60 & echo started"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}})
			s.Seed = tc.seed
			sb, _ := bootHandle(t, prepareConfig(t, s))
			var err error
			eventually(t, "the failed seed reported", func() bool {
				_, err = sb.client.Prepared(context.Background())
				return err != nil
			})
			var seed *agent.SeedError
			if !errors.As(err, &seed) || !strings.HasPrefix(seed.Error(), tc.want) {
				t.Errorf("Client.Prepared error = %v (%T); want an *agent.SeedError starting %q", err, err, tc.want)
			}
			resp, err := http.Get(sb.base + "/healthz")
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			var h map[string]any
			if err := json.NewDecoder(resp.Body).Decode(&h); err != nil || h["prepared"] != false || seed == nil || h["seed_error"] != seed.Error() {
				t.Errorf("/healthz = %v, %v; want prepared false beside the seed error", h, err)
			}
		})
	}
}

func TestHealthzReportsPrepared(t *testing.T) {
	s := processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}})
	s.Seed = []string{"true"}
	sb, a := bootHandle(t, prepareConfig(t, s))
	eventually(t, "prepared", a.Prepared)
	resp, err := http.Get(sb.base + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if got := strings.TrimSpace(string(body)); got != `{"ready":false,"prepared":true}` {
		t.Errorf("/healthz = %s; want not ready and prepared", got)
	}
	if prepared, err := sb.client.Prepared(context.Background()); err != nil || !prepared {
		t.Errorf("Client.Prepared = %v, %v; want true", prepared, err)
	}
}

func TestDeliverRefusesSecretsThatDifferFromTheSpecAndASecondConfig(t *testing.T) {
	s := processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}})
	s.Secrets = []string{"API_KEY"}
	sb, a := bootHandle(t, prepareConfig(t, s))
	eventually(t, "prepared", a.Prepared)

	wrong := launchWith("")
	wrong.Secrets = map[string]string{"OTHER": "x"}
	if err := a.Deliver(wrong); err == nil || !strings.Contains(err.Error(), "API_KEY") || !strings.Contains(err.Error(), "OTHER") {
		t.Errorf("Deliver with the wrong secrets = %v; want an error naming API_KEY and OTHER", err)
	}
	if ready, err := sb.client.Ready(context.Background()); err != nil || ready {
		t.Errorf("Ready after a refused delivery = %v, %v; want the agent still waiting for its launch config", ready, err)
	}
	if err := a.Deliver(launchWith("")); err != nil {
		t.Fatalf("Deliver = %v", err)
	}
	if err := a.Deliver(launchWith("")); !errors.Is(err, agent.ErrDelivered) {
		t.Errorf("second Deliver = %v; want agent.ErrDelivered", err)
	}
}

func TestBootWithALaunchConfigIsDeliveredAlready(t *testing.T) {
	cfg := config(t, processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}}))
	sb, a := bootHandle(t, cfg)
	waitReady(t, sb)
	if !a.Prepared() {
		t.Error("Prepared = false after a cold boot turned ready")
	}
	if err := a.Deliver(agent.Launch{}); !errors.Is(err, agent.ErrDelivered) {
		t.Errorf("Deliver after a boot with a launch config = %v; want agent.ErrDelivered", err)
	}
}

func TestDeliveredTokenGuardsTheAPI(t *testing.T) {
	s := processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}})
	s.Secrets = []string{"API_KEY"}
	sb, a := bootHandle(t, prepareConfig(t, s))
	if _, err := sb.client.Ready(context.Background()); err != nil {
		t.Fatalf("Ready with no token in prepare = %v", err)
	}
	if err := a.Deliver(launchWith("tok-9")); err != nil {
		t.Fatal(err)
	}
	_, err := sb.client.Ready(context.Background())
	var agentErr *agent.Error
	if !errors.As(err, &agentErr) || agentErr.Status != http.StatusForbidden {
		t.Errorf("Ready without the delivered token = %v; want a 403 *agent.Error", err)
	}
	if _, err := agent.NewClient(sb.base, http.Header{agent.TokenHeader: {"tok-9"}}).Ready(context.Background()); err != nil {
		t.Errorf("Ready with the delivered token = %v", err)
	}
}

func TestDeliverWhileAContainerStartIsFailingRecreatesItWithTheSecret(t *testing.T) {
	daemon := filepath.Join(t.TempDir(), "dockerd-up")
	t.Setenv("FAKE_DOCKER_RUN_AFTER", daemon)
	s := processSpec(map[string]spec.Service{"db": {Image: "img@sha256:" + strings.Repeat("a", 64)}})
	s.Secrets = []string{"API_KEY"}
	sb, a := bootHandle(t, prepareConfig(t, s))
	eventually(t, "the failing start", func() bool { return strings.Contains(sb.log.String(), "Container failed to start") })

	if err := a.Deliver(launchWith("")); err != nil {
		t.Fatalf("Deliver = %v", err)
	}
	eventually(t, "a start holding the secret", func() bool { return slices.Contains(sb.docker.read(t, "env"), "API_KEY="+secret) })
	if ready, err := sb.client.Ready(context.Background()); err != nil || ready {
		t.Fatalf("Ready while the recreated container cannot start = %v, %v; want false", ready, err)
	}
	if err := os.WriteFile(daemon, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	waitReady(t, sb)
	if started := sb.docker.read(t, "started"); !slices.Equal(started, []string{secret}) {
		t.Errorf("containers started = %q; want one, recreated holding the secret", started)
	}
}

func TestDeliverDuringTheSeedWaitsForIt(t *testing.T) {
	s := processSpec(map[string]spec.Service{"web": {Command: []string{"sh", "-c", `echo "$API_KEY" > web.out; exec sleep 60`}}})
	s.Secrets = []string{"API_KEY"}
	s.Seed = []string{"sh", "-c", `while [ ! -f gate ]; do sleep 0.05; done; echo "[$API_KEY]" >> seed.out`}
	cfg := prepareConfig(t, s)
	sb, a := bootHandle(t, cfg)
	if err := a.Deliver(launchWith("")); err != nil {
		t.Fatalf("Deliver = %v", err)
	}
	time.Sleep(700 * time.Millisecond)
	if ready, err := sb.client.Ready(context.Background()); err != nil || ready {
		t.Fatalf("Ready while the seed runs = %v, %v; want false", ready, err)
	}
	if err := os.WriteFile(filepath.Join(cfg.Dir, "gate"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	waitReady(t, sb)
	if got := readFile(t, filepath.Join(cfg.Dir, "seed.out")); got != "[]\n" {
		t.Errorf("seed.out = %q; want one seed that saw no secret", got)
	}
	if got := readFile(t, filepath.Join(cfg.Dir, "web.out")); got != secret+"\n" {
		t.Errorf("web.out = %q; want the service restarted holding the secret", got)
	}
}

func TestDeliverRestartsServicesConcurrently(t *testing.T) {
	t.Setenv("FAKE_DOCKER_RUN_BARRIER", t.TempDir())
	s := processSpec(map[string]spec.Service{
		"a": {Image: "img@sha256:" + strings.Repeat("a", 64)},
		"b": {Image: "img@sha256:" + strings.Repeat("b", 64)},
	})
	s.Secrets = []string{"API_KEY"}
	sb, a := bootHandle(t, prepareConfig(t, s))
	eventually(t, "prepared", a.Prepared)
	if err := a.Deliver(launchWith("")); err != nil {
		t.Fatalf("Deliver = %v", err)
	}
	waitReady(t, sb)
}

//----//
// TESTS FOR seed
//----//

func TestColdBootSeedSeesNoLaunchValues(t *testing.T) {
	s := processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}})
	s.Secrets = []string{"API_KEY"}
	s.Seed = []string{"sh", "-c", `echo "[$API_KEY][$SBX_ID][$SBX_DOMAIN][$STAGE]" > seed.out`}
	cfg := config(t, s)
	cfg.State = t.TempDir()
	cfg.Launch.Secrets = map[string]string{"API_KEY": secret}
	cfg.Launch.Env = map[string]string{"STAGE": "dev"}
	sb := boot(t, cfg)
	waitReady(t, sb)
	if got := readFile(t, filepath.Join(cfg.Dir, "seed.out")); got != "[][][][]\n" {
		t.Errorf("seed.out = %q; want the seed to see what it sees in prepare, no launch value", got)
	}
}

func TestSeedRunsOnceAndAMarkedStateSkipsIt(t *testing.T) {
	s := processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}})
	s.Seed = []string{"sh", "-c", "echo x >> seed.count"}
	cfg := config(t, s)
	cfg.State = filepath.Join(t.TempDir(), "state")
	sb := boot(t, cfg)
	waitReady(t, sb)
	sb.stop()
	if _, err := os.Stat(filepath.Join(cfg.State, "seeded")); err != nil {
		t.Errorf("the seed marker = %v; want it written", err)
	}

	again := boot(t, cfg)
	waitReady(t, again)
	if got := readFile(t, filepath.Join(cfg.Dir, "seed.count")); got != "x\n" {
		t.Errorf("seed.count = %q; want the seed run once across both boots", got)
	}
	if !strings.Contains(again.log.String(), "Seed already ran") {
		t.Errorf("agent log = %q; want the skipped seed logged", again.log.String())
	}
}

func TestFailedSeedLogsTheOutputTailNamingTheStep(t *testing.T) {
	s := processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}})
	s.Seed = []string{"sh", "-c", "echo step migrate; head -c 5000 /dev/zero | tr '\\0' x; echo; echo step pulumi up; echo grep found nothing >&2; exit 1"}
	sb, _ := bootHandle(t, prepareConfig(t, s))
	eventually(t, "the failed seed logged", func() bool { return strings.Contains(sb.log.String(), "Seed failed") })
	log := sb.log.String()
	if !strings.Contains(log, "step pulumi up") || !strings.Contains(log, "grep found nothing") {
		t.Errorf("agent log = %q; want the seed's output tail, not only its last line", log)
	}
	if strings.Contains(log, "step migrate") {
		t.Errorf("agent log = %q; want only the last 4 KiB of the seed's output", log)
	}
}

func TestFailedSeedLeavesTheSandboxNeitherPreparedNorReady(t *testing.T) {
	s := processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}})
	s.Seed = []string{"sh", "-c", "echo the database is down >&2; exit 2"}
	cfg := prepareConfig(t, s)
	sb, a := bootHandle(t, cfg)
	eventually(t, "the failed seed logged", func() bool { return strings.Contains(sb.log.String(), "Seed failed") })
	time.Sleep(700 * time.Millisecond)
	if a.Prepared() {
		t.Error("Prepared after a failed seed")
	}
	if !strings.Contains(sb.log.String(), "the database is down") || !strings.Contains(sb.log.String(), "exit_code=2") {
		t.Errorf("agent log = %q; want the seed's exit code and output", sb.log.String())
	}
	if _, err := os.Stat(filepath.Join(cfg.State, "seeded")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the seed marker after a failed seed = %v; want none", err)
	}
}

// pullingConfig is a process-only spec with image.pull, an images directory of two archives and a seed that logs to the fake docker's calls.
func pullingConfig(t *testing.T) agent.Config {
	t.Helper()
	s := processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}})
	s.Image.Pull = []string{"docker.io/library/postgres@sha256:" + strings.Repeat("a", 64), "public.ecr.aws/lambda/python@sha256:" + strings.Repeat("b", 64)}
	s.Seed = []string{"sh", "-c", `echo seed >> "$(dirname "$(command -v docker)")/calls"`}
	cfg := config(t, s)
	cfg.State = t.TempDir()
	cfg.Images = t.TempDir()
	for _, file := range []string{"0.tar", "1.tar"} {
		if err := os.WriteFile(filepath.Join(cfg.Images, file), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return cfg
}

func bootDuringLoad(t *testing.T, cfg agent.Config) (*sandbox, string) {
	t.Helper()
	gate := filepath.Join(t.TempDir(), "load")
	t.Setenv("FAKE_DOCKER_LOAD_GATE", gate)
	sb := boot(t, cfg)
	eventually(t, "docker load started", func() bool {
		return slices.Contains(sb.docker.read(t, "calls"), "docker load -i "+filepath.Join(cfg.Images, "0.tar"))
	})
	return sb, gate
}

func TestCanceledLoadIsNotReportedAsAFailure(t *testing.T) {
	sb, _ := bootDuringLoad(t, pullingConfig(t))
	sb.stop()
	if log := sb.log.String(); strings.Contains(log, "Image load failed") {
		t.Errorf("canceled load logged as a failure: %s", log)
	}
	if calls := sb.docker.read(t, "calls"); slices.Contains(calls, "seed") {
		t.Errorf("calls = %q; want no seed after cancellation", calls)
	}
}

func TestPulledImagesLoadBeforeSeed(t *testing.T) {
	cfg := pullingConfig(t)
	sb, gate := bootDuringLoad(t, cfg)
	if prepared, err := sb.client.Prepared(context.Background()); err != nil || prepared {
		t.Fatalf("Prepared during load = %v, %v; want false, nil", prepared, err)
	}
	if err := os.WriteFile(gate, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	waitReady(t, sb)
	if prepared, err := sb.client.Prepared(context.Background()); err != nil || !prepared {
		t.Errorf("Prepared after boot = %v, %v; want true, nil", prepared, err)
	}
	want := []string{
		"docker version",
		"docker image inspect --format {{.Id}} " + strings.Join(cfg.Spec.Image.Pull, " "),
		"docker load -i " + filepath.Join(cfg.Images, "0.tar"),
		"docker load -i " + filepath.Join(cfg.Images, "1.tar"),
		"seed",
	}
	if calls := sb.docker.read(t, "calls"); !slices.Equal(calls, want) {
		t.Errorf("calls = %q\nwant    %q", calls, want)
	}
}

func TestImagesDockerHoldsAreNotLoadedAgain(t *testing.T) {
	t.Setenv("FAKE_DOCKER_IMAGES_PRESENT", "1")
	cfg := pullingConfig(t)
	sb := boot(t, cfg)
	waitReady(t, sb)
	if prepared, err := sb.client.Prepared(context.Background()); err != nil || !prepared {
		t.Errorf("Prepared after boot = %v, %v; want true, nil", prepared, err)
	}
	want := []string{
		"docker version",
		"docker image inspect --format {{.Id}} " + strings.Join(cfg.Spec.Image.Pull, " "),
		"seed",
	}
	if calls := sb.docker.read(t, "calls"); !slices.Equal(calls, want) {
		t.Errorf("calls = %q\nwant    %q", calls, want)
	}
}

func TestDockerStartsForPulledImages(t *testing.T) {
	bin := t.TempDir()
	daemon := filepath.Join(bin, "daemon-up")
	if err := os.WriteFile(filepath.Join(bin, "dockerd"), []byte("#!/bin/sh\ntouch "+daemon+"\nexec sleep 60\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_DOCKER_DAEMON", daemon)
	sb := boot(t, pullingConfig(t))
	waitReady(t, sb)
	if _, err := os.Stat(daemon); err != nil {
		t.Errorf("dockerd never ran: %v", err)
	}
	if !strings.Contains(sb.log.String(), "starting dockerd") {
		t.Errorf("agent log = %q; want dockerd started for the pulled images", sb.log.String())
	}
}

func TestFailedLoadFailsBoot(t *testing.T) {
	t.Setenv("FAKE_DOCKER_FAIL_LOAD", "1")
	cfg := pullingConfig(t)
	if err := os.Remove(filepath.Join(cfg.Images, "0.tar")); err != nil {
		t.Fatal(err)
	}
	sb := boot(t, cfg)
	eventually(t, "the failed load logged", func() bool { return strings.Contains(sb.log.String(), "Image load failed") })
	if log := sb.log.String(); !strings.Contains(log, "no such file") || strings.Contains(log, "Loading layer") {
		t.Errorf("agent log = %q; want only the last line of docker's stderr", log)
	}
	time.Sleep(700 * time.Millisecond)
	if calls := sb.docker.read(t, "calls"); slices.Contains(calls, "seed") {
		t.Errorf("calls = %q; want no seed after a failed load", calls)
	}
	ready, err := sb.client.Ready(context.Background())
	if err != nil || ready {
		t.Errorf("Ready after a failed load = %v, %v; want false", ready, err)
	}
	prepared, err := sb.client.Prepared(context.Background())
	var load *agent.LoadError
	if prepared || !errors.As(err, &load) || !strings.Contains(load.Error(), cfg.Spec.Image.Pull[1]) || !strings.HasSuffix(load.Error(), "no such file") || strings.Contains(load.Error(), "Loading layer") {
		t.Errorf("Prepared after failed docker load = %v, %v; want false, second pull ref and last stderr line", prepared, err)
	}
	resp, err := http.Get(sb.base + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var h map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&h); err != nil || h["prepared"] != false || load == nil || h["load_error"] != load.Message || h["seed_error"] != nil {
		t.Errorf("/healthz = %v, %v; want prepared false beside load_error only", h, err)
	}
}

func TestFailedLoadNamesUnknownArchive(t *testing.T) {
	t.Setenv("FAKE_DOCKER_FAIL_LOAD", "1")
	cfg := pullingConfig(t)
	cfg.Images = t.TempDir()
	if err := os.WriteFile(filepath.Join(cfg.Images, "9.tar"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	sb := boot(t, cfg)
	eventually(t, "the failed load logged", func() bool { return strings.Contains(sb.log.String(), "Image load failed") })
	var load *agent.LoadError
	if prepared, err := sb.client.Prepared(context.Background()); prepared || !errors.As(err, &load) || !strings.Contains(load.Message, "9.tar") || strings.Contains(err.Error(), "sha256:") {
		t.Errorf("Prepared error = %v; want archive and no guessed ref", err)
	}
}

func TestFailedLoadReportsMissingDirectory(t *testing.T) {
	cfg := pullingConfig(t)
	cfg.Images = filepath.Join(cfg.Images, "missing")
	sb := boot(t, cfg)
	eventually(t, "the failed load logged", func() bool { return strings.Contains(sb.log.String(), "Image load failed") })
	var load *agent.LoadError
	if prepared, err := sb.client.Prepared(context.Background()); prepared || !errors.As(err, &load) || !strings.Contains(load.Message, cfg.Images) {
		t.Errorf("Prepared error = %v; want missing directory", err)
	}
}

func TestServeRefusesToStartWithoutAStateDirectory(t *testing.T) {
	plain := processSpec(map[string]spec.Service{"web": {Command: []string{"true"}}})
	seeding := processSpec(map[string]spec.Service{"web": {Command: []string{"true"}}})
	seeding.Seed = []string{"true"}
	container := processSpec(map[string]spec.Service{"db": {Image: "img@sha256:" + strings.Repeat("f", 64)}})
	pulling := processSpec(map[string]spec.Service{"web": {Command: []string{"true"}}})
	pulling.Image.Pull = []string{"docker.io/library/postgres@sha256:" + strings.Repeat("a", 64)}
	for name, s := range map[string]*spec.Spec{"plain": plain, "seed": seeding, "container": container, "pull": pulling} {
		t.Run(name, func(t *testing.T) {
			cfg := config(t, s)
			cfg.State = ""
			l, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			if err := agent.Serve(context.Background(), l, cfg); err == nil || !strings.Contains(err.Error(), "state") {
				t.Fatalf("Serve = %v; want an error naming the state directory", err)
			}
		})
	}
}

//----//
// TESTS FOR the port bridges
//----//

func TestBridgeReachesAnyGuestPortBehindTheAgentToken(t *testing.T) {
	echo, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echo.Close()
	go func() {
		for {
			conn, err := echo.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}()
		}
	}()
	port := echo.Addr().(*net.TCPAddr).Port
	s := processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}})
	s.Ports = map[string]spec.Port{"mqtt": {Protocol: spec.ProtocolTLS, Guest: port + 1, Public: 8883}}
	cfg := config(t, s)
	cfg.Launch.AgentToken = "tok-5"
	sb := boot(t, cfg)
	ws := "ws" + strings.TrimPrefix(sb.base, "http") + "/tcp/" + strconv.Itoa(port)
	ctx := context.Background()

	if _, resp, err := websocket.Dial(ctx, ws, nil); err == nil || resp == nil || resp.StatusCode != http.StatusForbidden {
		t.Errorf("bridge without the token = %v, %v; want 403", resp, err)
	}
	for _, bad := range []string{"0", "65536", "08883", "web"} {
		if _, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(sb.base, "http")+"/tcp/"+bad, &websocket.DialOptions{HTTPHeader: http.Header{agent.TokenHeader: {"tok-5"}}}); err == nil || resp == nil || resp.StatusCode != http.StatusNotFound {
			t.Errorf("bridge to port %s = %v, %v; want 404", bad, resp, err)
		}
	}
	conn, _, err := websocket.Dial(ctx, ws, &websocket.DialOptions{HTTPHeader: http.Header{agent.TokenHeader: {"tok-5"}}})
	if err != nil {
		t.Fatalf("bridge with the token = %v", err)
	}
	stream := websocket.NetConn(ctx, conn, websocket.MessageBinary)
	defer stream.Close()
	if _, err := fmt.Fprint(stream, "ping"); err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 4)
	if _, err := io.ReadFull(stream, got); err != nil || string(got) != "ping" {
		t.Errorf("echo through the bridge = %q, %v", got, err)
	}
}
