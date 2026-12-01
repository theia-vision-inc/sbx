package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const specToml = `name = "demo"
ready = ["true"]

[image]
dockerfile = "Dockerfile"

[services.web]
command = ["./web"]

[ports.web]
protocol = "https"
guest = 8080

[ports.mqtt]
protocol = "tls"
guest = 8883
public = 8883

[policy]
idle = "20ms"
`

const acceptanceToml = `timeout = "10s"

[deploy]
file = "static/marker.txt"
port = "web"
path = "/static/marker.txt"

[devices.mqtt]
cert = "device.pem"
key = "device.key"
ca = "ca.pem"
`

// rig is one machine's acceptance setup: a committed project, a fake sbx, a web server for the https port and a mutual-TLS device server.
type rig struct {
	t        *testing.T
	ctx      context.Context
	d        driver
	project  string
	accept   string
	script   string
	sbx      string
	sc       fakeScript
	web      string
	mqtt     string
	initHead string
	stdout   string
	// dropRoot is the ordinal of the request for / that the web server answers by closing the connection; 0 drops none.
	dropRoot int32
	rootHits atomic.Int32
}

func newRig(t *testing.T) *rig {
	t.Helper()
	root := t.TempDir()
	project := filepath.Join(root, "project")
	writeFile(t, filepath.Join(project, "sbx.toml"), specToml)
	writeFile(t, filepath.Join(project, "Dockerfile"), "FROM scratch\n")
	gitT(t, project, "init", "-q")
	gitT(t, project, "add", "-A")
	gitT(t, project, "-c", "user.name=t", "-c", "user.email=t@example.com", "commit", "-q", "-m", "project")

	serve := filepath.Join(root, "serve")
	r := &rig{t: t, ctx: context.Background()}
	files := http.FileServer(http.Dir(serve))
	web := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/" && r.rootHits.Add(1) == r.dropRoot {
			conn, _, err := http.NewResponseController(w).Hijack()
			if err == nil {
				conn.Close()
			}
			return
		}
		files.ServeHTTP(w, req)
	}))
	t.Cleanup(web.Close)
	roots := x509.NewCertPool()
	roots.AddCert(web.Certificate())

	ca, caKey := newCert(t, nil, nil, "test device CA", nil)
	writePEM(t, filepath.Join(root, "ca.pem"), "CERTIFICATE", ca.Raw)
	server, serverKey := newCert(t, ca, caKey, "mqtt", []net.IP{net.IPv4(127, 0, 0, 1)})
	client, clientKey := newCert(t, ca, caKey, "device", nil)
	writePEM(t, filepath.Join(root, "device.pem"), "CERTIFICATE", client.Raw)
	keyDER, err := x509.MarshalECPrivateKey(clientKey)
	if err != nil {
		t.Fatal(err)
	}
	writePEM(t, filepath.Join(root, "device.key"), "EC PRIVATE KEY", keyDER)
	clientCAs := x509.NewCertPool()
	clientCAs.AddCert(ca)
	l, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{{Certificate: [][]byte{server.Raw}, PrivateKey: serverKey}},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    clientCAs,
	})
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
				if c.(*tls.Conn).Handshake() == nil {
					_, _ = io.Copy(io.Discard, c)
				}
			}()
		}
	}()

	accept := filepath.Join(root, "acceptance.toml")
	writeFile(t, accept, acceptanceToml)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(root, "script.json")
	sbx := filepath.Join(root, "sbx")
	writeFile(t, sbx, "#!/bin/sh\nGORACE=atexit_sleep_ms=0 SBX_ACCEPTANCE_FAKE='"+script+"' exec '"+exe+"' \"$@\"\n")
	if err := os.Chmod(sbx, 0o755); err != nil {
		t.Fatal(err)
	}
	r.project, r.accept, r.script, r.sbx = project, accept, script, sbx
	r.sc = fakeScript{
		State:      filepath.Join(root, "state.json"),
		Registry:   filepath.Join(root, "registry.json"),
		Serve:      serve,
		DeployFile: "static/marker.txt",
		Providers:  map[string]*fakeProvider{},
	}
	r.d = driver{roots: roots, poll: 10 * time.Millisecond, settle: 500 * time.Millisecond, startTarget: 20 * time.Second, resumeTarget: 2 * time.Second}
	r.web, r.mqtt = web.URL, "tls://"+l.Addr().String()
	r.initHead = strings.TrimSpace(gitT(t, project, "rev-parse", "HEAD"))
	return r
}

// provider adds a fake provider running archs, resuming on its next connection when autoResume is set.
func (r *rig) provider(name string, autoResume bool, archs ...string) *fakeProvider {
	p := &fakeProvider{
		Capabilities: map[string]any{"isolation": "vm", "hosting": "self-hosted", "auto_resume": autoResume, "archs": archs},
		URLs:         map[string]string{"web": r.web, "mqtt": r.mqtt},
		Delay:        map[string]string{},
		Fail:         map[string]string{},
		SuspendAfter: "0s",
	}
	r.sc.Providers[name] = p
	return p
}

func (r *rig) run(args ...string) (report, int, string) {
	r.t.Helper()
	raw, err := json.Marshal(r.sc)
	if err != nil {
		r.t.Fatal(err)
	}
	writeFile(r.t, r.script, string(raw))
	var stdout, stderr bytes.Buffer
	code := run(r.ctx, append([]string{"--sbx", r.sbx, "--project", r.project, "--acceptance", r.accept}, args...), &stdout, &stderr, r.d)
	var rep report
	r.stdout = stdout.String()
	if code != 2 {
		if strings.Count(stdout.String(), "\n") != 1 {
			r.t.Fatalf("stdout is not one line of JSON: %q\nstderr: %s", stdout.String(), stderr.String())
		}
		if err := json.Unmarshal(stdout.Bytes(), &rep); err != nil {
			r.t.Fatalf("report %q: %v", stdout.String(), err)
		}
	}
	return rep, code, stderr.String()
}

// sandboxes is what the fake provider still holds.
func (r *rig) sandboxes() []fakeSandbox {
	var sandboxes []fakeSandbox
	if err := readJSON(r.sc.State, &sandboxes); err != nil && !os.IsNotExist(err) {
		r.t.Fatal(err)
	}
	return sandboxes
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

func writePEM(t *testing.T, path, kind string, der []byte) {
	t.Helper()
	writeFile(t, path, string(pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der})))
}

func gitT(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return string(out)
}

// newCert issues a certificate for name signed by parent, or a self-signed CA when parent is nil.
func newCert(t *testing.T, parent *x509.Certificate, parentKey *ecdsa.PrivateKey, name string, ips []net.IP) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: name},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		IPAddresses:  ips,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}
	signer, signerKey := tmpl, key
	if parent == nil {
		tmpl.IsCA, tmpl.BasicConstraintsValid, tmpl.KeyUsage = true, true, x509.KeyUsageCertSign
	} else {
		signer, signerKey = parent, parentKey
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, signer, &key.PublicKey, signerKey)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return cert, key
}

func caseOf(t *testing.T, p providerReport, name string) caseResult {
	t.Helper()
	for _, c := range p.Cases {
		if c.Case == name {
			return c
		}
	}
	t.Fatalf("%s's report has no case %s: %+v", p.Provider, name, p.Cases)
	return caseResult{}
}

//----//
// TESTS FOR run (every case on every provider, from one spec and one config)
//----//

func TestEveryCasePassesOnEveryProviderAndTimesAreRecorded(t *testing.T) {
	r := newRig(t)
	alpha := r.provider("alpha", true, "arm64")
	alpha.Capabilities["memory_snapshot"] = true
	alpha.Delay = map[string]string{"publish": "100ms", "new": "100ms", "deploy": "100ms"}
	r.provider("beta", false, "arm64")
	r.provider("gamma", false, "amd64")

	rep, code, stderr := r.run("alpha", "beta", "gamma")
	if code != 0 || !rep.Pass {
		t.Fatalf("run = exit %d, %+v; want every case to pass\nstderr: %s", code, rep, stderr)
	}
	if len(rep.Providers) != 3 {
		t.Fatalf("report covers %d providers; want 3", len(rep.Providers))
	}
	for i, want := range []struct {
		name     string
		cacheHit bool
		resume   string
	}{
		{"alpha", false, "pass"},
		{"beta", true, "not_applicable"},
		{"gamma", false, "not_applicable"},
	} {
		p := rep.Providers[i]
		if p.Provider != want.name || !p.Pass || p.CacheHit != want.cacheHit || p.Image != "key-1" {
			t.Errorf("provider %d = %+v; want %s passing with cache_hit %v", i, p, want.name, want.cacheHit)
		}
		for _, c := range []string{"capabilities", "publish", "ready", "https", "devices", "deploy", "rm"} {
			if got := caseOf(t, p, c); got.Status != "pass" {
				t.Errorf("%s %s = %+v; want pass", p.Provider, c, got)
			}
		}
		if got := caseOf(t, p, "resume"); got.Status != want.resume {
			t.Errorf("%s resume = %+v; want %s", p.Provider, got, want.resume)
		}
		if p.Times.Build == nil || p.Times.ColdStart == nil || p.Times.Deploy == nil {
			t.Errorf("%s times = %+v; want build, cold start and deploy recorded", p.Provider, p.Times)
		}
		if string(p.Capabilities) == "" || !strings.Contains(string(p.Capabilities), `"archs"`) {
			t.Errorf("%s capabilities = %s; want the provider's own JSON", p.Provider, p.Capabilities)
		}
	}
	a := rep.Providers[0]
	if a.Times.Resume == nil || *a.Times.Build < 0.1 || *a.Times.ColdStart < 0.1 || *a.Times.Deploy < 0.1 {
		t.Errorf("alpha times = build %v, cold start %v, deploy %v, resume %v; want each command's own time", *a.Times.Build, *a.Times.ColdStart, *a.Times.Deploy, a.Times.Resume)
	}
	if b := rep.Providers[1]; b.Times.Resume != nil || !strings.Contains(caseOf(t, b, "resume").Reason, "auto_resume") {
		t.Errorf("beta resume = %+v, time %v; want not applicable, naming auto_resume, with no time", caseOf(t, b, "resume"), b.Times.Resume)
	}
	if left := r.sandboxes(); len(left) != 0 {
		t.Errorf("the run left sandboxes %+v; want every one removed", left)
	}
	if head := strings.TrimSpace(gitT(t, r.project, "rev-parse", "HEAD")); head != r.initHead {
		t.Errorf("the project's HEAD moved to %s; want %s", head, r.initHead)
	}
	if status := gitT(t, r.project, "status", "--porcelain"); status != "" {
		t.Errorf("the project has changes after the run: %s", status)
	}
	if trees := gitT(t, r.project, "worktree", "list"); strings.Count(trees, "\n") != 1 {
		t.Errorf("the run left worktrees: %s", trees)
	}

	var raw map[string]any
	if err := json.Unmarshal([]byte(r.stdout), &raw); err != nil {
		t.Fatal(err)
	}
	times := raw["providers"].([]any)[1].(map[string]any)["times"].(map[string]any)
	if _, ok := times["resume"]; !ok || times["resume"] != nil {
		t.Errorf("times = %v; want resume present as null", times)
	}
}

func TestAFailingCaseFailsTheRunWithItsReason(t *testing.T) {
	cases := []struct {
		name      string
		providers []string
		setup     func(r *rig)
		provider  int
		failed    string
		reason    string
		absent    []string
		kept      bool
	}{
		{
			name: "a refused launch",
			setup: func(r *rig) {
				p := r.provider("alpha", true, "arm64")
				p.Fail["new"] = "the account's MicroVM memory quota is exhausted"
			},
			failed: "ready",
			reason: "memory quota is exhausted",
			absent: []string{"https", "devices", "deploy", "resume", "rm"},
		},
		{
			name: "an https URL that does not answer",
			setup: func(r *rig) {
				p := r.provider("alpha", false, "arm64")
				p.URLs["web"] = "https://127.0.0.1:1"
			},
			failed: "https",
			reason: "web",
		},
		{
			name: "a device port that refuses the device's certificate",
			setup: func(r *rig) {
				r.provider("alpha", false, "arm64")
				writeFile(r.t, r.accept, strings.Replace(acceptanceToml, "cert = \"device.pem\"\nkey = \"device.key\"\n", "", 1))
			},
			failed: "devices",
			reason: "mqtt: after 10s: the guest ended the connection after the handshake: remote error: tls: certificate required",
		},
		{
			name: "a launch the case timeout interrupts, which the provider abandons",
			setup: func(r *rig) {
				r.provider("alpha", false, "arm64").Delay["new"] = "1h"
			},
			failed: "ready",
			reason: "timed out after 10s",
			absent: []string{"https", "devices", "deploy", "resume", "rm"},
		},
		{
			name:   "a sandbox new returns not running",
			setup:  func(r *rig) { r.provider("alpha", true, "arm64").NewState = "pending" },
			failed: "ready",
			reason: `state "pending"`,
			absent: []string{"https", "devices", "deploy", "resume"},
		},
		{
			name:   "a deploy that never goes live",
			setup:  func(r *rig) { r.provider("alpha", false, "arm64").SkipDeploy = true },
			failed: "deploy",
			reason: "/static/marker.txt",
		},
		{
			name:   "a sandbox that never suspends",
			setup:  func(r *rig) { r.provider("alpha", true, "arm64").SuspendAfter = "1h" },
			failed: "resume",
			reason: "suspended",
		},
		{
			name:   "rm that leaves the sandbox listed",
			setup:  func(r *rig) { r.provider("alpha", false, "arm64").KeepAfterRm = true },
			failed: "rm",
			reason: "alpha1",
			kept:   true,
		},
		{
			name:      "a second provider that publishes another image key",
			providers: []string{"alpha", "beta"},
			setup: func(r *rig) {
				r.provider("alpha", false, "arm64")
				r.provider("beta", false, "arm64").Image = "key-2"
			},
			provider: 1,
			failed:   "publish",
			reason:   "key-2",
			absent:   []string{"ready", "https", "devices", "deploy", "resume", "rm"},
		},
		{
			name:      "a second provider that rebuilds an architecture the first published",
			providers: []string{"alpha", "beta"},
			setup: func(r *rig) {
				r.provider("alpha", false, "arm64")
				r.provider("beta", false, "arm64").Built = []string{"arm64"}
			},
			provider: 1,
			failed:   "publish",
			reason:   "rebuilt arm64, which alpha published",
			absent:   []string{"ready"},
		},
		{
			name:   "a publish that builds an architecture the provider does not run",
			setup:  func(r *rig) { r.provider("alpha", false, "arm64").Built = []string{"arm64", "amd64"} },
			failed: "publish",
			reason: "built amd64, which alpha does not run",
			absent: []string{"ready"},
		},
		{
			name: "a provider sbx does not know",
			setup: func(r *rig) {
				r.provider("alpha", false, "arm64").Fail["capabilities"] = `provider "alpha" is not one sbx knows`
			},
			failed: "capabilities",
			reason: "not one sbx knows",
			absent: []string{"publish", "ready", "https", "devices", "deploy", "resume", "rm"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			tc.setup(r)
			providers := tc.providers
			if providers == nil {
				providers = []string{"alpha"}
			}
			rep, code, stderr := r.run(providers...)
			if code != 1 || rep.Pass {
				t.Fatalf("run = exit %d, pass %v; want exit 1 and a failed run\nstderr: %s", code, rep.Pass, stderr)
			}
			p := rep.Providers[tc.provider]
			if p.Pass {
				t.Errorf("%s passed; want it failed", p.Provider)
			}
			got := caseOf(t, p, tc.failed)
			if got.Status != "fail" || !strings.Contains(got.Reason, tc.reason) {
				t.Errorf("%s = %+v; want fail naming %q", tc.failed, got, tc.reason)
			}
			for _, c := range p.Cases {
				if slices.Contains(tc.absent, c.Case) {
					t.Errorf("%s after %s failed = %+v; want it left out of the report", c.Case, tc.failed, c)
				}
			}
			if left := r.sandboxes(); (len(left) != 0) != tc.kept {
				t.Errorf("sandboxes left = %+v; want removed unless rm keeps them", left)
			}
		})
	}
}

func TestResumeFailsWithoutAnIdlePolicy(t *testing.T) {
	r := newRig(t)
	r.provider("alpha", true, "arm64")
	writeFile(t, filepath.Join(r.project, "sbx.toml"), strings.Replace(specToml, "[policy]\nidle = \"20ms\"\n", "", 1))
	rep, code, _ := r.run("alpha")
	if got := caseOf(t, rep.Providers[0], "resume"); code != 1 || got.Status != "fail" || !strings.Contains(got.Reason, "policy.idle") {
		t.Errorf("resume with no policy.idle = exit %d, %+v; want a failure naming policy.idle", code, got)
	}
}

func TestUsageAndConfigErrors(t *testing.T) {
	r := newRig(t)
	r.provider("alpha", false, "arm64")
	var stdout, stderr bytes.Buffer
	if code := run(context.Background(), []string{"--project", r.project, "alpha"}, &stdout, &stderr, driver{}); code != 2 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "--acceptance") {
		t.Errorf("no acceptance config = exit %d, stderr %q; want exit 2 naming --acceptance", code, stderr.String())
	}
	for _, tc := range []struct {
		name   string
		args   []string
		accept string
		want   string
	}{
		{name: "no provider", want: "usage"},
		{name: "an unknown field", accept: acceptanceToml + "retries = 3\n", args: []string{"alpha"}, want: "retries"},
		{name: "a bad timeout", accept: strings.Replace(acceptanceToml, `"10s"`, `"soon"`, 1), args: []string{"alpha"}, want: "timeout"},
		{name: "a deploy port that is not https", accept: strings.Replace(acceptanceToml, `port = "web"`, `port = "mqtt"`, 1), args: []string{"alpha"}, want: "deploy.port"},
		{name: "no deploy check", accept: "timeout = \"2s\"\n", args: []string{"alpha"}, want: "deploy.file"},
		{name: "a device table for a port that is not tls", accept: acceptanceToml + "\n[devices.web]\nca = \"ca.pem\"\n", args: []string{"alpha"}, want: "devices.web"},
		{name: "a device key without its certificate", accept: strings.Replace(acceptanceToml, "cert = \"device.pem\"\n", "", 1), args: []string{"alpha"}, want: "devices.mqtt"},
		{name: "a missing CA file", accept: strings.Replace(acceptanceToml, `ca = "ca.pem"`, `ca = "nope.pem"`, 1), args: []string{"alpha"}, want: "nope.pem"},
	} {
		if tc.accept != "" {
			writeFile(t, r.accept, tc.accept)
		}
		_, code, stderr := r.run(tc.args...)
		if code != 2 || !strings.Contains(stderr, tc.want) {
			t.Errorf("%s = exit %d, stderr %q; want exit 2 naming %q", tc.name, code, stderr, tc.want)
		}
		writeFile(t, r.accept, acceptanceToml)
	}
}

func TestRmFollowsEveryLaunchedSandbox(t *testing.T) {
	r := newRig(t)
	r.provider("alpha", true, "arm64").NewState = "pending"
	rep, _, _ := r.run("alpha")
	if got := caseOf(t, rep.Providers[0], "rm"); got.Status != "pass" {
		t.Errorf("rm after a sandbox that is not running = %+v; want pass", got)
	}
}

//----//
// TESTS FOR run (the cold start and resume targets of a memory-snapshot provider)
//----//

func TestMemorySnapshotProvidersAreHeldToTheTimeTargets(t *testing.T) {
	for _, tc := range []struct {
		name          string
		snapshot      bool
		start, resume time.Duration
		failed        string
		reason        string
	}{
		{name: "a slow start", snapshot: true, start: 50 * time.Millisecond, resume: time.Minute, failed: "ready", reason: "past the 50ms cold start target of a memory-snapshot provider"},
		{name: "a slow resume", snapshot: true, start: time.Minute, resume: time.Nanosecond, failed: "resume", reason: "past the 1ns resume target of a memory-snapshot provider"},
		{name: "no memory snapshot", start: 50 * time.Millisecond, resume: time.Nanosecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			p := r.provider("alpha", true, "arm64")
			p.Capabilities["memory_snapshot"] = tc.snapshot
			p.Delay["new"] = "100ms"
			r.d.startTarget, r.d.resumeTarget = tc.start, tc.resume
			rep, code, stderr := r.run("alpha")
			a := rep.Providers[0]
			for _, c := range a.Cases {
				want := "pass"
				if c.Case == tc.failed {
					want = "fail"
				}
				if c.Status != want || want == "fail" && !strings.Contains(c.Reason, tc.reason) {
					t.Errorf("%s = %+v; want %s naming %q", c.Case, c, want, tc.reason)
				}
			}
			if len(a.Cases) != 8 || (code == 0) != (tc.failed == "") {
				t.Errorf("run = exit %d with cases %+v; want every case run, failing only %q\nstderr: %s", code, a.Cases, tc.failed, stderr)
			}
			if a.Times.ColdStart == nil || a.Times.Resume == nil {
				t.Errorf("times = %+v; want cold start and resume recorded past their targets", a.Times)
			}
		})
	}
}

func TestResumeIsTimedOnAShortPoll(t *testing.T) {
	r := newRig(t)
	r.provider("alpha", true, "arm64")
	r.d.poll = time.Second
	r.dropRoot = 2
	rep, code, stderr := r.run("alpha")
	a := rep.Providers[0]
	if code != 0 || a.Times.Resume == nil || *a.Times.Resume >= 0.5 {
		t.Fatalf("run = exit %d, resume %v; want the resume probe retried well inside the 1s case poll\nstderr: %s", code, a.Times.Resume, stderr)
	}
	if hits := r.rootHits.Load(); hits != 3 {
		t.Errorf("/ was requested %d times; want https once, then resume's dropped probe and its retry", hits)
	}
}

//----//
// TESTS FOR run (an interrupt partway through a provider)
//----//

func TestAnInterruptStillRemovesTheSandboxAndTheDeployWorktree(t *testing.T) {
	for _, tc := range []struct {
		name   string
		locked bool
	}{
		{name: "while git adds the worktree", locked: true},
		{name: "during the deploy", locked: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := newRig(t)
			r.provider("alpha", false, "arm64").Delay["deploy"] = "1h"
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			r.ctx = ctx
			go func() {
				for ctx.Err() == nil {
					out, err := exec.Command("git", "-C", r.project, "worktree", "list").Output()
					if err == nil && strings.Count(string(out), "\n") == 2 && strings.Contains(string(out), "locked") == tc.locked {
						cancel()
						return
					}
					time.Sleep(time.Millisecond)
				}
			}()
			rep, code, stderr := r.run("alpha")
			a := rep.Providers[0]
			if code != 1 || caseOf(t, a, "deploy").Status != "fail" {
				t.Fatalf("run = exit %d, deploy %+v; want the interrupted deploy failed\nstderr: %s", code, caseOf(t, a, "deploy"), stderr)
			}
			if got := caseOf(t, a, "rm"); got.Status != "pass" {
				t.Errorf("rm after an interrupt = %+v; want pass", got)
			}
			if left := r.sandboxes(); len(left) != 0 {
				t.Errorf("an interrupted run left sandboxes %+v; want every one removed", left)
			}
			if trees := gitT(t, r.project, "worktree", "list"); strings.Count(trees, "\n") != 1 {
				t.Errorf("an interrupted run left worktrees: %q", trees)
			}
		})
	}
}
