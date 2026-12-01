package main

import (
	"bytes"
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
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

func TestRunRefusesBadInput(t *testing.T) {
	dir := t.TempDir()
	specFile := write(t, filepath.Join(dir, "sbx.toml"), sbxToml)
	cases := map[string]struct {
		args []string
		want string
	}{
		"no spec":          {nil, "usage"},
		"invalid spec":     {[]string{write(t, filepath.Join(dir, "bad.toml"), "name = 1\n")}, "bad.toml"},
		"missing launch":   {[]string{"--launch", filepath.Join(dir, "none.json"), specFile}, "none.json"},
		"malformed launch": {[]string{"--launch", write(t, filepath.Join(dir, "l.json"), "{"), specFile}, "l.json"},
		"wrong secrets":    {[]string{"--launch", write(t, filepath.Join(dir, "s.json"), `{"secrets":{}}`), "--listen", freeAddress(t), specFile}, "API_KEY"},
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
