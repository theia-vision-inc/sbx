package preview_test

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// TestMain doubles as the fake sbx and gh: the wrappers on PATH run this binary with PREVIEW_FAKE set.
func TestMain(m *testing.M) {
	switch os.Getenv("PREVIEW_FAKE") {
	case "sbx":
		os.Exit(fakeSbx(os.Args[1:]))
	case "gh":
		os.Exit(fakeGh(os.Args[1:]))
	}
	os.Exit(m.Run())
}

const config = "provider = \"fake\"\ndomain = \"example.com\"\n"

// agentTable is what the script appends to the config: the guest agents action.yml builds.
func agentTable(runnerTemp string) string {
	return fmt.Sprintf("\n[build.agent]\narm64 = '%[1]s/sbx-agent/sbx-agent-linux-arm64'\namd64 = '%[1]s/sbx-agent/sbx-agent-linux-amd64'\n", runnerTemp)
}

type comment struct {
	ID   int    `json:"id"`
	Body string `json:"body"`
	User struct {
		Type string `json:"type"`
	} `json:"user"`
}

func readComments(dir string) []comment {
	var cs []comment
	b, err := os.ReadFile(filepath.Join(dir, "comments.json"))
	if err == nil {
		err = json.Unmarshal(b, &cs)
	}
	if err != nil && !os.IsNotExist(err) {
		panic(err)
	}
	return cs
}

func writeComments(dir string, cs []comment) {
	b, err := json.Marshal(cs)
	if err == nil {
		err = os.WriteFile(filepath.Join(dir, "comments.json"), b, 0o600)
	}
	if err != nil {
		panic(err)
	}
}

func fakeSbx(args []string) int {
	dir := os.Getenv("PREVIEW_FAKE_DIR")
	f, err := os.OpenFile(filepath.Join(dir, "calls"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		panic(err)
	}
	fmt.Fprintln(f, "sbx "+strings.Join(args, " "))
	f.Close()
	if got, err := os.ReadFile(os.Getenv("SBX_CONFIG")); err != nil || string(got) != config+agentTable(os.Getenv("RUNNER_TEMP")) {
		fmt.Fprintf(os.Stderr, "sbx: config file holds %q (%v)\n", got, err)
		return 1
	}
	if os.Getenv("PREVIEW_FAKE_FAIL") == args[0] {
		fmt.Fprintf(os.Stderr, "sbx: %s refused by the fake\n", args[0])
		return 1
	}
	if args[0] == "new" {
		n := 1
		if b, err := os.ReadFile(filepath.Join(dir, "next")); err == nil {
			n, _ = strconv.Atoi(string(b))
		}
		if err := os.WriteFile(filepath.Join(dir, "next"), []byte(strconv.Itoa(n+1)), 0o600); err != nil {
			panic(err)
		}
		id := fmt.Sprintf("sbx-%d", n)
		fmt.Printf(`{"id": %q, "expires": "2026-12-02T08:00:00Z", "urls": {"web": "https://web-%s.example.com", "mqtt": "tls://mqtt-%s.example.com:8883"}}`+"\n", id, id, id)
	}
	return 0
}

// fakeGh serves the three REST calls the script makes, one comment per page when listing.
func fakeGh(args []string) int {
	dir := os.Getenv("PREVIEW_FAKE_DIR")
	method, path, body := "GET", "", ""
	for i := 1; i < len(args); i++ {
		switch args[i] {
		case "--method":
			i++
			method = args[i]
		case "-f":
			i++
			body = strings.TrimPrefix(args[i], "body=")
		case "--paginate":
		default:
			path = args[i]
		}
	}
	cs := readComments(dir)
	patchID, isPatch := strings.CutPrefix(path, "repos/acme/app/issues/comments/")
	switch {
	case method == "GET" && path == "repos/acme/app/issues/7/comments" && slices.Contains(args, "--paginate"):
		if len(cs) == 0 {
			fmt.Println("[]")
		}
		for _, c := range cs {
			b, _ := json.Marshal([]comment{c})
			fmt.Println(string(b))
		}
	case method == "POST" && path == "repos/acme/app/issues/7/comments":
		c := comment{ID: 100 + len(cs), Body: body}
		c.User.Type = "Bot"
		writeComments(dir, append(cs, c))
	case method == "PATCH" && isPatch:
		for i := range cs {
			if strconv.Itoa(cs[i].ID) == patchID {
				cs[i].Body = body
				writeComments(dir, cs)
				return 0
			}
		}
		fmt.Fprintln(os.Stderr, "gh: HTTP 404")
		return 1
	default:
		fmt.Fprintf(os.Stderr, "gh: unexpected call %q\n", args)
		return 1
	}
	return 0
}

// repo is one repository's CI: its checkout with two specs, fake sbx and gh on PATH, and their state.
type repo struct {
	t              *testing.T
	work, dir, bin string
}

func newRepo(t *testing.T) *repo {
	t.Helper()
	r := &repo{t: t, work: t.TempDir(), dir: t.TempDir(), bin: t.TempDir()}
	for file, name := range map[string]string{"sbx.toml": "demo", "other.toml": "other"} {
		if err := os.WriteFile(filepath.Join(r.work, file), []byte("name = \""+name+"\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"sbx", "gh"} {
		wrapper := fmt.Sprintf("#!/bin/sh\nGORACE=atexit_sleep_ms=0 PREVIEW_FAKE=%s exec '%s' \"$@\"\n", name, self)
		if err := os.WriteFile(filepath.Join(r.bin, name), []byte(wrapper), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return r
}

// run runs the script for one event, with the action's inputs as the action passes them, and returns its exit code.
func (r *repo) run(event string, payload string, env ...string) int {
	r.t.Helper()
	eventPath := filepath.Join(r.t.TempDir(), "event.json")
	if err := os.WriteFile(eventPath, []byte(payload), 0o600); err != nil {
		r.t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(r.dir, "calls")); err != nil && !os.IsNotExist(err) {
		r.t.Fatal(err)
	}
	script, err := filepath.Abs("preview.sh")
	if err != nil {
		r.t.Fatal(err)
	}
	cmd := exec.Command("bash", script)
	cmd.Dir = r.work
	cmd.Env = append([]string{
		"PATH=" + r.bin + string(os.PathListSeparator) + os.Getenv("PATH"),
		"HOME=" + r.t.TempDir(),
		"RUNNER_TEMP=" + r.t.TempDir(),
		"PREVIEW_FAKE_DIR=" + r.dir,
		"GITHUB_EVENT_NAME=" + event,
		"GITHUB_EVENT_PATH=" + eventPath,
		"GITHUB_REPOSITORY=acme/app",
		"GITHUB_SERVER_URL=https://github.com",
		"GITHUB_RUN_ID=42",
		"SBX_CONFIG_TOML=" + config,
	}, env...)
	out, err := cmd.CombinedOutput()
	r.t.Logf("%s:\n%s", event, out)
	if exitErr, ok := err.(*exec.ExitError); ok {
		return exitErr.ExitCode()
	} else if err != nil {
		r.t.Fatal(err)
	}
	return 0
}

func (r *repo) wantCalls(want ...string) {
	r.t.Helper()
	b, err := os.ReadFile(filepath.Join(r.dir, "calls"))
	if err != nil && !os.IsNotExist(err) {
		r.t.Fatal(err)
	}
	if got := strings.TrimSpace(string(b)); got != strings.Join(want, "\n") {
		r.t.Fatalf("calls:\n%s\nwant:\n%s", got, strings.Join(want, "\n"))
	}
}

// onlyComment fails unless the pull request holds exactly one comment, and returns its body.
func (r *repo) onlyComment() string {
	r.t.Helper()
	cs := readComments(r.dir)
	if len(cs) != 1 {
		r.t.Fatalf("want one comment, got %d: %+v", len(cs), cs)
	}
	return cs[0].Body
}

func pr(action string) string {
	return fmt.Sprintf(`{"action": %q, "pull_request": {"number": 7}}`, action)
}

func wantIn(t *testing.T, body string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(body, p) {
			t.Errorf("comment lacks %q:\n%s", p, body)
		}
	}
}

func wantNotIn(t *testing.T, body string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if strings.Contains(body, p) {
			t.Errorf("comment holds %q:\n%s", p, body)
		}
	}
}

//----//
// TESTS FOR preview.sh (events)
//----//

func TestPullRequestLife(t *testing.T) {
	r := newRepo(t)

	if code := r.run("pull_request", pr("opened")); code != 0 {
		t.Fatalf("opened exited %d", code)
	}
	r.wantCalls("sbx publish --pin demo/pr-7", "sbx new --pin demo/pr-7")
	wantIn(t, r.onlyComment(), "<!-- sbx-preview demo id=sbx-1 -->", "https://web-sbx-1.example.com", "tls://mqtt-sbx-1.example.com:8883", "2026-12-02T08:00:00Z")

	if code := r.run("pull_request", pr("synchronize")); code != 0 {
		t.Fatalf("synchronize exited %d", code)
	}
	r.wantCalls("sbx publish --pin demo/pr-7", "sbx new --pin demo/pr-7", "sbx rm sbx-1")
	body := r.onlyComment()
	wantIn(t, body, "<!-- sbx-preview demo id=sbx-2 -->", "https://web-sbx-2.example.com")
	wantNotIn(t, body, "sbx-1")

	if code := r.run("pull_request", pr("closed")); code != 0 {
		t.Fatalf("closed exited %d", code)
	}
	r.wantCalls("sbx rm sbx-2")
	body = r.onlyComment()
	wantIn(t, body, "<!-- sbx-preview demo id= -->", "removed")
	wantNotIn(t, body, "https://")

	if code := r.run("pull_request", pr("closed")); code != 0 {
		t.Fatalf("a second close exited %d", code)
	}
	r.wantCalls()
	r.onlyComment()
}

func TestPushPublishesTheProjectPin(t *testing.T) {
	r := newRepo(t)
	if code := r.run("push", `{"ref": "refs/heads/main"}`, "SBX_SPEC=deploy/sbx.toml", "SBX_PROVIDER=fake"); code != 0 {
		t.Fatalf("push exited %d", code)
	}
	r.wantCalls("sbx publish --spec deploy/sbx.toml --provider fake")
}

//----//
// TESTS FOR preview.sh (failures fail the job)
//----//

func TestNewFailure(t *testing.T) {
	r := newRepo(t)
	if code := r.run("pull_request", pr("opened")); code != 0 {
		t.Fatalf("opened exited %d", code)
	}
	if code := r.run("pull_request", pr("synchronize"), "PREVIEW_FAKE_FAIL=new"); code == 0 {
		t.Fatal("a failed sbx new exited 0")
	}
	r.wantCalls("sbx publish --pin demo/pr-7", "sbx new --pin demo/pr-7")
	body := r.onlyComment()
	wantIn(t, body, "<!-- sbx-preview demo id=sbx-1 -->", "`sbx new` failed", "https://github.com/acme/app/actions/runs/42")
	wantNotIn(t, body, "https://web-")

	if code := r.run("pull_request", pr("closed")); code != 0 {
		t.Fatalf("closed exited %d", code)
	}
	r.wantCalls("sbx rm sbx-1")
}

func TestPublishFailure(t *testing.T) {
	r := newRepo(t)
	if code := r.run("pull_request", pr("opened"), "PREVIEW_FAKE_FAIL=publish"); code == 0 {
		t.Fatal("a failed sbx publish exited 0")
	}
	r.wantCalls("sbx publish --pin demo/pr-7")
	wantIn(t, r.onlyComment(), "<!-- sbx-preview demo id= -->", "`sbx publish` failed", "https://github.com/acme/app/actions/runs/42")
}

func TestClosingFailsToRemove(t *testing.T) {
	r := newRepo(t)
	if code := r.run("pull_request", pr("opened")); code != 0 {
		t.Fatalf("opened exited %d", code)
	}
	if code := r.run("pull_request", pr("closed"), "PREVIEW_FAKE_FAIL=rm"); code == 0 {
		t.Fatal("a failed sbx rm on close exited 0")
	}
	wantIn(t, r.onlyComment(), "<!-- sbx-preview demo id=sbx-1 -->")

	if code := r.run("pull_request", pr("closed")); code != 0 {
		t.Fatalf("a rerun close exited %d", code)
	}
	r.wantCalls("sbx rm sbx-1")
}

func TestRemovingThePreviousSandboxFails(t *testing.T) {
	r := newRepo(t)
	if code := r.run("pull_request", pr("opened")); code != 0 {
		t.Fatalf("opened exited %d", code)
	}
	if code := r.run("pull_request", pr("synchronize"), "PREVIEW_FAKE_FAIL=rm"); code == 0 {
		t.Fatal("a failed sbx rm exited 0")
	}
	wantIn(t, r.onlyComment(), "<!-- sbx-preview demo id=sbx-2 -->", "https://web-sbx-2.example.com")
}

//----//
// TESTS FOR preview.sh (finding the comment)
//----//

func TestOnlyABotsMarkerCounts(t *testing.T) {
	r := newRepo(t)
	human := comment{ID: 1, Body: "<!-- sbx-preview demo id=victim -->"}
	human.User.Type = "User"
	other := comment{ID: 2, Body: "looks good"}
	other.User.Type = "Bot"
	writeComments(r.dir, []comment{human, other})

	if code := r.run("pull_request", pr("opened")); code != 0 {
		t.Fatalf("opened exited %d", code)
	}
	r.wantCalls("sbx publish --pin demo/pr-7", "sbx new --pin demo/pr-7")
	if cs := readComments(r.dir); len(cs) != 3 || cs[0].Body != human.Body || cs[1].Body != other.Body {
		t.Fatalf("comments: %+v", cs)
	}
	if code := r.run("pull_request", pr("closed")); code != 0 {
		t.Fatalf("closed exited %d", code)
	}
	r.wantCalls("sbx rm sbx-1")
}

func TestTwoSpecsKeepTheirOwnSandboxes(t *testing.T) {
	r := newRepo(t)
	if code := r.run("pull_request", pr("opened")); code != 0 {
		t.Fatalf("opened exited %d", code)
	}
	if code := r.run("pull_request", pr("opened"), "SBX_SPEC=other.toml"); code != 0 {
		t.Fatalf("opened for the other spec exited %d", code)
	}
	r.wantCalls("sbx publish --spec other.toml --pin other/pr-7", "sbx new --spec other.toml --pin other/pr-7")
	if cs := readComments(r.dir); len(cs) != 2 || !strings.Contains(cs[0].Body, "id=sbx-1") || !strings.Contains(cs[1].Body, "<!-- sbx-preview other id=sbx-2 -->") {
		t.Fatalf("comments: %+v", cs)
	}
	if code := r.run("pull_request", pr("closed"), "SBX_SPEC=other.toml"); code != 0 {
		t.Fatalf("closed for the other spec exited %d", code)
	}
	r.wantCalls("sbx rm --spec other.toml sbx-2")
	if cs := readComments(r.dir); !strings.Contains(cs[0].Body, "id=sbx-1") {
		t.Fatalf("the first spec's comment changed: %+v", cs)
	}
}
