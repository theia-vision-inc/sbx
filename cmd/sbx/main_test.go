package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"debug/buildinfo"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"log/slog"
	"maps"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/theia-vision-inc/sbx/agent"
	"github.com/theia-vision-inc/sbx/provider"
	"github.com/theia-vision-inc/sbx/spec"
)

const sbxToml = `name = "demo"
ready = ["true"]
secrets = ["API_KEY"]
deploy = ["sh", "-c", "cp release.txt deployed.txt"]

[image]
dockerfile = "Dockerfile"

[services.web]
command = ["sleep", "60"]

[ports.web]
protocol = "https"
guest = 8080

[ports.mqtt]
protocol = "tls"
guest = 8883
public = 8883
`

type result struct {
	stdout, stderr string
	code           int
}

// world is one machine's setup: a project, a config file, an in-process registry, a pin directory and an environment.
type world struct {
	t       *testing.T
	project string
	specArg string
	config  string
	state   string
	env     map[string]string
	builds  [][]string
}

func newWorld(t *testing.T, providerTable string) *world {
	t.Helper()
	root := t.TempDir()
	project := filepath.Join(root, "project")
	writeFile(t, filepath.Join(project, "sbx.toml"), sbxToml)
	writeFile(t, filepath.Join(project, "Dockerfile"), "FROM scratch\n")
	writeFile(t, filepath.Join(project, "release.txt"), "v1\n")
	writeFile(t, filepath.Join(project, ".dockerignore"), ".git\n")
	reg := httptest.NewServer(registry.New(registry.Logger(log.New(io.Discard, "", 0))))
	t.Cleanup(reg.Close)
	repo := strings.TrimPrefix(reg.URL, "http://") + "/sbx/demo"
	config := filepath.Join(root, "config.toml")
	state := filepath.Join(root, "fake.json")
	writeFile(t, filepath.Join(root, "sbx-agent-arm64"), "agent arm64\n")
	writeFile(t, filepath.Join(root, "sbx-agent-amd64"), "agent amd64\n")
	writeFile(t, config, fmt.Sprintf(`provider = "fake"
domain = "sbx.test"
pins = %q

[build]
repo = %q
agent = { arm64 = %q, amd64 = %q }

[providers.fake]
state = %q
%s
`, filepath.Join(root, "pins"), repo, filepath.Join(root, "sbx-agent-arm64"), filepath.Join(root, "sbx-agent-amd64"), state, providerTable))
	return &world{
		t:       t,
		project: project,
		specArg: filepath.Join(project, "sbx.toml"),
		config:  config,
		state:   state,
		env:     map[string]string{"API_KEY": "secret-value"},
	}
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// buildCLI stands in for docker buildx: it records the command line and pushes an image to the tag it names.
func (w *world) buildCLI(_ context.Context, args []string) error {
	w.builds = append(w.builds, args)
	for i, arg := range args {
		if arg == "--tag" {
			ref, err := name.ParseReference(args[i+1])
			if err != nil {
				return err
			}
			img, err := random.Image(64, 1)
			if err != nil {
				return err
			}
			return remote.Write(ref, img)
		}
	}
	return nil
}

func (w *world) lookupEnv(key string) (string, bool) {
	v, ok := w.env[key]
	return v, ok
}

// raw runs the CLI exactly as given; sbx adds --config and --spec after the command.
func (w *world) raw(args ...string) result {
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), args, system{stdout: &stdout, stderr: &stderr, lookupEnv: w.lookupEnv, build: w.buildCLI})
	return result{stdout: stdout.String(), stderr: stderr.String(), code: code}
}

func (w *world) sbx(command string, args ...string) result {
	return w.raw(append([]string{command, "--config", w.config, "--spec", w.specArg}, args...)...)
}

func (w *world) ok(command string, args ...string) result {
	w.t.Helper()
	r := w.sbx(command, args...)
	if r.code != 0 {
		w.t.Fatalf("sbx %s %v: exit %d\nstderr: %s", command, args, r.code, r.stderr)
	}
	return r
}

func (w *world) fails(command string, args ...string) string {
	w.t.Helper()
	r := w.sbx(command, args...)
	if r.code == 0 {
		w.t.Fatalf("sbx %s %v succeeded; want a failure\nstdout: %s", command, args, r.stdout)
	}
	if r.stdout != "" {
		w.t.Errorf("sbx %s %v failed but wrote stdout %q", command, args, r.stdout)
	}
	return r.stderr
}

func decode[T any](t *testing.T, r result) T {
	t.Helper()
	var v T
	if strings.Count(r.stdout, "\n") != 1 {
		t.Fatalf("stdout is not one line of JSON: %q", r.stdout)
	}
	if err := json.Unmarshal([]byte(r.stdout), &v); err != nil {
		t.Fatalf("stdout %q: %v", r.stdout, err)
	}
	return v
}

func gitCommit(t *testing.T, dir, message string) {
	t.Helper()
	for _, args := range [][]string{
		{"init", "-q"},
		{"add", "-A"},
		{"-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "-m", message},
	} {
		if args[0] == "init" {
			if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
				continue
			}
		}
		out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
}

// startAgent serves the real guest agent for the project's spec over guestDir, requiring token when it is set, and returns its address.
func startAgent(t *testing.T, specFile, guestDir, token string) string {
	t.Helper()
	s, err := spec.Load(specFile)
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- agent.Serve(ctx, l, agent.Config{
			Spec:   s,
			Launch: &agent.Launch{AgentToken: token, Secrets: map[string]string{"API_KEY": "k"}},
			Dir:    guestDir,
			State:  t.TempDir(),
			Log:    slog.New(slog.DiscardHandler),
		})
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return l.Addr().String()
}

type sandboxOut struct {
	ID      string            `json:"id"`
	State   string            `json:"state"`
	Image   string            `json:"image"`
	Arch    string            `json:"arch"`
	Expires string            `json:"expires"`
	URLs    map[string]string `json:"urls"`
}

//----//
// TESTS FOR run (every command against providers with different capabilities)
//----//

func TestEveryCommandWorksWithAnyProvider(t *testing.T) {
	cases := []struct {
		name     string
		table    string
		archs    []string
		lifetime string
		token    string
	}{
		{name: "arm64 with a lifetime cap, no raw TCP, a token-protected agent", table: "archs = [\"arm64\"]\nmax_lifetime = \"8h\"\n", archs: []string{"arm64"}, lifetime: "8h0m0s", token: "tok-123"},
		{name: "two architectures, raw TCP, no lifetime cap, an agent with no token", table: "archs = [\"amd64\", \"arm64\"]\nraw_tcp = true\n", archs: []string{"amd64", "arm64"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			guest := t.TempDir()
			guestSpec := filepath.Join(t.TempDir(), "sbx.toml")
			writeFile(t, guestSpec, sbxToml)
			agentAddr := startAgent(t, guestSpec, guest, tc.token)
			w := newWorld(t, tc.table+fmt.Sprintf("agent = %q\nagent_token = %q\n", "http://"+agentAddr, tc.token))
			gitCommit(t, w.project, "first")

			built := decode[struct {
				Image string   `json:"image"`
				Archs []string `json:"archs"`
				Built []string `json:"built"`
			}](t, w.ok("build"))
			if len(built.Image) != 64 || !slices.Equal(built.Archs, tc.archs) || !slices.Equal(built.Built, tc.archs) {
				t.Fatalf("build = %+v; want a key, archs %v and every one built", built, tc.archs)
			}
			if len(w.builds) != len(tc.archs) {
				t.Fatalf("build ran %d builds; want one per provider arch", len(w.builds))
			}

			published := decode[struct {
				Image string    `json:"image"`
				Archs []string  `json:"archs"`
				Built *[]string `json:"built"`
				Pin   string    `json:"pin"`
			}](t, w.ok("publish"))
			if published.Image != built.Image || published.Pin != "demo" || len(w.builds) != len(tc.archs) || published.Built == nil || len(*published.Built) != 0 {
				t.Fatalf("publish = %+v after %d builds; want the same key, pin demo and a cache hit that reports built []", published, len(w.builds))
			}

			r := w.ok("new")
			created := decode[sandboxOut](t, r)
			if created.ID == "" {
				t.Fatalf("new printed no id: %s", r.stdout)
			}
			wantURLs := map[string]string{
				"web":  "https://web-" + created.ID + ".sbx.test",
				"mqtt": "tls://mqtt-" + created.ID + ".sbx.test:8883",
			}
			if fmt.Sprint(created.URLs) != fmt.Sprint(wantURLs) {
				t.Errorf("new urls = %v; want %v", created.URLs, wantURLs)
			}
			if reported := strings.Contains(r.stderr, "max_lifetime="+tc.lifetime); tc.lifetime != "" && !reported {
				t.Errorf("new stderr %q does not report the %s lifetime cap", r.stderr, tc.lifetime)
			}
			if tc.lifetime == "" && strings.Contains(r.stderr, "max_lifetime") {
				t.Errorf("new reported a lifetime cap the provider lacks: %q", r.stderr)
			}
			if tc.lifetime != "" && created.Expires == "" {
				t.Errorf("new printed no expiry for a capped provider")
			}

			listed := decode[[]sandboxOut](t, w.ok("ls"))
			if len(listed) != 1 || listed[0].ID != created.ID || listed[0].Image != built.Image || listed[0].Arch != tc.archs[0] || listed[0].State != "running" {
				t.Fatalf("ls = %+v; want the one sandbox on %s", listed, tc.archs[0])
			}

			prefix := created.ID[:4]
			if got := decode[sandboxOut](t, w.ok("url", prefix)); fmt.Sprint(got.URLs) != fmt.Sprint(wantURLs) || got.ID != created.ID {
				t.Errorf("url %s = %+v", prefix, got)
			}

			r = w.sbx("exec", prefix, "--", "sh", "-c", `printf 'out\033[31m\n'; printf 'err\rfailed\n' >&2; exit 3`)
			if r.code != 3 || r.stdout != "out\x1b[31m\n" || !strings.Contains(r.stderr, "err\rfailed\n") {
				t.Errorf("exec exit %d, stdout %q, stderr %q; want exit 3 with the command's own output", r.code, r.stdout, r.stderr)
			}

			writeFile(t, filepath.Join(w.project, "release.txt"), "v2\n")
			gitCommit(t, w.project, "second")
			writeFile(t, filepath.Join(w.project, "release.txt"), "uncommitted\n")
			deployed := decode[struct {
				ID       string `json:"id"`
				Revision string `json:"revision"`
			}](t, w.ok("deploy", prefix))
			head, err := exec.Command("git", "-C", w.project, "rev-parse", "HEAD").Output()
			if err != nil {
				t.Fatal(err)
			}
			if deployed.ID != created.ID || deployed.Revision != strings.TrimSpace(string(head)) {
				t.Errorf("deploy = %+v; want id %s and revision %s", deployed, created.ID, head)
			}
			if body, err := os.ReadFile(filepath.Join(guest, "deployed.txt")); err != nil || string(body) != "v2\n" {
				t.Errorf("guest deployed.txt = %q, %v; want the last commit's release.txt", body, err)
			}

			recreated := decode[sandboxOut](t, w.ok("recreate", prefix))
			wantURLs = map[string]string{
				"web":  "https://web-" + recreated.ID + ".sbx.test",
				"mqtt": "tls://mqtt-" + recreated.ID + ".sbx.test:8883",
			}
			if recreated.ID == "" || recreated.ID == created.ID || recreated.Image != built.Image || recreated.Arch != tc.archs[0] || recreated.State != "running" || fmt.Sprint(recreated.URLs) != fmt.Sprint(wantURLs) {
				t.Fatalf("recreate = %+v; want a new running sandbox on %s for %s with its URLs", recreated, built.Image, tc.archs[0])
			}
			if listed := decode[[]sandboxOut](t, w.ok("ls")); len(listed) != 1 || listed[0].ID != recreated.ID {
				t.Fatalf("ls after recreate = %+v; want only %s", listed, recreated.ID)
			}

			prefix = recreated.ID[:4]
			if got := decode[sandboxOut](t, w.ok("rm", prefix)); got.ID != recreated.ID {
				t.Errorf("rm = %+v", got)
			}
			if got := decode[sandboxOut](t, w.ok("rm", recreated.ID)); got.ID != recreated.ID {
				t.Errorf("a second rm = %+v; want it idempotent", got)
			}
			if listed := decode[[]sandboxOut](t, w.ok("ls")); len(listed) != 0 {
				t.Errorf("ls after rm = %+v", listed)
			}
		})
	}
}

//----//
// TESTS FOR resumeCommand (a suspended sandbox back to running)
//----//

func TestResumeStartsASuspendedSandboxAgain(t *testing.T) {
	w := newWorld(t, "archs = [\"arm64\"]\n")
	writeFile(t, w.state, `{"published":["abc-arm64"],"sandboxes":[{"ID":"idle111","State":"suspended","Image":"abc","Arch":"arm64"}]}`)
	w.env = map[string]string{}
	got := decode[sandboxOut](t, w.ok("resume", "idle"))
	if got.ID != "idle111" || got.State != "running" || got.Image != "abc" || got.Arch != "arm64" {
		t.Fatalf("resume of a suspended sandbox = %+v; want idle111 running on image abc for arm64", got)
	}
	if listed := decode[[]sandboxOut](t, w.ok("ls")); len(listed) != 1 || listed[0].State != "running" {
		t.Fatalf("ls after resume = %+v; want idle111 running", listed)
	}
	if again := decode[sandboxOut](t, w.ok("resume", "idle111")); again.ID != "idle111" || again.State != "running" {
		t.Errorf("resume of a running sandbox = %+v; want it left running", again)
	}
	if stderr := w.fails("resume", "zzz"); !strings.Contains(stderr, "no sandbox zzz") {
		t.Errorf("resume of an unknown id = %q; want not found", stderr)
	}
}

func TestResumePassesOnTheProvidersRefusal(t *testing.T) {
	w := newWorld(t, "archs = [\"arm64\"]\nresume_error = \"the snapshot expired\"\n")
	writeFile(t, w.state, `{"published":["abc-arm64"],"sandboxes":[{"ID":"idle111","State":"suspended","Image":"abc","Arch":"arm64"}]}`)
	if stderr := w.fails("resume", "idle"); !strings.Contains(stderr, "sbx: ") || !strings.Contains(stderr, "the snapshot expired") {
		t.Errorf("resume the provider refuses = %q; want sbx: and the provider's message", stderr)
	}
}

//----//
// TESTS FOR recreateCommand (a sandbox past its lifetime, on its own image)
//----//

func TestRecreateRelaunchesAnExpiredSandboxOnItsImage(t *testing.T) {
	w := newWorld(t, "archs = [\"arm64\"]\n")
	writeFile(t, w.state, `{"published":["abc-arm64"],"sandboxes":[{"ID":"old111","State":"terminated","Image":"abc","Arch":"arm64"}]}`)
	got := decode[sandboxOut](t, w.ok("recreate", "old111"))
	if got.ID == "" || got.ID == "old111" || got.Image != "abc" || got.Arch != "arm64" {
		t.Fatalf("recreate of an expired sandbox = %+v; want a new sandbox on image abc for arm64", got)
	}
	if stderr := w.fails("recreate", "zzz"); !strings.Contains(stderr, "no sandbox zzz") {
		t.Errorf("recreate of an unknown id = %q; want not found", stderr)
	}
	w.env = map[string]string{}
	if stderr := w.fails("recreate", got.ID); !strings.Contains(stderr, "API_KEY") {
		t.Errorf("recreate without the spec's secrets = %q; want the missing name", stderr)
	}
}

func TestRecreateNamesTheNewSandboxWhenTheOldOneOutlivesIt(t *testing.T) {
	w := newWorld(t, "archs = [\"arm64\"]\nterminate_error = \"the host refused\"\n")
	writeFile(t, w.state, `{"published":["abc-arm64"],"sandboxes":[{"ID":"old111","State":"running","Image":"abc","Arch":"arm64"}]}`)
	stderr := w.fails("recreate", "old")
	listed := decode[[]sandboxOut](t, w.ok("ls"))
	if len(listed) != 2 || !strings.Contains(stderr, "the host refused") {
		t.Fatalf("recreate whose terminate fails = %q with %+v listed; want the refusal and both sandboxes", stderr, listed)
	}
	for _, sb := range listed {
		if sb.ID != "old111" && !strings.Contains(stderr, sb.ID) {
			t.Errorf("recreate stderr %q does not name the new sandbox %s", stderr, sb.ID)
		}
	}
}

//----//
// TESTS FOR run (setup is one login and one config file)
//----//

func TestSetupIsOneConfigFile(t *testing.T) {
	w := newWorld(t, "archs = [\"arm64\"]\nroute = \"tcp://127.0.0.1:1\"\n")
	home := t.TempDir()
	writeFile(t, filepath.Join(home, "sbx", "config.toml"), mustRead(t, w.config))
	w.env = map[string]string{"XDG_CONFIG_HOME": home, "API_KEY": "secret-value"}
	t.Chdir(w.project)

	run := func(args ...string) result {
		t.Helper()
		r := w.raw(args...)
		if r.code != 0 {
			t.Fatalf("sbx %v: exit %d\n%s", args, r.code, r.stderr)
		}
		return r
	}
	run("build")
	run("publish")
	created := decode[sandboxOut](t, run("new"))
	if r := run("exec", created.ID, "--", "echo", "hi"); r.stdout != "hi\n" {
		t.Errorf("exec = %q", r.stdout)
	}
	if got := decode[sandboxOut](t, run("url", created.ID)); got.URLs["web"] != "https://web-"+created.ID+".sbx.test" {
		t.Errorf("url = %+v", got)
	}
	run("rm", created.ID)

	var state struct{ Launched []map[string]string }
	if err := json.Unmarshal([]byte(mustRead(t, w.state)), &state); err != nil {
		t.Fatal(err)
	}
	if len(state.Launched) != 1 || state.Launched[0]["API_KEY"] != "secret-value" {
		t.Errorf("launched with secrets %v; want API_KEY from the environment", state.Launched)
	}
}

func TestConfigPathPrecedence(t *testing.T) {
	w := newWorld(t, "archs = [\"arm64\"]\n")
	home := t.TempDir()
	writeFile(t, filepath.Join(home, ".config", "sbx", "config.toml"), mustRead(t, w.config))
	for _, env := range []map[string]string{
		{"HOME": home},
		{"HOME": "/nonexistent", "XDG_CONFIG_HOME": filepath.Join(home, ".config")},
		{"HOME": "/nonexistent", "SBX_CONFIG": w.config},
	} {
		w.env = env
		if r := w.raw("ls"); r.code != 0 || r.stdout != "[]\n" {
			t.Errorf("ls with %v = %+v", env, r)
		}
	}
	w.env = map[string]string{"HOME": "/nonexistent", "SBX_CONFIG": "/nonexistent/config.toml"}
	if r := w.raw("ls", "--config", w.config); r.code != 0 {
		t.Errorf("--config did not win over SBX_CONFIG: %+v", r)
	}
	if r := w.raw("ls"); r.code == 0 || !strings.Contains(r.stderr, "/nonexistent/config.toml") {
		t.Errorf("a missing config file = %+v; want an error naming it", r)
	}
}

func mustRead(t *testing.T, path string) string {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

//----//
// TESTS FOR resolveID (ids by unique prefix)
//----//

func TestIDsByUniquePrefix(t *testing.T) {
	w := newWorld(t, "archs = [\"arm64\"]\n")
	writeFile(t, w.state, `{"sandboxes":[{"ID":"abc","State":"running"},{"ID":"abc111","State":"running"},{"ID":"abc222","State":"running"},{"ID":"def333","State":"running"}]}`)

	if got := decode[sandboxOut](t, w.ok("url", "def")); got.ID != "def333" {
		t.Errorf("url def = %+v; want def333", got)
	}
	if got := decode[sandboxOut](t, w.ok("url", "abc")); got.ID != "abc" {
		t.Errorf("url abc = %+v; want the exact id to win", got)
	}
	if got := decode[sandboxOut](t, w.ok("url", "abc1")); got.ID != "abc111" {
		t.Errorf("url abc1 = %+v; want abc111", got)
	}
	if stderr := w.fails("exec", "ab", "--", "true"); !strings.Contains(stderr, "abc111") || !strings.Contains(stderr, "abc222") || !strings.Contains(stderr, "ambiguous") {
		t.Errorf("an ambiguous prefix = %q; want the matches listed", stderr)
	}
	if stderr := w.fails("deploy", "zzz"); !strings.Contains(stderr, "no sandbox zzz") {
		t.Errorf("an unknown prefix = %q; want not found", stderr)
	}
	if got := decode[sandboxOut](t, w.ok("rm", "zzz")); got.ID != "zzz" {
		t.Errorf("rm of an unknown id = %+v; want it idempotent", got)
	}
}

//----//
// TESTS FOR run (refusals)
//----//

func TestNewRefusesAMissingPin(t *testing.T) {
	w := newWorld(t, "archs = [\"arm64\"]\n")
	stderr := w.fails("new", "--pin", "demo/pr-7")
	if !strings.Contains(stderr, "demo/pr-7") || !strings.Contains(stderr, filepath.Join(filepath.Dir(w.config), "pins")) {
		t.Errorf("a missing pin = %q; want the pin and its location named", stderr)
	}
}

func TestNewReportsRegistryAccessDenied(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			w := newWorld(t, `archs = ["arm64"]`)
			w.ok("publish")
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.Contains(r.URL.Path, "/manifests/") {
					w.WriteHeader(status)
				}
			}))
			t.Cleanup(server.Close)
			host := strings.TrimPrefix(server.URL, "http://")
			writeFile(t, w.config, regexp.MustCompile(`repo = "[^"]+"`).ReplaceAllString(mustRead(t, w.config), `repo = "`+host+`/sbx/demo"`))
			stderr := w.fails("new")
			if !strings.Contains(stderr, "log in to "+host) || !strings.Contains(stderr, "pull permissions") ||
				strings.Contains(stderr, "never built") || strings.Contains(stderr, "sbx publish") {
				t.Errorf("new = %q; want registry login and pull advice, not a missing build", stderr)
			}
		})
	}
}

func TestNewRefusesAnArchitectureNobodyBuilt(t *testing.T) {
	w := newWorld(t, "archs = [\"arm64\"]\n")
	w.ok("publish")
	writeFile(t, w.config, strings.Replace(mustRead(t, w.config), `archs = ["arm64"]`, `archs = ["amd64"]`, 1))
	if stderr := w.fails("new"); !strings.Contains(stderr, "amd64") || !strings.Contains(stderr, "sbx publish --provider fake") {
		t.Errorf("new on an architecture the pin was never built for = %q; want the architecture and sbx publish --provider fake named", stderr)
	}
}

func TestBuildRefusesAnArchitectureWithNoAgentBinary(t *testing.T) {
	w := newWorld(t, "archs = [\"amd64\", \"arm64\"]\n")
	writeFile(t, w.config, regexp.MustCompile(`arm64 = "[^"]*", `).ReplaceAllString(mustRead(t, w.config), ""))
	for _, command := range []string{"build", "publish"} {
		if stderr := w.fails(command); !strings.Contains(stderr, "build.agent.arm64") {
			t.Errorf("%s with no arm64 agent = %q; want build.agent.arm64 named", command, stderr)
		}
	}
	if len(w.builds) != 0 {
		t.Errorf("built %q before refusing", w.builds)
	}
}

func TestNewRefusesMissingSecrets(t *testing.T) {
	w := newWorld(t, "archs = [\"arm64\"]\n")
	w.ok("publish")
	w.env = map[string]string{}
	if stderr := w.fails("new"); !strings.Contains(stderr, "API_KEY") {
		t.Errorf("missing secrets = %q; want API_KEY named", stderr)
	}
}

func TestConfigErrorsNameTheField(t *testing.T) {
	w := newWorld(t, "archs = [\"arm64\"]\ncolour = \"red\"\n")
	if stderr := w.fails("ls"); !strings.Contains(stderr, "providers.fake.colour") {
		t.Errorf("an unknown provider field = %q", stderr)
	}
	for _, key := range []string{"domain", "Domain", "REPO"} {
		w = newWorld(t, fmt.Sprintf("archs = [\"arm64\"]\n%s = \"x\"\n", key))
		if stderr := w.fails("ls"); !strings.Contains(stderr, "providers.fake."+key) {
			t.Errorf("a shared field %s in a provider table = %q", key, stderr)
		}
	}
	w = newWorld(t, "archs = [\"arm64\"]\n[providers.nope]\n")
	if stderr := w.fails("ls"); !strings.Contains(stderr, "providers.nope") || !strings.Contains(stderr, "lambda-microvm") {
		t.Errorf("an unknown provider table = %q", stderr)
	}
	w = newWorld(t, "archs = [\"arm64\"]\n")
	writeFile(t, w.config, "colour = 1\n"+mustRead(t, w.config))
	if stderr := w.fails("ls"); !strings.Contains(stderr, "colour") || !strings.Contains(stderr, "line 1") {
		t.Errorf("an unknown field = %q", stderr)
	}
	w = newWorld(t, "archs = [\"arm64\"]\n")
	writeFile(t, w.config, strings.Replace(mustRead(t, w.config), `domain = "sbx.test"`, "domain = 5", 1))
	if stderr := w.fails("ls"); !strings.Contains(stderr, "domain") || !strings.Contains(stderr, "line 2") {
		t.Errorf("a wrong type = %q", stderr)
	}
	w = newWorld(t, "archs = [\"arm64\"]\n")
	writeFile(t, w.config, strings.Replace(mustRead(t, w.config), "agent = { arm64", "agent = { riscv64 = \"x\", arm64", 1))
	if stderr := w.fails("ls"); !strings.Contains(stderr, "riscv64") || !strings.Contains(stderr, "line 7") {
		t.Errorf("an unknown agent architecture = %q", stderr)
	}
	w = newWorld(t, "archs = [\"arm64\"]\n")
	if stderr := w.fails("ls", "--provider", "nope"); !strings.Contains(stderr, "nope") || !strings.Contains(stderr, "lambda-microvm") {
		t.Errorf("--provider nope = %q", stderr)
	}
	writeFile(t, w.config, strings.Replace(mustRead(t, w.config), `provider = "fake"`, "", 1))
	if stderr := w.fails("ls"); !strings.Contains(stderr, "--provider") {
		t.Errorf("no provider = %q", stderr)
	}
	if r := w.sbx("ls", "--provider", "fake"); r.code != 0 {
		t.Errorf("--provider without a default = %+v", r)
	}
}

//----//
// TESTS FOR providers (every provider in the registry, decoded from its own table)
//----//

func TestEveryProviderDecodesItsOwnTable(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	for _, name := range []string{"VERCEL_TOKEN", "VERCEL_TEAM_ID", "VERCEL_PROJECT_ID", "MODAL_TOKEN_ID", "MODAL_TOKEN_SECRET"} {
		t.Setenv(name, "test-"+name)
	}
	w := newWorld(t, "archs = [\"arm64\"]\n")
	tables := fmt.Sprintf(`
[providers.vercel]
vcr = "vcr.vercel.com/acme/sandbox/demo"
arch = "arm64"
vcpus = 4

[providers.modal]
app = "sbx-demo"
registry_secret = "sbx-registry"
egress = ["api.github.com"]
memory_mib = 8192

[providers.local]
dir = %q
memory_mib = 2048
cpus = 2
disk_gib = 8
`, t.TempDir())
	writeFile(t, w.config, mustRead(t, w.config)+tables)
	c, err := loadConfig(w.config)
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"vercel": "*vercel.Provider", "modal": "*modal.Provider", "local": "*local.Provider"} {
		p, err := providers[name](context.Background(), c, name)
		if err != nil || fmt.Sprintf("%T", p) != want {
			t.Errorf("provider %s = %T, %v; want a %s from its table", name, p, err, want)
			continue
		}
		if archs := p.Capabilities().Archs; name == "vercel" && !slices.Equal(archs, []string{"arm64"}) {
			t.Errorf("vercel with arch = \"arm64\" runs %v, want arm64 only", archs)
		}
	}
	if listed := decode[[]sandboxOut](t, w.ok("ls", "--provider", "local")); len(listed) != 0 {
		t.Errorf("ls --provider local on an empty runtime directory = %+v", listed)
	}

	writeFile(t, w.config, mustRead(t, w.config)+"vrc = \"typo\"\n")
	if stderr := w.fails("ls", "--provider", "local"); !strings.Contains(stderr, "providers.local.vrc") {
		t.Errorf("an unknown field in a provider's table = %q; want it named", stderr)
	}
}

func TestUsage(t *testing.T) {
	w := newWorld(t, "archs = [\"arm64\"]\n")
	for _, tc := range []struct {
		args []string
		code int
	}{
		{nil, 2},
		{[]string{"frobnicate"}, 2},
		{[]string{"exec", "--config", w.config, "abc"}, 2},
		{[]string{"url"}, 2},
		{[]string{"version", "extra"}, 2},
		{[]string{"publish", "--help"}, 0},
	} {
		r := w.raw(tc.args...)
		if r.code != tc.code || r.stdout != "" || !strings.Contains(strings.TrimSpace(r.stderr), "\n") {
			t.Errorf("sbx %v = %+v; want multiline usage on stderr and exit %d", tc.args, r, tc.code)
		}
	}
}

func TestDeployNeedsACommit(t *testing.T) {
	w := newWorld(t, "archs = [\"arm64\"]\nagent = \"http://127.0.0.1:1\"\n")
	writeFile(t, w.state, `{"sandboxes":[{"ID":"abc","State":"running"}]}`)
	if stderr := w.fails("deploy", "abc"); !strings.Contains(stderr, "git") {
		t.Errorf("deploy outside a repository = %q; want git's refusal", stderr)
	}
}

func TestDeployNamesTheProvidersFailure(t *testing.T) {
	w := newWorld(t, "archs = [\"arm64\"]\nagent = \"http://127.0.0.1:1\"\n")
	writeFile(t, w.state, `{"sandboxes":[{"ID":"abc","State":"running"}]}`)
	gitCommit(t, w.project, "first")
	stderr := w.fails("deploy", "abc")
	if _, failure, _ := strings.Cut(stderr, "sbx: "); !strings.Contains(failure, "127.0.0.1:1") || !strings.Contains(failure, "connection refused") {
		t.Errorf("deploy to an agent that is down = %q; want its failure to name the refusal", stderr)
	}
}

//----//
// TESTS FOR ingress
//----//

const mqttPort = "[ports.mqtt]\nprotocol = \"tls\"\nguest = 8883\npublic = 8883\n"

func TestIngressRoutesPublicNamesAndStopsWhenIdle(t *testing.T) {
	w := newWorld(t, fmt.Sprintf("archs = [\"arm64\"]\nroute = %q\n", guest(t, "hello from the guest")))
	writeFile(t, w.state, `{"sandboxes":[{"ID":"abc","State":"running"}]}`)
	writeFile(t, w.specArg, strings.Replace(sbxToml, mqttPort, "", 1))
	front, done := startIngress(t, w)
	if body := getThrough(t, front, "https://web-abc.sbx.test/"); body != "hello from the guest" {
		t.Errorf("web-abc answered %q", body)
	}
	stopsWhenIdle(t, done)
}

func TestIngressResolvesNamesThroughEveryProvider(t *testing.T) {
	w := newWorld(t, fmt.Sprintf("archs = [\"arm64\"]\nroute = %q\n", guest(t, "on fake")))
	writeFile(t, w.state, `{"sandboxes":[{"ID":"abc","State":"running"}]}`)
	other := filepath.Join(t.TempDir(), "other.json")
	writeFile(t, other, `{"sandboxes":[{"ID":"def","State":"running"}]}`)
	writeFile(t, w.config, mustRead(t, w.config)+fmt.Sprintf("\n[providers.fake-other]\nstate = %q\narchs = [\"amd64\"]\nroute = %q\n", other, guest(t, "on fake-other")))
	writeFile(t, w.specArg, strings.Replace(sbxToml, mqttPort, "", 1))
	front, done := startIngress(t, w)
	for url, want := range map[string]string{"https://web-abc.sbx.test/": "on fake", "https://web-def.sbx.test/": "on fake-other"} {
		if body := getThrough(t, front, url); body != want {
			t.Errorf("%s answered %q; want %q", url, body, want)
		}
	}
	stopsWhenIdle(t, done)
}

func TestIngressPassesTLSPortsThroughUntouched(t *testing.T) {
	upstream := httptest.NewTLSServer(http.NotFoundHandler())
	t.Cleanup(upstream.Close)
	w := newWorld(t, fmt.Sprintf("archs = [\"arm64\"]\nroute = %q\n", "tcp://"+upstream.Listener.Addr().String()))
	writeFile(t, w.state, `{"sandboxes":[{"ID":"abc","State":"running"}]}`)
	_, port, err := net.SplitHostPort(freeAddress(t))
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, w.specArg, strings.Replace(sbxToml, "public = 8883", "public = "+port, 1))
	_, done := startIngress(t, w)
	var conn *tls.Conn
	deadline := time.Now().Add(5 * time.Second)
	for conn == nil {
		conn, err = tls.Dial("tcp", net.JoinHostPort("127.0.0.1", port), &tls.Config{ServerName: "mqtt-abc.sbx.test", InsecureSkipVerify: true})
		if err != nil && time.Now().After(deadline) {
			t.Fatalf("the passthrough port never reached the guest: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if peer := conn.ConnectionState().PeerCertificates; len(peer) == 0 || !bytes.Equal(peer[0].Raw, upstream.Certificate().Raw) {
		t.Errorf("mqtt-abc presented another certificate than the guest's own")
	}
	conn.Close()
	stopsWhenIdle(t, done)
}

func TestIngressRoutesTLSPortsSharingAPublicPort(t *testing.T) {
	answering := func(body string) *httptest.Server {
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, body) }))
		t.Cleanup(server.Close)
		return server
	}
	core, config := answering("guest 4443"), answering("guest 4444")
	front := freeAddress(t)
	_, port, _ := net.SplitHostPort(front)
	w := newWorld(t, fmt.Sprintf("archs = [\"arm64\"]\n[providers.fake.routes]\n4443 = %q\n4444 = %q\n", "tcp://"+core.Listener.Addr().String(), "tcp://"+config.Listener.Addr().String()))
	writeFile(t, w.state, `{"sandboxes":[{"ID":"abc","State":"running"}]}`)
	shared := fmt.Sprintf("[ports.core]\nprotocol = \"tls\"\nguest = 4443\npublic = %[1]s\n\n[ports.config]\nprotocol = \"tls\"\nguest = 4444\npublic = %[1]s\n", port)
	writeFile(t, w.specArg, strings.Replace(sbxToml, mqttPort, shared, 1))
	_, done := startIngress(t, w)
	for url, want := range map[string]string{"https://core-abc.sbx.test/": "guest 4443", "https://config-abc.sbx.test/": "guest 4444"} {
		if body := getThrough(t, front, url); body != want {
			t.Errorf("%s answered %q; want %q", url, body, want)
		}
	}
	stopsWhenIdle(t, done)
}

func TestIngressFailsAndFreesTheFrontWhenAPassthroughPortIsTaken(t *testing.T) {
	w := newWorld(t, "archs = [\"arm64\"]\n")
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { taken.Close() })
	_, port, _ := net.SplitHostPort(taken.Addr().String())
	writeFile(t, w.specArg, strings.Replace(sbxToml, "public = 8883", "public = "+port, 1))
	front := ingressConfig(t, w)
	if stderr := w.fails("ingress"); !strings.Contains(stderr, port) {
		t.Errorf("ingress with its passthrough port taken = %q; want the port named", stderr)
	}
	l, err := net.Listen("tcp", front)
	if err != nil {
		t.Fatalf("the front address is still held after the ingress failed: %v", err)
	}
	l.Close()
}

// guest serves body over HTTP and returns the fake's tcp:// route to it.
func guest(t *testing.T, body string) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, body) }))
	t.Cleanup(server.Close)
	return "tcp://" + strings.TrimPrefix(server.URL, "http://")
}

// ingressConfig gives the world an [ingress] table on a free front address with a self-signed wildcard, idle after a second.
func ingressConfig(t *testing.T, w *world) string {
	t.Helper()
	certFile := selfSigned(t)
	front := freeAddress(t)
	writeFile(t, w.config, mustRead(t, w.config)+fmt.Sprintf("\n[ingress]\nlisten = %q\nidle = \"1s\"\ncert = %q\nkey = %q\n", front, certFile, certFile))
	return front
}

func startIngress(t *testing.T, w *world) (string, <-chan result) {
	t.Helper()
	front := ingressConfig(t, w)
	done := make(chan result, 1)
	go func() { done <- w.sbx("ingress") }()
	return front, done
}

// getThrough fetches url through the ingress at front, retrying until it answers.
func getThrough(t *testing.T, front, url string) string {
	t.Helper()
	client := &http.Client{Transport: &http.Transport{
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, front)
		},
	}}
	defer client.CloseIdleConnections()
	deadline := time.Now().Add(5 * time.Second)
	for {
		resp, err := client.Get(url)
		if err == nil {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			return string(body)
		}
		if time.Now().After(deadline) {
			t.Fatalf("the ingress never answered %s: %v", url, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func stopsWhenIdle(t *testing.T, done <-chan result) {
	t.Helper()
	select {
	case r := <-done:
		if r.code != 0 || r.stdout != "" {
			t.Errorf("ingress = %+v; want a clean idle stop and nothing on stdout", r)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the ingress did not stop when idle")
	}
}

func freeAddress(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().String()
}

func selfSigned(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "*.sbx.test"},
		DNSNames:     []string{"*.sbx.test"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "wildcard.pem")
	pemBody := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	pemBody = append(pemBody, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})...)
	writeFile(t, path, string(pemBody))
	return path
}

//----//
// TESTS FOR versionCommand (the build's version as JSON, with no config file)
//----//

func TestVersionPrintsTheBuildsVersion(t *testing.T) {
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), []string{"version"}, system{stdout: &stdout, stderr: &stderr, version: "v1.2.3"})
	if code != 0 || stdout.String() != "{\"version\":\"v1.2.3\"}\n" || stderr.Len() != 0 {
		t.Errorf("sbx version = %d, stdout %q, stderr %q; want exit 0, the version as JSON and nothing on stderr", code, stdout.String(), stderr.String())
	}
}

func TestTheBuiltBinaryReportsItsModuleVersion(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "sbx")
	args := []string{"build", "-o", bin}
	if info, _ := debug.ReadBuildInfo(); slices.Contains(info.Settings, debug.BuildSetting{Key: "-race", Value: "true"}) {
		args = append(args, "-race")
	}
	if out, err := exec.CommandContext(t.Context(), "go", append(args, ".")...).CombinedOutput(); err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	out, err := exec.CommandContext(t.Context(), bin, "version").Output()
	if err != nil {
		t.Fatalf("sbx version: %v", err)
	}
	info, err := buildinfo.ReadFile(bin)
	if err != nil {
		t.Fatalf("read build info: %v", err)
	}
	var got struct{ Version string }
	if err := json.Unmarshal(out, &got); err != nil || got.Version != info.Main.Version {
		t.Errorf("sbx version printed %q; want the module version Go stamped into the build, %q", out, info.Main.Version)
	}
}

//----//
// TESTS FOR capabilitiesCommand (a provider's declared capabilities as JSON)
//----//

func TestCapabilitiesPrintsTheProvidersCapabilities(t *testing.T) {
	w := newWorld(t, "archs = [\"amd64\", \"arm64\"]\nmax_lifetime = \"8h\"\nraw_tcp = true\n")
	got := decode[map[string]any](t, w.ok("capabilities"))
	want := map[string]any{
		"isolation":       "other",
		"hosting":         "self-hosted",
		"memory_snapshot": false,
		"auto_resume":     false,
		"max_lifetime":    "8h0m0s",
		"raw_tcp":         true,
		"archs":           []any{"amd64", "arm64"},
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("capabilities = %v; want %v", got, want)
	}

	w = newWorld(t, "archs = [\"arm64\"]\n")
	if got := decode[map[string]any](t, w.ok("capabilities", "--provider", "fake")); got["max_lifetime"] != nil || fmt.Sprint(got["archs"]) != "[arm64]" {
		t.Errorf("capabilities of a provider with no lifetime cap = %v; want max_lifetime left out", got)
	}
	if r := w.sbx("capabilities", "extra"); r.code != 2 {
		t.Errorf("capabilities with an argument = %+v; want usage", r)
	}
}

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func startEcho(t *testing.T, addr string) net.Listener {
	t.Helper()
	l, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() { io.Copy(c, c); c.Close() }()
		}
	}()
	return l
}

func routeLookups(t *testing.T, routeLog string) int {
	t.Helper()
	b, err := os.ReadFile(routeLog)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return bytes.Count(b, []byte("\n"))
}

func runForward(t *testing.T, w *world, args ...string) (string, context.CancelFunc, <-chan int) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	stdout := &lockedBuffer{}
	done := make(chan int, 1)
	go func() {
		done <- run(ctx, append([]string{"forward", "--config", w.config, "--spec", w.specArg}, args...), system{stdout: stdout, stderr: io.Discard, lookupEnv: w.lookupEnv, build: w.buildCLI})
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if line := stdout.String(); strings.HasSuffix(line, "\n") {
			return decode[struct {
				Listen string `json:"listen"`
			}](t, result{stdout: line}).Listen, cancel, done
		}
		if time.Now().After(deadline) {
			cancel()
			t.Fatal("sbx forward never printed its listen address")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func startForward(t *testing.T, w *world, args ...string) string {
	t.Helper()
	listen, cancel, done := runForward(t, w, args...)
	t.Cleanup(func() {
		cancel()
		select {
		case code := <-done:
			if code != 0 {
				t.Errorf("sbx forward exited %d after its context ended; want 0", code)
			}
		case <-time.After(5 * time.Second):
			t.Error("sbx forward did not stop when its context ended")
		}
	})
	return listen
}

func echoes(t *testing.T, addr string) bool {
	t.Helper()
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(conn, "ping"); err != nil {
		return false
	}
	got := make([]byte, 4)
	_, err = io.ReadFull(conn, got)
	return err == nil && string(got) == "ping"
}

func TestForwardTunnelsToTheGuestPort(t *testing.T) {
	guest := freeAddress(t)
	startEcho(t, guest)
	w := newWorld(t, fmt.Sprintf("archs = [\"arm64\"]\n[providers.fake.routes]\n9222 = %q\n", "tcp://"+guest))
	writeFile(t, w.state, `{"sandboxes":[{"ID":"abc","State":"running"}]}`)
	listen := startForward(t, w, "--listen", "127.0.0.1:0", "ab", "9222")
	if !echoes(t, listen) {
		t.Error("bytes sent to the forwarded port did not echo back from the guest")
	}
}

func TestForwardReachesAnUnpublishedPortThroughTheAgentBridge(t *testing.T) {
	guest := freeAddress(t)
	startEcho(t, guest)
	_, port, _ := net.SplitHostPort(guest)
	guestSpec := filepath.Join(t.TempDir(), "sbx.toml")
	writeFile(t, guestSpec, sbxToml)
	agentAddr := startAgent(t, guestSpec, t.TempDir(), "tok-fwd")
	w := newWorld(t, fmt.Sprintf("archs = [\"arm64\"]\nagent_token = \"tok-fwd\"\n[providers.fake.routes]\n%s = %q\n", port, "ws://"+agentAddr+"/tcp/"+port))
	writeFile(t, w.state, `{"sandboxes":[{"ID":"abc","State":"running"}]}`)
	listen := startForward(t, w, "abc", port)
	if !echoes(t, listen) {
		t.Error("bytes sent to the forwarded port did not echo back through the agent's bridge")
	}
}

func startEchoAfterEOF(t *testing.T, addr string) {
	t.Helper()
	l, err := net.Listen("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				request, _ := io.ReadAll(c)
				c.Write(request)
			}()
		}
	}()
}

func TestForwardDeliversTheResponseAfterTheClientHalfCloses(t *testing.T) {
	for _, bridged := range []bool{false, true} {
		t.Run(fmt.Sprintf("bridged=%v", bridged), func(t *testing.T) {
			guest := freeAddress(t)
			startEchoAfterEOF(t, guest)
			_, port, _ := net.SplitHostPort(guest)
			config := fmt.Sprintf("archs = [\"arm64\"]\n[providers.fake.routes]\n%s = %q\n", port, "tcp://"+guest)
			if bridged {
				guestSpec := filepath.Join(t.TempDir(), "sbx.toml")
				writeFile(t, guestSpec, sbxToml)
				agentAddr := startAgent(t, guestSpec, t.TempDir(), "tok-fwd")
				config = fmt.Sprintf("archs = [\"arm64\"]\nagent_token = \"tok-fwd\"\n[providers.fake.routes]\n%s = %q\n", port, "ws://"+agentAddr+"/tcp/"+port)
			}
			w := newWorld(t, config)
			writeFile(t, w.state, `{"sandboxes":[{"ID":"abc","State":"running"}]}`)
			listen := startForward(t, w, "abc", port)
			conn, err := net.Dial("tcp", listen)
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			conn.SetDeadline(time.Now().Add(5 * time.Second))
			if _, err := io.WriteString(conn, "request"); err != nil {
				t.Fatal(err)
			}
			if err := conn.(*net.TCPConn).CloseWrite(); err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(conn)
			if err != nil || string(got) != "request" {
				t.Errorf("response after half-close = %q, %v; want %q and EOF", got, err, "request")
			}
		})
	}
}

func TestForwardSurvivesARefusedConnection(t *testing.T) {
	guest := freeAddress(t)
	w := newWorld(t, fmt.Sprintf("archs = [\"arm64\"]\n[providers.fake.routes]\n9222 = %q\n", "tcp://"+guest))
	writeFile(t, w.state, `{"sandboxes":[{"ID":"abc","State":"running"}]}`)
	listen := startForward(t, w, "abc", "9222")
	if echoes(t, listen) {
		t.Fatal("a connection to a closed guest port echoed")
	}
	startEcho(t, guest)
	if !echoes(t, listen) {
		t.Error("the forward did not carry a connection after an earlier one was refused")
	}
}

func TestForwardSurvivesAFailedRouteLookup(t *testing.T) {
	guest := freeAddress(t)
	startEcho(t, guest)
	w := newWorld(t, fmt.Sprintf("archs = [\"arm64\"]\n[providers.fake.routes]\n9222 = %q\n", "tcp://"+guest))
	running := `{"sandboxes":[{"ID":"abc","State":"running"}]}`
	writeFile(t, w.state, running)
	listen := startForward(t, w, "abc", "9222")
	writeFile(t, w.state, `{"sandboxes":[]}`)
	if echoes(t, listen) {
		t.Fatal("a connection whose route lookup failed echoed")
	}
	writeFile(t, w.state, running)
	if !echoes(t, listen) {
		t.Error("the forward did not carry a connection after a failed route lookup")
	}
}

func TestForwardReusesItsRouteAcrossConnections(t *testing.T) {
	guest := freeAddress(t)
	startEcho(t, guest)
	routeLog := filepath.Join(t.TempDir(), "routes")
	w := newWorld(t, fmt.Sprintf("archs = [\"arm64\"]\nroute = %q\nroute_log = %q\n", "tcp://"+guest, routeLog))
	writeFile(t, w.state, `{"sandboxes":[{"ID":"abc","State":"running"}]}`)
	listen := startForward(t, w, "abc", "9222")
	var clients sync.WaitGroup
	for range 20 {
		clients.Go(func() {
			if !echoes(t, listen) {
				t.Error("bytes sent to the forwarded port did not echo back from the guest")
			}
		})
	}
	clients.Wait()
	if n := routeLookups(t, routeLog); n != 1 {
		t.Errorf("20 simultaneous connections made %d route lookups; want 1", n)
	}
}

func TestForwardResolvesAnOpenConnectionsRouteAgainEachRefresh(t *testing.T) {
	guest := freeAddress(t)
	startEcho(t, guest)
	routeLog := filepath.Join(t.TempDir(), "routes")
	w := newWorld(t, fmt.Sprintf("archs = [\"arm64\"]\nroute = %q\nroute_log = %q\nroute_refresh = \"50ms\"\n", "tcp://"+guest, routeLog))
	writeFile(t, w.state, `{"sandboxes":[{"ID":"abc","State":"running"}]}`)
	listen := startForward(t, w, "abc", "9222")
	conn, err := net.Dial("tcp", listen)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(conn, "ping"); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(conn, make([]byte, 4)); err != nil {
		t.Fatal(err)
	}
	time.Sleep(400 * time.Millisecond)
	if n := routeLookups(t, routeLog); n < 4 {
		t.Fatalf("a connection open for 400ms with a 50ms refresh made %d route lookups; want at least 4", n)
	}
	conn.Close()
	time.Sleep(100 * time.Millisecond)
	closed := routeLookups(t, routeLog)
	time.Sleep(300 * time.Millisecond)
	if n := routeLookups(t, routeLog); n != closed {
		t.Fatalf("route lookups went from %d to %d after the connection closed; want none", closed, n)
	}
}

func TestForwardLooksAKeptRouteUpAgainOnceItsRefreshHasPassed(t *testing.T) {
	guest := freeAddress(t)
	startEcho(t, guest)
	routeLog := filepath.Join(t.TempDir(), "routes")
	w := newWorld(t, fmt.Sprintf("archs = [\"arm64\"]\nroute = %q\nroute_log = %q\nroute_refresh = \"300ms\"\n", "tcp://"+guest, routeLog))
	writeFile(t, w.state, `{"sandboxes":[{"ID":"abc","State":"running"}]}`)
	listen := startForward(t, w, "abc", "9222")
	for range 2 {
		if !echoes(t, listen) {
			t.Fatal("bytes sent to the forwarded port did not echo back from the guest")
		}
	}
	if n := routeLookups(t, routeLog); n != 1 {
		t.Fatalf("two short connections within the refresh made %d route lookups; want 1", n)
	}
	time.Sleep(400 * time.Millisecond)
	if !echoes(t, listen) {
		t.Fatal("bytes sent to the forwarded port did not echo back from the guest")
	}
	if n := routeLookups(t, routeLog); n != 2 {
		t.Fatalf("a short connection after the refresh passed made %d route lookups in total; want 2", n)
	}
}

func TestForwardFollowsAChangedRoute(t *testing.T) {
	first := startEcho(t, freeAddress(t))
	second := startEcho(t, freeAddress(t))
	third := freeAddress(t)
	startEcho(t, third)
	dir := t.TempDir()
	routeFile, routeLog := filepath.Join(dir, "route"), filepath.Join(dir, "routes")
	writeFile(t, routeFile, "tcp://"+first.Addr().String())
	w := newWorld(t, fmt.Sprintf("archs = [\"arm64\"]\nroute_file = %q\nroute_log = %q\n", routeFile, routeLog))
	writeFile(t, w.state, `{"sandboxes":[{"ID":"abc","State":"running"}]}`)
	listen := startForward(t, w, "abc", "9222")
	step := func(what string, wantEcho bool, wantLookups int) {
		t.Helper()
		if got := echoes(t, listen); got != wantEcho {
			t.Fatalf("%s: echoed = %v; want %v", what, got, wantEcho)
		}
		if n := routeLookups(t, routeLog); n != wantLookups {
			t.Fatalf("%s: %d route lookups in total; want %d", what, n, wantLookups)
		}
	}
	step("the first route", true, 1)
	first.Close()
	writeFile(t, routeFile, "tcp://"+second.Addr().String())
	step("the old route refused and the new one works", true, 2)
	if err := os.Remove(routeFile); err != nil {
		t.Fatal(err)
	}
	step("the new route kept while lookups fail", true, 2)
	second.Close()
	step("the kept route refused and its lookup failed", false, 3)
	writeFile(t, routeFile, "tcp://"+freeAddress(t))
	step("the kept route and its replacement both refused", false, 4)
	writeFile(t, routeFile, "tcp://"+third)
	step("a working route again", true, 5)
}

func TestForwardKeepsServingAfterAnAcceptError(t *testing.T) {
	if raw := os.Getenv("SBX_FORWARD_CHILD"); raw != "" {
		var args []string
		if err := json.Unmarshal([]byte(raw), &args); err != nil {
			t.Fatal(err)
		}
		forwardWithNoFreeDescriptors(args)
		return
	}
	guest := freeAddress(t)
	startEcho(t, guest)
	w := newWorld(t, fmt.Sprintf("archs = [\"arm64\"]\nroute = %q\n", "tcp://"+guest))
	writeFile(t, w.state, `{"sandboxes":[{"ID":"abc","State":"running"}]}`)
	child := exec.Command(os.Args[0], "-test.run=^TestForwardKeepsServingAfterAnAcceptError$")
	args, err := json.Marshal([]string{"forward", "--config", w.config, "--spec", w.specArg, "abc", "9222"})
	if err != nil {
		t.Fatal(err)
	}
	child.Env = append(os.Environ(), "SBX_FORWARD_CHILD="+string(args))
	stderr := &lockedBuffer{}
	child.Stderr = stderr
	out, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { child.Process.Kill(); child.Wait() })
	lines := bufio.NewScanner(out)
	var listen string
	for lines.Scan() {
		if addr, ok := strings.CutPrefix(lines.Text(), "exhausted "); ok {
			listen = addr
			break
		}
	}
	if listen == "" {
		t.Fatal("the child forward never ran out of file descriptors")
	}
	echoes(t, listen)
	if !lines.Scan() || lines.Text() != "restored" {
		t.Fatal("the child forward never restored its file descriptor limit")
	}
	if !echoes(t, listen) {
		t.Error("the forward stopped serving after Accept failed for lack of file descriptors")
	}
	retries := strings.Count(stderr.String(), "Forward could not accept a connection")
	if retries == 0 || retries > 3 {
		t.Errorf("the forward retried Accept %d times in a second without file descriptors; want 1 to 3", retries)
	}
}

func forwardWithNoFreeDescriptors(args []string) {
	stdout := &lockedBuffer{}
	go func() {
		os.Exit(run(context.Background(), args, system{stdout: stdout, stderr: os.Stderr, lookupEnv: os.LookupEnv}))
	}()
	for !strings.HasSuffix(stdout.String(), "\n") {
		time.Sleep(10 * time.Millisecond)
	}
	var listen struct {
		Listen string `json:"listen"`
	}
	if err := json.Unmarshal([]byte(stdout.String()), &listen); err != nil {
		panic(err)
	}
	var limit syscall.Rlimit
	if err := syscall.Getrlimit(syscall.RLIMIT_NOFILE, &limit); err != nil {
		panic(err)
	}
	free, err := syscall.Dup(0)
	if err != nil {
		panic(err)
	}
	syscall.Close(free)
	if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &syscall.Rlimit{Cur: uint64(free), Max: limit.Max}); err != nil {
		panic(err)
	}
	fmt.Println("exhausted", listen.Listen)
	time.Sleep(time.Second)
	if err := syscall.Setrlimit(syscall.RLIMIT_NOFILE, &limit); err != nil {
		panic(err)
	}
	fmt.Println("restored")
	select {}
}

func TestForwardFinishesOpenConnectionsWhenCancelled(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	replies := map[string]chan struct{}{"one": make(chan struct{}), "two": make(chan struct{})}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				name := make([]byte, 3)
				if _, err := io.ReadFull(c, name); err != nil {
					return
				}
				<-replies[string(name)]
				io.WriteString(c, "late "+string(name))
			}()
		}
	}()
	w := newWorld(t, fmt.Sprintf("archs = [\"arm64\"]\nroute = %q\n", "tcp://"+l.Addr().String()))
	writeFile(t, w.state, `{"sandboxes":[{"ID":"abc","State":"running"}]}`)
	listen, cancel, done := runForward(t, w, "abc", "9222")
	clients := map[string]net.Conn{}
	for name := range replies {
		client, err := net.Dial("tcp", listen)
		if err != nil {
			t.Fatal(err)
		}
		defer client.Close()
		if _, err := io.WriteString(client, name); err != nil {
			t.Fatal(err)
		}
		clients[name] = client
	}
	time.Sleep(100 * time.Millisecond)
	cancel()
	time.Sleep(100 * time.Millisecond)
	if late, err := net.Dial("tcp", listen); err == nil {
		late.Close()
		t.Error("the forward accepted a new connection after its context ended")
	}
	for _, name := range []string{"one", "two"} {
		select {
		case <-done:
			t.Fatalf("sbx forward stopped before the connection %q finished", name)
		default:
		}
		close(replies[name])
		clients[name].SetReadDeadline(time.Now().Add(5 * time.Second))
		if got, err := io.ReadAll(clients[name]); string(got) != "late "+name {
			t.Errorf("client %q read after cancel = %q, %v; want the guest's reply", name, got, err)
		}
	}
	select {
	case code := <-done:
		if code != 0 {
			t.Errorf("sbx forward exited %d after its context ended; want 0", code)
		}
	case <-time.After(5 * time.Second):
		t.Error("sbx forward did not stop once its last connection finished")
	}
}

func TestForwardGivesUpAPendingDialAfterTheGraceWhenCancelled(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	upgrading := make(chan net.Conn, 1)
	go func() {
		if c, err := l.Accept(); err == nil {
			upgrading <- c
		}
	}()
	w := newWorld(t, fmt.Sprintf("archs = [\"arm64\"]\nroute = %q\n", "ws://"+l.Addr().String()))
	writeFile(t, w.state, `{"sandboxes":[{"ID":"abc","State":"running"}]}`)
	listen, cancel, done := runForward(t, w, "abc", "9222")
	client, err := net.Dial("tcp", listen)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	select {
	case c := <-upgrading:
		defer c.Close()
	case <-time.After(5 * time.Second):
		t.Fatal("the forward never dialled the guest")
	}
	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Errorf("sbx forward exited %d after its context ended; want 0", code)
		}
	case <-time.After(forwardGrace + 5*time.Second):
		t.Fatal("sbx forward did not stop within its grace while a dial was pending")
	}
	client.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := client.Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("client read after the grace = %v; want the connection closed", err)
	}
}

func TestForwardClosesBothPeersAfterTheGraceWhenCancelled(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	guestClosed := make(chan struct{})
	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		_, _ = io.Copy(io.Discard, c)
		close(guestClosed)
	}()
	w := newWorld(t, fmt.Sprintf("archs = [\"arm64\"]\n[providers.fake.routes]\n9222 = %q\n", "tcp://"+l.Addr().String()))
	writeFile(t, w.state, `{"sandboxes":[{"ID":"abc","State":"running"}]}`)
	listen, cancel, done := runForward(t, w, "abc", "9222")
	client, err := net.Dial("tcp", listen)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if _, err := client.Write([]byte("open")); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case code := <-done:
		if code != 0 {
			t.Errorf("sbx forward exited %d after its context ended; want 0", code)
		}
	case <-time.After(forwardGrace + 5*time.Second):
		t.Fatal("sbx forward did not stop within its grace after its context ended")
	}
	client.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := client.Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Errorf("client read after cancel = %v; want the connection closed", err)
	}
	select {
	case <-guestClosed:
	case <-time.After(5 * time.Second):
		t.Error("the guest side of the tunnel stayed open after cancel")
	}
}

func TestForwardRefusesABadPort(t *testing.T) {
	w := newWorld(t, "archs = [\"arm64\"]\n")
	writeFile(t, w.state, `{"sandboxes":[{"ID":"abc","State":"running"}]}`)
	for _, port := range []string{"0", "70000", "-1", "web"} {
		r := w.sbx("forward", "abc", port)
		if r.code != 2 || !strings.Contains(r.stderr, "usage: sbx forward") || r.stdout != "" {
			t.Errorf("sbx forward abc %s = %+v; want exit 2 with usage", port, r)
		}
	}
}

//----//
// TESTS FOR a provider's env (the variables every sandbox launched on it gets)
//----//

func launchedEnv(t *testing.T, w *world) []map[string]string {
	t.Helper()
	var state struct{ LaunchEnv []map[string]string }
	if err := json.Unmarshal([]byte(mustRead(t, w.state)), &state); err != nil {
		t.Fatal(err)
	}
	return state.LaunchEnv
}

func TestProviderEnvReachesTheLaunch(t *testing.T) {
	w := newWorld(t, "archs = [\"arm64\"]\nenv = { HTTPS_PROXY = \"http://egress.internal:3128\", NO_PROXY = \"localhost\", MULTI = \"a\\nb\\tc\" }\n")
	w.ok("build")
	w.ok("publish")
	created := decode[sandboxOut](t, w.ok("new"))
	want := map[string]string{"HTTPS_PROXY": "http://egress.internal:3128", "NO_PROXY": "localhost", "MULTI": "a\nb\tc"}
	if got := launchedEnv(t, w); len(got) != 1 || !maps.Equal(got[0], want) {
		t.Errorf("launched with env %v; want %v", got, want)
	}
	w.ok("recreate", created.ID)
	if got := launchedEnv(t, w); len(got) != 2 || !maps.Equal(got[1], want) {
		t.Errorf("recreated with env %v; want %v", got, want)
	}
}

func TestProviderEnvIsPerProvider(t *testing.T) {
	w := newWorld(t, "archs = [\"arm64\"]\nenv = { A = \"1\" }\n")
	writeFile(t, w.config, mustRead(t, w.config)+fmt.Sprintf("\n[providers.fake-other]\nstate = %q\narchs = [\"arm64\"]\n\n[providers.fake-other.env]\nB = \"2\"\n", w.state))
	w.ok("build")
	w.ok("publish")
	w.ok("new")
	other := decode[sandboxOut](t, w.ok("new", "--provider", "fake-other"))
	w.ok("recreate", "--provider", "fake-other", other.ID)
	got := launchedEnv(t, w)
	a, b := map[string]string{"A": "1"}, map[string]string{"B": "2"}
	if len(got) != 3 || !maps.Equal(got[0], a) || !maps.Equal(got[1], b) || !maps.Equal(got[2], b) {
		t.Errorf("launched with env %v; want A on fake, and B on fake-other's launch and recreate", got)
	}
}

func TestProviderEnvIsEmptyWithoutIt(t *testing.T) {
	w := newWorld(t, "archs = [\"arm64\"]\n")
	w.ok("build")
	w.ok("publish")
	w.ok("new")
	if got := launchedEnv(t, w); len(got) != 1 || len(got[0]) != 0 {
		t.Errorf("launched with env %v; want none", got)
	}
}

func TestProviderEnvRefusesABadName(t *testing.T) {
	for _, table := range []string{"env = { \"1X\" = \"v\" }", "env = { \"A-B\" = \"v\" }", "env = { OK = 5 }", "env = 5"} {
		w := newWorld(t, "archs = [\"arm64\"]\n"+table+"\n")
		if stderr := w.fails("ls"); !strings.Contains(stderr, "providers.fake.env") {
			t.Errorf("%s = %q; want providers.fake.env named", table, stderr)
		}
	}
}

func TestProviderEnvRefusesAValueWithANUL(t *testing.T) {
	w := newWorld(t, "archs = [\"arm64\"]\nenv = { TOKEN = \"hunter2\\u0000x\" }\n")
	stderr := w.fails("ls")
	if !strings.Contains(stderr, "providers.fake.env.TOKEN") || !strings.Contains(stderr, "NUL") {
		t.Errorf("env value with a NUL = %q; want providers.fake.env.TOKEN and NUL named", stderr)
	}
	if strings.Contains(stderr, "hunter2") {
		t.Errorf("the refusal printed the value: %q", stderr)
	}
}

func publishedCount(t *testing.T, w *world) int {
	t.Helper()
	var state struct{ Published []string }
	if err := json.Unmarshal([]byte(mustRead(t, w.state)), &state); err != nil {
		t.Fatal(err)
	}
	return len(state.Published)
}

func TestProviderEnvRefusesASecretName(t *testing.T) {
	w := newWorld(t, "archs = [\"arm64\"]\nenv = { API_KEY = \"shadow\" }\n")
	w.ok("build")
	w.ok("publish")
	published := publishedCount(t, w)
	if stderr := w.fails("new"); !strings.Contains(stderr, "providers.fake.env.API_KEY") || !strings.Contains(stderr, "secret") {
		t.Errorf("env shadowing a secret = %q", stderr)
	}
	if got := launchedEnv(t, w); len(got) != 0 {
		t.Errorf("launched with %v", got)
	}
	if got := publishedCount(t, w); got != published {
		t.Errorf("new published %d times before refusing its env; want none", got-published)
	}
}

func TestProviderEnvRefusedOnRecreateKeepsTheOriginal(t *testing.T) {
	w := newWorld(t, "archs = [\"arm64\"]\n")
	w.ok("build")
	w.ok("publish")
	created := decode[sandboxOut](t, w.ok("new"))
	writeFile(t, w.config, mustRead(t, w.config)+"env = { API_KEY = \"shadow\" }\n")
	if stderr := w.fails("recreate", created.ID); !strings.Contains(stderr, "providers.fake.env.API_KEY") {
		t.Errorf("recreate with env shadowing a secret = %q; want providers.fake.env.API_KEY named", stderr)
	}
	if got := launchedEnv(t, w); len(got) != 1 {
		t.Errorf("launched %d times; want only the original", len(got))
	}
	if listed := decode[[]sandboxOut](t, w.ok("ls")); len(listed) != 1 || listed[0].ID != created.ID || listed[0].State != "running" {
		t.Errorf("ls after a refused recreate = %+v; want %s still running", listed, created.ID)
	}
}

//----//
// TESTS FOR resolveAcross (a failed lookup is told apart from an unknown name)
//----//

func TestResolveAcrossTellsAFailedLookupFromAnUnknownName(t *testing.T) {
	gone := func(context.Context, string, int) (provider.Route, error) {
		return provider.Route{}, &provider.NotFoundError{ID: "web-abc.sbx.test"}
	}
	denied := &provider.Error{Provider: "lambda-microvm", Op: "route", ID: "abc", Code: "AccessDeniedException", Message: "not authorized"}
	fails := func(context.Context, string, int) (provider.Route, error) { return provider.Route{}, denied }
	throttled := func(context.Context, string, int) (provider.Route, error) {
		return provider.Route{}, &provider.Error{Provider: "modal", Op: "route", ID: "abc", Code: "TooManyRequests"}
	}
	serves := func(context.Context, string, int) (provider.Route, error) {
		return provider.Route{Endpoint: "tcp://127.0.0.1:1"}, nil
	}
	cases := []struct {
		test      string
		resolvers []func(context.Context, string, int) (provider.Route, error)
		err       error
		endpoint  string
	}{
		{"unknown everywhere", []func(context.Context, string, int) (provider.Route, error){gone, gone}, nil, ""},
		{"one provider failed", []func(context.Context, string, int) (provider.Route, error){gone, fails}, denied, ""},
		{"two providers failed", []func(context.Context, string, int) (provider.Route, error){gone, fails, throttled}, denied, ""},
		{"a later provider serves", []func(context.Context, string, int) (provider.Route, error){fails, serves}, nil, "tcp://127.0.0.1:1"},
	}
	for _, c := range cases {
		t.Run(c.test, func(t *testing.T) {
			route, err := resolveAcross(c.resolvers)(context.Background(), "web-abc.sbx.test", 443)
			if err != c.err || route.Endpoint != c.endpoint {
				t.Errorf("got route %q and error %v; want %q and %v", route.Endpoint, err, c.endpoint, c.err)
			}
		})
	}
}

func TestPublishEscapesGuestControls(t *testing.T) {
	publish := commands["publish"]
	t.Cleanup(func() { commands["publish"] = publish })
	commands["publish"] = command{run: func(context.Context, *session, []string) error {
		seed := &agent.SeedError{Message: "Seed exited with code 17: café \"a\\b\"\x1b[31m\rfailed"}
		return &provider.Error{Provider: "vercel", Op: "prepare", Err: seed}
	}}
	var stderr bytes.Buffer
	code := run(t.Context(), []string{"publish"}, system{stderr: &stderr})
	want := `sbx: vercel prepare: Seed exited with code 17: café "a\b"\x1b[31m\rfailed` + "\n"
	if code != 1 || stderr.String() != want {
		t.Fatalf("publish exit %d, stderr %q; want exit 1 and controls displayed literally: %q", code, stderr.String(), want)
	}
}

func TestPublishFailureText(t *testing.T) {
	publish := commands["publish"]
	t.Cleanup(func() { commands["publish"] = publish })
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{"seed", &agent.SeedError{Message: `Seed exited with code 17: café "a\b"`}, `sbx: vercel prepare: Seed exited with code 17: café "a\b"`},
		{"load", &agent.LoadError{Message: "docker load: bad\timage\b\a\x7f\u0085\nfailed"}, `sbx: vercel prepare: docker load: bad\timage\b\a\x7f\u0085\nfailed`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			commands["publish"] = command{run: func(context.Context, *session, []string) error {
				return &provider.Error{Provider: "vercel", Op: "prepare", Err: tc.err}
			}}
			var stderr bytes.Buffer
			code := run(t.Context(), []string{"publish"}, system{stderr: &stderr})
			if code != 1 || stderr.String() != tc.want+"\n" {
				t.Fatalf("publish exit %d, stderr %q; want exit 1 and %q", code, stderr.String(), tc.want+"\n")
			}
		})
	}
}
