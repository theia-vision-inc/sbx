package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/theia-vision-inc/sbx/agent"
)

const sbxToml = `name = "demo"
ready = ["true"]
secrets = ["API_KEY"]

[image]
dockerfile = "Dockerfile"

[services.web]
command = ["sleep", "60"]
`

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

func write(t *testing.T, path, body string) string {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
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

//----//
// TESTS FOR run
//----//

func TestRunServesTheSpecWithItsLaunchConfig(t *testing.T) {
	dir := t.TempDir()
	specFile := write(t, filepath.Join(dir, "sbx.toml"), sbxToml)
	launch := write(t, filepath.Join(t.TempDir(), "launch.json"), `{"id":"abc","domain":"sbx.example.com","agent_token":"tok","secrets":{"API_KEY":"k"},"env":{}}`)
	address := freeAddress(t)
	ctx, cancel := context.WithCancel(context.Background())
	var stderr bytes.Buffer
	done := make(chan error, 1)
	go func() { done <- run(ctx, []string{"--launch", launch, "--listen", address, specFile}, &stderr) }()

	client := agent.NewClient("http://"+address, map[string][]string{agent.TokenHeader: {"tok"}})
	var stdout bytes.Buffer
	deadline := time.Now().Add(10 * time.Second)
	for {
		code, err := client.Exec(ctx, []string{"pwd"}, nil, &stdout, &stdout)
		if err == nil && code == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("Exec = %d, %v", code, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if real, _ := filepath.EvalSymlinks(dir); strings.TrimSpace(stdout.String()) != dir && strings.TrimSpace(stdout.String()) != real {
		t.Errorf("exec ran in %q; want the spec's directory %q", stdout.String(), dir)
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("run = %v; log:\n%s", err, stderr.String())
	}
}

func TestRunWithHooksAndNoLaunchStartsPrepared(t *testing.T) {
	dir := t.TempDir()
	specFile := write(t, filepath.Join(dir, "sbx.toml"), strings.Replace(sbxToml, `ready = ["true"]`, `ready = ["true"]
seed = ["sh", "-c", "echo seeded >> seed.log"]`, 1))
	state := filepath.Join(t.TempDir(), "state")
	address := freeAddress(t)
	ctx, cancel := context.WithCancel(context.Background())
	var stderr syncBuffer
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, []string{"--hooks", "lambda-microvm", "--state", state, "--listen", address, specFile}, &stderr)
	}()
	hook := "http://" + address + "/aws/lambda-microvms/runtime/v1/"
	deadline := time.Now().Add(10 * time.Second)
	for {
		resp, err := http.Post(hook+"ready", "", nil)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("the ready hook never answered 200; log:\n%s", stderr.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
	if _, err := os.Stat(filepath.Join(state, "seeded")); err != nil {
		t.Errorf("the seed marker under --state = %v", err)
	}
	body := `{"microvmId":"vm-7","runHookPayload":"{\"secrets\":{\"API_KEY\":\"k\"}}"}`
	resp, err := http.Post(hook+"run", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("run hook = %d; log:\n%s", resp.StatusCode, stderr.String())
	}
	var stdout bytes.Buffer
	client := agent.NewClient("http://"+address, nil)
	if code, err := client.Exec(ctx, []string{"sh", "-c", `echo "$SBX_ID $API_KEY"`}, nil, &stdout, &stdout); err != nil || code != 0 || stdout.String() != "vm-7 k\n" {
		t.Errorf("Exec after the run hook = %d, %v, %q", code, err, stdout.String())
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("run = %v; log:\n%s", err, stderr.String())
	}
	if !strings.Contains(stderr.String(), "Run hook delivered the launch config") {
		t.Errorf("log = %q; want the guest hooks logging through the agent's JSON log", stderr.String())
	}
}

func TestAgentStartsPreparedWithFlag(t *testing.T) {
	dir := t.TempDir()
	specFile := write(t, filepath.Join(dir, "sbx.toml"), strings.Replace(sbxToml, `ready = ["true"]`, `ready = ["true"]
seed = ["sh", "-c", "echo seeded >> seed.log"]`, 1))
	address := freeAddress(t)
	ctx, cancel := context.WithCancel(context.Background())
	var stderr syncBuffer
	done := make(chan error, 1)
	t.Setenv("SBX_AGENT_TOKEN", "prep-tok")
	go func() {
		done <- run(ctx, []string{"--prepared", "--launch", filepath.Join(dir, "none.json"), "--state", t.TempDir(), "--listen", address, specFile}, &stderr)
	}()
	client := agent.NewClient("http://"+address, http.Header{agent.TokenHeader: {"prep-tok"}})
	deadline := time.Now().Add(10 * time.Second)
	for prepared, _ := client.Prepared(ctx); !prepared; prepared, _ = client.Prepared(ctx) {
		if time.Now().After(deadline) {
			t.Fatalf("never prepared; log:\n%s", stderr.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	if ready, err := client.Ready(ctx); err != nil || ready {
		t.Errorf("Ready while prepared = %v, %v; want false with no launch config", ready, err)
	}
	req, _ := http.NewRequest(http.MethodGet, "http://"+address+"/aws/lambda-microvms/runtime/v1/ready", nil)
	req.Header.Set(agent.TokenHeader, "prep-tok")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("a provider hook answered %d; want no hooks mounted", resp.StatusCode)
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("run = %v; log:\n%s", err, stderr.String())
	}
}

func TestPreparedAgentRefusesWithoutToken(t *testing.T) {
	specFile := write(t, filepath.Join(t.TempDir(), "sbx.toml"), sbxToml)
	t.Setenv("SBX_AGENT_TOKEN", "")
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	err := run(ctx, []string{"--prepared", "--listen", freeAddress(t), specFile}, &bytes.Buffer{})
	if err == nil || !strings.Contains(err.Error(), "SBX_AGENT_TOKEN") {
		t.Fatalf("run --prepared without a token = %v; want a refusal naming SBX_AGENT_TOKEN", err)
	}
}

func TestPreparedAgentEnforcesToken(t *testing.T) {
	dir := t.TempDir()
	specFile := write(t, filepath.Join(dir, "sbx.toml"), sbxToml)
	address := freeAddress(t)
	ctx, cancel := context.WithCancel(context.Background())
	var stderr syncBuffer
	done := make(chan error, 1)
	t.Setenv("SBX_AGENT_TOKEN", "prep-tok")
	go func() {
		done <- run(ctx, []string{"--prepared", "--state", t.TempDir(), "--listen", address, specFile}, &stderr)
	}()
	right := agent.NewClient("http://"+address, http.Header{agent.TokenHeader: {"prep-tok"}})
	deadline := time.Now().Add(10 * time.Second)
	for prepared, _ := right.Prepared(ctx); !prepared; prepared, _ = right.Prepared(ctx) {
		if time.Now().After(deadline) {
			t.Fatalf("never prepared; log:\n%s", stderr.String())
		}
		time.Sleep(20 * time.Millisecond)
	}
	for _, token := range []string{"", "wrong"} {
		h := http.Header{}
		if token != "" {
			h.Set(agent.TokenHeader, token)
		}
		_, err := agent.NewClient("http://"+address, h).Exec(ctx, []string{"true"}, nil, io.Discard, io.Discard)
		var agentErr *agent.Error
		if !errors.As(err, &agentErr) || agentErr.Status != http.StatusForbidden {
			t.Errorf("Exec with token %q = %v; want a 403 *agent.Error", token, err)
		}
	}
	var stdout bytes.Buffer
	if code, err := right.Exec(ctx, []string{"sh", "-c", `echo "[$SBX_AGENT_TOKEN]"`}, nil, &stdout, &stdout); err != nil || code != 0 || stdout.String() != "[]\n" {
		t.Errorf("Exec with the token = %d, %v, %q; want it served without the token in its environment", code, err, stdout.String())
	}
	cancel()
	if err := <-done; err != nil {
		t.Errorf("run = %v; log:\n%s", err, stderr.String())
	}
	if strings.Contains(stderr.String(), "prep-tok") {
		t.Errorf("log holds the token: %s", stderr.String())
	}
}

func TestRunRefusesBadInput(t *testing.T) {
	dir := t.TempDir()
	specFile := write(t, filepath.Join(dir, "sbx.toml"), sbxToml)
	cases := map[string]struct {
		args []string
		want string
	}{
		"no spec":                    {nil, "usage"},
		"invalid spec":               {[]string{write(t, filepath.Join(dir, "bad.toml"), "name = 1\n")}, "bad.toml"},
		"missing launch":             {[]string{"--launch", filepath.Join(dir, "none.json"), specFile}, "none.json"},
		"malformed launch":           {[]string{"--launch", write(t, filepath.Join(dir, "l.json"), "{"), specFile}, "l.json"},
		"wrong secrets":              {[]string{"--launch", write(t, filepath.Join(dir, "s.json"), `{"secrets":{}}`), "--listen", freeAddress(t), specFile}, "API_KEY"},
		"unknown hooks":              {[]string{"--hooks", "nope", specFile}, "nope"},
		"hooks and a missing launch": {[]string{"--hooks", "lambda-microvm", "--launch", filepath.Join(dir, "gone.json"), specFile}, "gone.json"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			err := run(context.Background(), c.args, &bytes.Buffer{})
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("run = %v; want an error naming %q", err, c.want)
			}
		})
	}
}
