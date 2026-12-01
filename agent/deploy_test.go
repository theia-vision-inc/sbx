package agent_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/theia-vision-inc/sbx/agent"
	"github.com/theia-vision-inc/sbx/spec"
)

func archive(t *testing.T, headers ...*tar.Header) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, h := range headers {
		body := h.Linkname
		if h.Typeflag == tar.TypeReg {
			h.Size = int64(len(body))
			h.Linkname = ""
		}
		if h.Mode == 0 {
			h.Mode = 0o644
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			if _, err := io.WriteString(tw, body); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func file(name, body string) *tar.Header {
	return &tar.Header{Name: name, Typeflag: tar.TypeReg, Linkname: body}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

//----//
// TESTS FOR deploy
//----//

func TestDeploySwapsAppCodeAndRerunsReady(t *testing.T) {
	marks := t.TempDir()
	s := processSpec(map[string]spec.Service{
		"web": {Command: []string{"sh", "-c", "cat app.txt; echo; exec sleep 60"}},
	})
	s.Ready = []string{"sh", "-c", `echo x >> "$MARKS/ready"`}
	s.Deploy = []string{"sh", "-c", "echo building $(cat app.txt); cp app.txt deployed.txt"}
	cfg := config(t, s)
	cfg.Launch.Env = map[string]string{"MARKS": marks}
	if err := os.WriteFile(filepath.Join(cfg.Dir, "app.txt"), []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	sb := boot(t, cfg)
	waitReady(t, sb)
	before := strings.Count(readFile(t, filepath.Join(marks, "ready")), "x")

	var progress bytes.Buffer
	started := time.Now()
	err := sb.client.Deploy(context.Background(), "rev-2", bytes.NewReader(archive(t,
		&tar.Header{Name: "./", Typeflag: tar.TypeDir, Mode: 0o755},
		file("./app.txt", "v2"),
		&tar.Header{Name: "lib/", Typeflag: tar.TypeDir, Mode: 0o755},
		&tar.Header{Name: "lib/run.sh", Typeflag: tar.TypeReg, Linkname: "#!/bin/sh\n", Mode: 0o4777},
		&tar.Header{Name: "current", Typeflag: tar.TypeSymlink, Linkname: "lib/run.sh"},
		&tar.Header{Name: "lib/copy.sh", Typeflag: tar.TypeLink, Linkname: "lib/run.sh"},
	)), &progress)
	if err != nil {
		t.Fatalf("Deploy = %v; progress:\n%s", err, progress.String())
	}
	if elapsed := time.Since(started); elapsed > 5*time.Second {
		t.Errorf("Deploy took %s; want seconds", elapsed)
	}
	if !strings.Contains(progress.String(), "building v2\n") {
		t.Errorf("progress = %q; want the deploy command's output", progress.String())
	}
	if got := readFile(t, filepath.Join(cfg.Dir, "deployed.txt")); got != "v2" {
		t.Errorf("deployed.txt = %q", got)
	}
	if after := strings.Count(readFile(t, filepath.Join(marks, "ready")), "x"); after <= before {
		t.Errorf("ready ran %d times before the deploy and %d after; want it re-run", before, after)
	}
	info, err := os.Stat(filepath.Join(cfg.Dir, "lib/run.sh"))
	if err != nil || info.Mode().Perm() != 0o755 || info.Mode()&fs.ModeSetuid != 0 {
		t.Errorf("lib/run.sh mode = %v, %v; want 0755 without setuid", info, err)
	}
	if target, err := os.Readlink(filepath.Join(cfg.Dir, "current")); err != nil || target != "lib/run.sh" {
		t.Errorf("current -> %q, %v", target, err)
	}
	if got := readFile(t, filepath.Join(cfg.Dir, "lib/copy.sh")); got != "#!/bin/sh\n" {
		t.Errorf("hard link body = %q", got)
	}
	eventually(t, "the restarted service", func() bool { return strings.Contains(logLines(t, sb, "web"), "v2\n") })
	waitReady(t, sb)
}

func TestDeployReportsAFailingDeployCommand(t *testing.T) {
	s := processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}})
	s.Deploy = []string{"sh", "-c", "echo nope; exit 4"}
	sb := boot(t, config(t, s))
	waitReady(t, sb)
	var progress bytes.Buffer
	err := sb.client.Deploy(context.Background(), "rev-3", bytes.NewReader(archive(t, file("a.txt", "a"))), &progress)
	var agentErr *agent.Error
	if !errors.As(err, &agentErr) || agentErr.Status != 0 || !strings.Contains(agentErr.Message, "exited 4") {
		t.Fatalf("Deploy = %v; want the agent's error naming exit 4", err)
	}
	if !strings.Contains(progress.String(), "nope\n") {
		t.Errorf("progress = %q; want the command's output", progress.String())
	}
}

func TestDeployRefusesASecondDeployWhileOneRuns(t *testing.T) {
	gate := t.TempDir()
	s := processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}})
	s.Deploy = []string{"sh", "-c", `while [ ! -f "$GATE/open" ]; do sleep 0.05; done`}
	cfg := config(t, s)
	cfg.Launch.Env = map[string]string{"GATE": gate}
	sb := boot(t, cfg)
	waitReady(t, sb)

	progress := &syncBuffer{}
	first := make(chan error, 1)
	go func() {
		first <- sb.client.Deploy(context.Background(), "rev-a", bytes.NewReader(archive(t, file("a.txt", "a"))), progress)
	}()
	eventually(t, "the deploy command", func() bool { return strings.Contains(progress.String(), "Running the deploy command") })

	err := sb.client.Deploy(context.Background(), "rev-b", bytes.NewReader(archive(t, file("b.txt", "b"))), io.Discard)
	var agentErr *agent.Error
	if !errors.As(err, &agentErr) || agentErr.Status != http.StatusConflict {
		t.Errorf("second Deploy = %v; want a 409 *agent.Error", err)
	}
	if err := os.WriteFile(filepath.Join(gate, "open"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := <-first; err != nil {
		t.Errorf("first Deploy = %v", err)
	}
}

func TestDeployRefusesUnsafeArchiveEntries(t *testing.T) {
	cases := map[string]*tar.Header{
		"absolute path":      file("/etc/evil", "x"),
		"parent path":        file("../evil", "x"),
		"nested parent path": file("lib/../../evil", "x"),
		"absolute symlink":   {Name: "link", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"},
		"escaping symlink":   {Name: "lib/link", Typeflag: tar.TypeSymlink, Linkname: "../../etc"},
		"escaping hard link": {Name: "link", Typeflag: tar.TypeLink, Linkname: "../outside"},
		"character device":   {Name: "tty", Typeflag: tar.TypeChar, Devmajor: 5},
		"block device":       {Name: "disk", Typeflag: tar.TypeBlock, Devmajor: 8},
		"named pipe":         {Name: "fifo", Typeflag: tar.TypeFifo},
	}
	s := processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}})
	cfg := config(t, s)
	sb := boot(t, cfg)
	waitReady(t, sb)
	for name, entry := range cases {
		t.Run(name, func(t *testing.T) {
			err := sb.client.Deploy(context.Background(), "rev", bytes.NewReader(archive(t, file("first.txt", "x"), entry)), io.Discard)
			var agentErr *agent.Error
			if !errors.As(err, &agentErr) || agentErr.Status != 0 {
				t.Fatalf("Deploy = %v; want the agent's error", err)
			}
			if _, err := os.Lstat(filepath.Join(cfg.Dir, "first.txt")); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("first.txt was extracted from a refused archive (%v)", err)
			}
		})
	}
}

func TestDeployNeverWritesThroughASymlinkOutOfTheProject(t *testing.T) {
	outside := t.TempDir()
	s := processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}})
	cfg := config(t, s)
	if err := os.Symlink(outside, filepath.Join(cfg.Dir, "out")); err != nil {
		t.Fatal(err)
	}
	sb := boot(t, cfg)
	waitReady(t, sb)
	for _, entry := range []*tar.Header{
		file("out/evil", "x"),
		{Name: "out/link", Typeflag: tar.TypeSymlink, Linkname: "x"},
	} {
		err := sb.client.Deploy(context.Background(), "rev", bytes.NewReader(archive(t, entry)), io.Discard)
		var agentErr *agent.Error
		if !errors.As(err, &agentErr) {
			t.Errorf("Deploy of %s = %v; want the agent's error", entry.Name, err)
		}
	}
	if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
		t.Errorf("outside directory holds %v, %v; want nothing", entries, err)
	}
}

func TestDeployRefusesABodyThatIsNotAGzipTar(t *testing.T) {
	sb := boot(t, config(t, processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}})))
	err := sb.client.Deploy(context.Background(), "rev", strings.NewReader("not a tarball"), io.Discard)
	var agentErr *agent.Error
	if !errors.As(err, &agentErr) || !strings.Contains(agentErr.Message, "not a gzip tar") {
		t.Fatalf("Deploy = %v; want the agent's error", err)
	}
}

func TestDeployRefusesARequestWithoutARevision(t *testing.T) {
	sb := boot(t, config(t, processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}})))
	err := sb.client.Deploy(context.Background(), "", bytes.NewReader(archive(t, file("a.txt", "a"))), io.Discard)
	var agentErr *agent.Error
	if !errors.As(err, &agentErr) || agentErr.Status != http.StatusBadRequest {
		t.Fatalf("Deploy = %v; want a 400 *agent.Error", err)
	}
}

//----//
// TESTS FOR secret injection (secrets never appear on disk or in the agent's log)
//----//

func TestSecretsReachEveryCommandButNeverDiskOrLogs(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	s := processSpec(map[string]spec.Service{
		"web": {Command: []string{"sh", "-c", `test "${#API_KEY}" -gt 0 && echo has-secret; exec sleep 60`}},
		"db":  {Image: "img@sha256:" + strings.Repeat("c", 64)},
	})
	s.Secrets = []string{"API_KEY"}
	s.Ready = []string{"sh", "-c", `test -n "$API_KEY"`}
	s.Deploy = []string{"sh", "-c", `test -n "$API_KEY" && echo deploy-saw-secret`}
	cfg := config(t, s)
	cfg.Launch.Secrets = map[string]string{"API_KEY": secret}
	sb := boot(t, cfg)
	waitReady(t, sb)
	eventually(t, "the service to see its secret", func() bool { return strings.Contains(logLines(t, sb, "web"), "has-secret") })

	var stdout bytes.Buffer
	if code, err := sb.client.Exec(context.Background(), []string{"printenv", "API_KEY"}, nil, &stdout, io.Discard); err != nil || code != 0 || stdout.String() != secret+"\n" {
		t.Errorf("Exec printenv = %d, %v, %q", code, err, stdout.String())
	}
	var progress bytes.Buffer
	if err := sb.client.Deploy(context.Background(), "rev-s", bytes.NewReader(archive(t, file("app.txt", "v2"))), &progress); err != nil {
		t.Fatalf("Deploy = %v", err)
	}
	if !strings.Contains(progress.String(), "deploy-saw-secret") {
		t.Errorf("progress = %q; want the deploy command to see the secret", progress.String())
	}
	sb.stop()

	for _, dir := range []string{cfg.Dir, tmp} {
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || !d.Type().IsRegular() {
				return err
			}
			if strings.Contains(readFile(t, path), secret) {
				t.Errorf("%s holds the secret", path)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if strings.Contains(sb.log.String(), secret) {
		t.Errorf("the agent's log holds the secret:\n%s", sb.log.String())
	}
	for _, call := range sb.docker.recorded() {
		if strings.Contains(strings.Join(call.args, " "), secret) {
			t.Errorf("docker argv holds the secret: %v", call.args)
		}
	}
}
