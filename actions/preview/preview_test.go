package preview_test

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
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

type comment struct {
	ID   int    `json:"id"`
	Body string `json:"body"`
	User struct {
		Login string `json:"login"`
		Type  string `json:"type"`
	} `json:"user"`
}

func state(name string) string { return filepath.Join(os.Getenv("PREVIEW_FAKE_DIR"), name) }

func record(line string) {
	f, err := os.OpenFile(state("calls"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		panic(err)
	}
	defer f.Close()
	fmt.Fprintln(f, line)
}

func fakeSbx(args []string) int {
	record("sbx " + strings.Join(args, " "))
	got, err := os.ReadFile(os.Getenv("SBX_CONFIG"))
	if err != nil || string(got) != config {
		fmt.Fprintf(os.Stderr, "sbx: config file %q holds %q (%v)\n", os.Getenv("SBX_CONFIG"), got, err)
		return 1
	}
	if os.Getenv("PREVIEW_FAKE_FAIL") == args[0] {
		fmt.Fprintf(os.Stderr, "sbx: %s refused by the fake\n", args[0])
		return 1
	}
	switch args[0] {
	case "publish":
		fmt.Println(`{"image": "k1", "archs": ["arm64"], "pin": "demo"}`)
	case "new":
		n := 1
		if b, err := os.ReadFile(state("next")); err == nil {
			n, _ = strconv.Atoi(string(b))
		}
		if err := os.WriteFile(state("next"), []byte(strconv.Itoa(n+1)), 0o600); err != nil {
			panic(err)
		}
		id := fmt.Sprintf("sbx-%d", n)
		fmt.Printf(`{"id": %q, "state": "running", "image": "k1", "arch": "arm64", "expires": "2026-12-02T04:00:00Z", "urls": {"web": "https://web-%s.example.com", "mqtt": "tls://mqtt-%s.example.com:8883"}}`+"\n", id, id, id)
	case "rm":
		fmt.Printf(`{"id": %q}`+"\n", args[len(args)-1])
	}
	return 0
}

func loadComments() []comment {
	var cs []comment
	if b, err := os.ReadFile(state("comments.json")); err == nil {
		if err := json.Unmarshal(b, &cs); err != nil {
			panic(err)
		}
	}
	return cs
}

func saveComments(cs []comment) {
	b, err := json.Marshal(cs)
	if err != nil {
		panic(err)
	}
	if err := os.WriteFile(state("comments.json"), b, 0o600); err != nil {
		panic(err)
	}
}

var (
	listPath  = regexp.MustCompile(`^repos/acme/app/issues/7/comments$`)
	patchPath = regexp.MustCompile(`^repos/acme/app/issues/comments/(\d+)$`)
)

// fakeGh serves the three REST calls the script makes, one comment per page when listing.
func fakeGh(args []string) int {
	if os.Getenv("GH_TOKEN") != "ghs_job" {
		fmt.Fprintln(os.Stderr, "gh: no GH_TOKEN")
		return 4
	}
	method, path, body := "GET", "", ""
	for i := 1; i < len(args); i++ {
		switch {
		case args[i] == "--method":
			i++
			method = args[i]
		case args[i] == "-f":
			i++
			body = strings.TrimPrefix(args[i], "body=")
		case args[i] == "--paginate":
		default:
			path = args[i]
		}
	}
	record(fmt.Sprintf("gh %s %s", method, path))
	cs := loadComments()
	switch {
	case method == "GET" && listPath.MatchString(path) && slices.Contains(args, "--paginate"):
		if len(cs) == 0 {
			fmt.Println("[]")
		}
		for _, c := range cs {
			b, _ := json.Marshal([]comment{c})
			fmt.Println(string(b))
		}
	case method == "POST" && listPath.MatchString(path):
		c := comment{ID: 100 + len(cs), Body: body}
		c.User.Login, c.User.Type = "github-actions[bot]", "Bot"
		saveComments(append(cs, c))
		b, _ := json.Marshal(c)
		fmt.Println(string(b))
	case method == "PATCH" && patchPath.MatchString(path):
		id, _ := strconv.Atoi(patchPath.FindStringSubmatch(path)[1])
		for i := range cs {
			if cs[i].ID == id {
				cs[i].Body = body
				saveComments(cs)
				b, _ := json.Marshal(cs[i])
				fmt.Println(string(b))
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

// repo is one repository's CI: fake sbx and gh on PATH, their state, and the runner's environment.
type repo struct {
	t        *testing.T
	dir, bin string
	extra    []string
}

func newRepo(t *testing.T) *repo {
	t.Helper()
	r := &repo{t: t, dir: t.TempDir(), bin: t.TempDir()}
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

type outcome struct {
	code   int
	output string
}

// run runs the script for one event, with the action's inputs as the action passes them.
func (r *repo) run(event string, payload string, env ...string) outcome {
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
	cmd.Dir = r.t.TempDir()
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
		"GH_TOKEN=ghs_job",
		"SBX_CONFIG_TOML=" + config,
	}, append(r.extra, env...)...)
	out, err := cmd.CombinedOutput()
	o := outcome{output: string(out)}
	if exitErr, ok := err.(*exec.ExitError); ok {
		o.code = exitErr.ExitCode()
	} else if err != nil {
		r.t.Fatal(err)
	}
	return o
}

func (r *repo) calls() []string {
	r.t.Helper()
	b, err := os.ReadFile(filepath.Join(r.dir, "calls"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		r.t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

func (r *repo) comments() []comment {
	r.t.Helper()
	b, err := os.ReadFile(filepath.Join(r.dir, "comments.json"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		r.t.Fatal(err)
	}
	var cs []comment
	if err := json.Unmarshal(b, &cs); err != nil {
		r.t.Fatal(err)
	}
	return cs
}

func (r *repo) seed(cs ...comment) {
	r.t.Helper()
	b, err := json.Marshal(cs)
	if err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.dir, "comments.json"), b, 0o600); err != nil {
		r.t.Fatal(err)
	}
}

func pr(action, sha string) string {
	return fmt.Sprintf(`{"action": %q, "number": 7, "pull_request": {"number": 7, "head": {"sha": %q}}}`, action, sha)
}

func sbxCalls(calls []string) []string {
	var out []string
	for _, c := range calls {
		if strings.HasPrefix(c, "sbx ") {
			out = append(out, c)
		}
	}
	return out
}

func wantCalls(t *testing.T, got []string, want ...string) {
	t.Helper()
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("calls:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func onlyComment(t *testing.T, r *repo) comment {
	t.Helper()
	cs := r.comments()
	if len(cs) != 1 {
		t.Fatalf("want one comment, got %d: %+v", len(cs), cs)
	}
	return cs[0]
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
// TESTS FOR preview.sh (a pull request's life: opened, synchronize, closed)
//----//

func TestPullRequestLife(t *testing.T) {
	r := newRepo(t)

	o := r.run("pull_request", pr("opened", "1a2b3c4d5e6f7a8b"))
	if o.code != 0 {
		t.Fatalf("opened exited %d:\n%s", o.code, o.output)
	}
	wantCalls(t, sbxCalls(r.calls()), "sbx publish --pin pr-7", "sbx new --pin pr-7")
	c := onlyComment(t, r)
	wantIn(t, c.Body, "<!-- sbx-preview id=sbx-1 -->", "https://web-sbx-1.example.com", "tls://mqtt-sbx-1.example.com:8883", "1a2b3c4", "2026-12-02T04:00:00Z")

	o = r.run("pull_request", pr("synchronize", "9f8e7d6c5b4a3921"))
	if o.code != 0 {
		t.Fatalf("synchronize exited %d:\n%s", o.code, o.output)
	}
	wantCalls(t, sbxCalls(r.calls()), "sbx publish --pin pr-7", "sbx new --pin pr-7", "sbx rm sbx-1")
	c = onlyComment(t, r)
	wantIn(t, c.Body, "<!-- sbx-preview id=sbx-2 -->", "https://web-sbx-2.example.com", "9f8e7d6")
	wantNotIn(t, c.Body, "sbx-1")

	o = r.run("pull_request", pr("closed", "9f8e7d6c5b4a3921"))
	if o.code != 0 {
		t.Fatalf("closed exited %d:\n%s", o.code, o.output)
	}
	wantCalls(t, sbxCalls(r.calls()), "sbx rm sbx-2")
	c = onlyComment(t, r)
	wantIn(t, c.Body, "<!-- sbx-preview id= -->", "removed")
	wantNotIn(t, c.Body, "https://")

	o = r.run("pull_request", pr("closed", "9f8e7d6c5b4a3921"))
	if o.code != 0 {
		t.Fatalf("a second close exited %d:\n%s", o.code, o.output)
	}
	wantCalls(t, sbxCalls(r.calls()))
	onlyComment(t, r)
}

func TestReopenedReplacesTheSandbox(t *testing.T) {
	r := newRepo(t)
	if o := r.run("pull_request", pr("opened", "1a2b3c4d5e6f7a8b")); o.code != 0 {
		t.Fatalf("opened exited %d:\n%s", o.code, o.output)
	}
	if o := r.run("pull_request", pr("reopened", "1a2b3c4d5e6f7a8b")); o.code != 0 {
		t.Fatalf("reopened exited %d:\n%s", o.code, o.output)
	}
	wantCalls(t, sbxCalls(r.calls()), "sbx publish --pin pr-7", "sbx new --pin pr-7", "sbx rm sbx-1")
	wantIn(t, onlyComment(t, r).Body, "<!-- sbx-preview id=sbx-2 -->")
}

func TestInputsBecomeFlags(t *testing.T) {
	r := newRepo(t)
	r.extra = []string{"SBX_SPEC=deploy/sbx.toml", "SBX_PROVIDER=fake"}
	if o := r.run("pull_request", pr("opened", "1a2b3c4d5e6f7a8b")); o.code != 0 {
		t.Fatalf("opened exited %d:\n%s", o.code, o.output)
	}
	if o := r.run("pull_request", pr("closed", "1a2b3c4d5e6f7a8b")); o.code != 0 {
		t.Fatalf("closed exited %d:\n%s", o.code, o.output)
	}
	if o := r.run("push", `{"ref": "refs/heads/main"}`); o.code != 0 {
		t.Fatalf("push exited %d:\n%s", o.code, o.output)
	}
	wantCalls(t, sbxCalls(r.calls()), "sbx publish --spec deploy/sbx.toml --provider fake")
}

//----//
// TESTS FOR preview.sh (other events)
//----//

func TestPushPublishesTheProjectPin(t *testing.T) {
	r := newRepo(t)
	o := r.run("push", `{"ref": "refs/heads/main"}`)
	if o.code != 0 {
		t.Fatalf("push exited %d:\n%s", o.code, o.output)
	}
	wantCalls(t, r.calls(), "sbx publish")
}

func TestOtherPullRequestActionsDoNothing(t *testing.T) {
	r := newRepo(t)
	o := r.run("pull_request", pr("labeled", "1a2b3c4d5e6f7a8b"))
	if o.code != 0 {
		t.Fatalf("labeled exited %d:\n%s", o.code, o.output)
	}
	wantCalls(t, r.calls())
}

func TestMissingConfigFails(t *testing.T) {
	r := newRepo(t)
	o := r.run("push", `{}`, "SBX_CONFIG_TOML=")
	if o.code == 0 || !strings.Contains(o.output, "config") {
		t.Fatalf("exited %d without naming the config:\n%s", o.code, o.output)
	}
	wantCalls(t, r.calls())
}

//----//
// TESTS FOR preview.sh (failures fail the job and say so in the comment)
//----//

func TestNewFailure(t *testing.T) {
	r := newRepo(t)
	if o := r.run("pull_request", pr("opened", "1a2b3c4d5e6f7a8b")); o.code != 0 {
		t.Fatalf("opened exited %d:\n%s", o.code, o.output)
	}
	o := r.run("pull_request", pr("synchronize", "9f8e7d6c5b4a3921"), "PREVIEW_FAKE_FAIL=new")
	if o.code == 0 {
		t.Fatalf("a failed sbx new exited 0:\n%s", o.output)
	}
	wantCalls(t, sbxCalls(r.calls()), "sbx publish --pin pr-7", "sbx new --pin pr-7")
	c := onlyComment(t, r)
	wantIn(t, c.Body, "<!-- sbx-preview id=sbx-1 -->", "`sbx new` failed", "9f8e7d6", "https://github.com/acme/app/actions/runs/42", "`sbx-1`")
	wantNotIn(t, c.Body, "https://web-")

	if o := r.run("pull_request", pr("closed", "9f8e7d6c5b4a3921")); o.code != 0 {
		t.Fatalf("closed exited %d:\n%s", o.code, o.output)
	}
	wantCalls(t, sbxCalls(r.calls()), "sbx rm sbx-1")
}

func TestFirstNewFailure(t *testing.T) {
	r := newRepo(t)
	o := r.run("pull_request", pr("opened", "1a2b3c4d5e6f7a8b"), "PREVIEW_FAKE_FAIL=new")
	if o.code == 0 {
		t.Fatalf("a failed sbx new exited 0:\n%s", o.output)
	}
	c := onlyComment(t, r)
	wantIn(t, c.Body, "<!-- sbx-preview id= -->", "`sbx new` failed")
	wantNotIn(t, c.Body, "still running")
}

func TestPublishFailure(t *testing.T) {
	r := newRepo(t)
	o := r.run("pull_request", pr("opened", "1a2b3c4d5e6f7a8b"), "PREVIEW_FAKE_FAIL=publish")
	if o.code == 0 {
		t.Fatalf("a failed sbx publish exited 0:\n%s", o.output)
	}
	wantCalls(t, sbxCalls(r.calls()), "sbx publish --pin pr-7")
	wantIn(t, onlyComment(t, r).Body, "`sbx publish` failed")
}

func TestRemovingThePreviousSandboxFails(t *testing.T) {
	r := newRepo(t)
	if o := r.run("pull_request", pr("opened", "1a2b3c4d5e6f7a8b")); o.code != 0 {
		t.Fatalf("opened exited %d:\n%s", o.code, o.output)
	}
	o := r.run("pull_request", pr("synchronize", "9f8e7d6c5b4a3921"), "PREVIEW_FAKE_FAIL=rm")
	if o.code == 0 {
		t.Fatalf("a failed sbx rm exited 0:\n%s", o.output)
	}
	c := onlyComment(t, r)
	wantIn(t, c.Body, "<!-- sbx-preview id=sbx-2 -->", "https://web-sbx-2.example.com", "sbx rm sbx-1")
}

func TestCloseFailureKeepsTheID(t *testing.T) {
	r := newRepo(t)
	if o := r.run("pull_request", pr("opened", "1a2b3c4d5e6f7a8b")); o.code != 0 {
		t.Fatalf("opened exited %d:\n%s", o.code, o.output)
	}
	o := r.run("pull_request", pr("closed", "1a2b3c4d5e6f7a8b"), "PREVIEW_FAKE_FAIL=rm")
	if o.code == 0 {
		t.Fatalf("a failed sbx rm exited 0:\n%s", o.output)
	}
	wantIn(t, onlyComment(t, r).Body, "<!-- sbx-preview id=sbx-1 -->", "`sbx rm` failed")
}

//----//
// TESTS FOR preview.sh (finding the comment)
//----//

func TestOnlyABotsMarkerCounts(t *testing.T) {
	r := newRepo(t)
	human := comment{ID: 1, Body: "<!-- sbx-preview id=victim -->"}
	human.User.Login, human.User.Type = "mallory", "User"
	other := comment{ID: 2, Body: "looks good"}
	other.User.Login, other.User.Type = "github-actions[bot]", "Bot"
	r.seed(human, other)

	if o := r.run("pull_request", pr("opened", "1a2b3c4d5e6f7a8b")); o.code != 0 {
		t.Fatalf("opened exited %d:\n%s", o.code, o.output)
	}
	wantCalls(t, sbxCalls(r.calls()), "sbx publish --pin pr-7", "sbx new --pin pr-7")
	cs := r.comments()
	if len(cs) != 3 || cs[0].Body != human.Body || cs[1].Body != other.Body {
		t.Fatalf("comments: %+v", cs)
	}
	if o := r.run("pull_request", pr("closed", "1a2b3c4d5e6f7a8b")); o.code != 0 {
		t.Fatalf("closed exited %d:\n%s", o.code, o.output)
	}
	wantCalls(t, sbxCalls(r.calls()), "sbx rm sbx-1")
}

func TestAMalformedIDIsRefused(t *testing.T) {
	r := newRepo(t)
	bot := comment{ID: 1, Body: "<!-- sbx-preview id=--provider -->"}
	bot.User.Login, bot.User.Type = "github-actions[bot]", "Bot"
	r.seed(bot)
	o := r.run("pull_request", pr("closed", "1a2b3c4d5e6f7a8b"))
	if o.code == 0 || !strings.Contains(o.output, "--provider") {
		t.Fatalf("exited %d without naming the bad id:\n%s", o.code, o.output)
	}
	wantCalls(t, sbxCalls(r.calls()))
}
