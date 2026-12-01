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
	"strings"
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

const acceptanceToml = `timeout = "2s"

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
	project  string
	accept   string
	script   string
	sbx      string
	sc       fakeScript
	roots    *x509.CertPool
	web      string
	mqtt     string
	initHead string
	stdout   string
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
	web := httptest.NewTLSServer(http.FileServer(http.Dir(serve)))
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
	r := &rig{
		t:       t,
		project: project,
		accept:  accept,
		script:  script,
		sbx:     sbx,
		sc: fakeScript{
			State:      filepath.Join(root, "state.json"),
			Serve:      serve,
			DeployFile: "static/marker.txt",
			Providers:  map[string]fakeProvider{},
		},
		roots: roots,
		web:   web.URL,
		mqtt:  "tls://" + l.Addr().String(),
	}
	r.initHead = strings.TrimSpace(gitT(t, project, "rev-parse", "HEAD"))
	return r
}

// provider adds a fake provider running archs, resuming on its next connection when autoResume is set.
func (r *rig) provider(name string, autoResume bool, archs ...string) *fakeProvider {
	p := fakeProvider{
		Capabilities: map[string]any{"isolation": "vm", "hosting": "self-hosted", "auto_resume": autoResume, "archs": archs},
		URLs:         map[string]string{"web": r.web, "mqtt": r.mqtt},
		Delay:        map[string]string{},
		Fail:         map[string]string{},
		SuspendAfter: "0s",
	}
	r.sc.Providers[name] = p
	return &p
}

func (r *rig) set(name string, p *fakeProvider) { r.sc.Providers[name] = *p }

func (r *rig) run(args ...string) (report, int, string) {
	r.t.Helper()
	raw, err := json.Marshal(r.sc)
	if err != nil {
		r.t.Fatal(err)
	}
	writeFile(r.t, r.script, string(raw))
	var stdout, stderr bytes.Buffer
	code := run(context.Background(), append([]string{"--sbx", r.sbx, "--project", r.project, "--acceptance", r.accept}, args...), &stdout, &stderr, driver{roots: r.roots, poll: 10 * time.Millisecond})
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
	alpha.Delay = map[string]string{"publish": "100ms", "new": "100ms", "deploy": "100ms"}
	r.set("alpha", alpha)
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
		if p.Provider != want.name || !p.Pass || p.CacheHit != want.cacheHit || p.Image != "key-1" || p.Sandbox == "" {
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
		skipped   []string
		kept      bool
	}{
		{
			name: "a refused launch",
			setup: func(r *rig) {
				p := r.provider("alpha", true, "arm64")
				p.Fail["new"] = "the account's MicroVM memory quota is exhausted"
				r.set("alpha", p)
			},
			failed:  "ready",
			reason:  "memory quota is exhausted",
			skipped: []string{"https", "devices", "deploy", "resume", "rm"},
		},
		{
			name: "an https URL that does not answer",
			setup: func(r *rig) {
				p := r.provider("alpha", false, "arm64")
				p.URLs["web"] = "https://127.0.0.1:1"
				r.set("alpha", p)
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
			reason: "mqtt: after 2s: the guest ended the connection after the handshake: remote error: tls: certificate required",
		},
		{
			name:   "a deploy that never goes live",
			setup:  func(r *rig) { p := r.provider("alpha", false, "arm64"); p.SkipDeploy = true; r.set("alpha", p) },
			failed: "deploy",
			reason: "/static/marker.txt",
		},
		{
			name:   "a sandbox that never suspends",
			setup:  func(r *rig) { p := r.provider("alpha", true, "arm64"); p.SuspendAfter = "1h"; r.set("alpha", p) },
			failed: "resume",
			reason: "suspended",
		},
		{
			name:   "rm that leaves the sandbox listed",
			setup:  func(r *rig) { p := r.provider("alpha", false, "arm64"); p.KeepAfterRm = true; r.set("alpha", p) },
			failed: "rm",
			reason: "alpha1",
			kept:   true,
		},
		{
			name:      "a second provider that publishes another image key",
			providers: []string{"alpha", "beta"},
			setup: func(r *rig) {
				r.provider("alpha", false, "arm64")
				p := r.provider("beta", false, "arm64")
				p.Image = "key-2"
				r.set("beta", p)
			},
			provider: 1,
			failed:   "publish",
			reason:   "key-2",
			skipped:  []string{"ready", "https", "devices", "deploy", "resume", "rm"},
		},
		{
			name: "a provider sbx does not know",
			setup: func(r *rig) {
				r.provider("alpha", false, "arm64")
				r.sc.Providers["alpha"].Fail["capabilities"] = `provider "alpha" is not one sbx knows`
			},
			failed:  "capabilities",
			reason:  "not one sbx knows",
			skipped: []string{"publish", "ready", "https", "devices", "deploy", "resume", "rm"},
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
			for _, c := range tc.skipped {
				if s := caseOf(t, p, c); s.Status != "skipped" || s.Reason == "" {
					t.Errorf("%s after %s failed = %+v; want skipped with a reason", c, tc.failed, s)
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
	for _, tc := range []struct {
		name   string
		args   []string
		accept string
		want   string
	}{
		{name: "no provider", want: "usage"},
		{name: "no acceptance config", args: []string{"--sbx", "sbx", "alpha"}, want: "--acceptance"},
		{name: "an unknown field", accept: acceptanceToml + "retries = 3\n", args: []string{"alpha"}, want: "retries"},
		{name: "a bad timeout", accept: strings.Replace(acceptanceToml, `"2s"`, `"soon"`, 1), args: []string{"alpha"}, want: "timeout"},
		{name: "a deploy port that is not https", accept: strings.Replace(acceptanceToml, `port = "web"`, `port = "mqtt"`, 1), args: []string{"alpha"}, want: "deploy.port"},
		{name: "no deploy check", accept: "timeout = \"2s\"\n", args: []string{"alpha"}, want: "deploy.file"},
		{name: "a device table for a port that is not tls", accept: acceptanceToml + "\n[devices.web]\nca = \"ca.pem\"\n", args: []string{"alpha"}, want: "devices.web"},
		{name: "a device key without its certificate", accept: strings.Replace(acceptanceToml, "cert = \"device.pem\"\n", "", 1), args: []string{"alpha"}, want: "devices.mqtt"},
		{name: "a missing CA file", accept: strings.Replace(acceptanceToml, `ca = "ca.pem"`, `ca = "nope.pem"`, 1), args: []string{"alpha"}, want: "nope.pem"},
	} {
		if tc.accept != "" {
			writeFile(t, r.accept, tc.accept)
		}
		args := tc.args
		if tc.name == "no acceptance config" {
			var stdout, stderr bytes.Buffer
			code := run(context.Background(), append([]string{"--project", r.project}, args...), &stdout, &stderr, driver{})
			if code != 2 || stdout.Len() != 0 || !strings.Contains(stderr.String(), tc.want) {
				t.Errorf("%s = exit %d, stderr %q; want exit 2 naming %q", tc.name, code, stderr.String(), tc.want)
			}
			continue
		}
		_, code, stderr := r.run(args...)
		if code != 2 || !strings.Contains(stderr, tc.want) {
			t.Errorf("%s = exit %d, stderr %q; want exit 2 naming %q", tc.name, code, stderr, tc.want)
		}
		writeFile(t, r.accept, acceptanceToml)
	}
}
