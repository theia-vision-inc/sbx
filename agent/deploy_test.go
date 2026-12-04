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
	"runtime"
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
	eventually(t, "the restarted service", func() bool { return strings.Contains(logLines(t, sb, "web"), "v2\n") })
	waitReady(t, sb)
}

func TestDeployGivesTheDeployCommandItsRevision(t *testing.T) {
	s := processSpec(map[string]spec.Service{
		"web": {Command: []string{"sh", "-c", `echo "$(cat app.txt) revision=${SBX_REVISION-unset}"; exec sleep 60`}},
	})
	s.Deploy = []string{"sh", "-c", `echo "deploying $SBX_REVISION"`}
	cfg := config(t, s)
	cfg.Launch.Env = map[string]string{"SBX_REVISION": "launch"}
	if err := os.WriteFile(filepath.Join(cfg.Dir, "app.txt"), []byte("v1"), 0o644); err != nil {
		t.Fatal(err)
	}
	sb := boot(t, cfg)
	waitReady(t, sb)
	var progress bytes.Buffer
	if err := sb.client.Deploy(context.Background(), "rev-7", bytes.NewReader(archive(t, file("app.txt", "v2"))), &progress); err != nil {
		t.Fatalf("Deploy = %v; progress:\n%s", err, progress.String())
	}
	if !strings.Contains(progress.String(), "deploying rev-7\n") {
		t.Errorf("progress = %q; want the deploy command to see SBX_REVISION=rev-7", progress.String())
	}
	eventually(t, "the restarted service", func() bool { return strings.Contains(logLines(t, sb, "web"), "v2 revision=") })
	if logs := logLines(t, sb, "web"); !strings.Contains(logs, "v2 revision=launch\n") {
		t.Errorf("web logs = %q; want a service started after the deploy with its launch SBX_REVISION, not the deploy's", logs)
	}
}

func deployFiles(t *testing.T, sb *sandbox, revision string, headers ...*tar.Header) error {
	t.Helper()
	var progress bytes.Buffer
	err := sb.client.Deploy(context.Background(), revision, bytes.NewReader(archive(t, headers...)), &progress)
	if err != nil {
		t.Logf("Deploy %s progress:\n%s", revision, progress.String())
	}
	return err
}

func exists(t *testing.T, path string) bool {
	t.Helper()
	_, err := os.Lstat(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return err == nil
}

func TestDeployRemovesAFileTheCommitDeleted(t *testing.T) {
	s := processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}})
	s.Deploy = []string{"sh", "-c", `[ "$SBX_REVISION" = rev-1 ] || { [ ! -e b.txt ] && [ ! -L link ]; } || { echo "b.txt or link is still there"; exit 3; }`}
	cfg := config(t, s)
	first := boot(t, cfg)
	waitReady(t, first)
	if err := deployFiles(t, first, "rev-1", file("./a.txt", "a"), file("./b.txt", "b"), &tar.Header{Name: "./link", Typeflag: tar.TypeSymlink, Linkname: "a.txt"}); err != nil {
		t.Fatalf("first Deploy = %v", err)
	}
	first.stop()
	sb := boot(t, cfg)
	waitReady(t, sb)
	if err := deployFiles(t, sb, "rev-2", file("./a.txt", "a2")); err != nil {
		t.Fatalf("second Deploy = %v", err)
	}
	for _, name := range []string{"b.txt", "link"} {
		if exists(t, filepath.Join(sb.dir, name)) {
			t.Errorf("%s survived a deploy whose commit deleted it", name)
		}
	}
	if got := readFile(t, filepath.Join(sb.dir, "a.txt")); got != "a2" {
		t.Errorf("a.txt = %q; want a2", got)
	}
}

func TestDeployKeepsFilesNoDeployDelivered(t *testing.T) {
	s := processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}})
	s.Seed = []string{"sh", "-c", "echo seeded > seeded.txt"}
	cfg := config(t, s)
	if err := os.WriteFile(filepath.Join(cfg.Dir, "image.txt"), []byte("image"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(cfg.Dir, "real"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real", filepath.Join(cfg.Dir, "lib")); err != nil {
		t.Fatal(err)
	}
	sb := boot(t, cfg)
	waitReady(t, sb)
	if err := deployFiles(t, sb, "rev-1", file("app.txt", "v1"), file("lib/x.txt", "x")); err != nil {
		t.Fatalf("first Deploy = %v", err)
	}
	if err := deployFiles(t, sb, "rev-2", file("app.txt", "v2")); err != nil {
		t.Fatalf("second Deploy = %v", err)
	}
	for _, name := range []string{"image.txt", "seeded.txt", "lib", "real"} {
		if !exists(t, filepath.Join(sb.dir, name)) {
			t.Errorf("%s, which no deploy delivered, is gone", name)
		}
	}
	if exists(t, filepath.Join(sb.dir, "real/x.txt")) {
		t.Errorf("lib/x.txt survived a deploy whose commit deleted it")
	}
}

func TestFirstDeployRemovesNothing(t *testing.T) {
	cfg := config(t, processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}}))
	if err := os.WriteFile(filepath.Join(cfg.Dir, "old.txt"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	sb := boot(t, cfg)
	waitReady(t, sb)
	if err := deployFiles(t, sb, "rev-1", file("new.txt", "new")); err != nil {
		t.Fatalf("Deploy = %v", err)
	}
	if !exists(t, filepath.Join(sb.dir, "old.txt")) {
		t.Errorf("the first deploy removed old.txt, a file of the image")
	}
}

func TestDeployLeavesDirectoriesInPlace(t *testing.T) {
	cfg := config(t, processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}}))
	if err := os.Mkdir(filepath.Join(cfg.Dir, "assets"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg.Dir, "assets/config.json"), []byte("image"), 0o644); err != nil {
		t.Fatal(err)
	}
	sb := boot(t, cfg)
	waitReady(t, sb)
	if err := deployFiles(t, sb, "rev-1",
		file("assets/old.js", "old"),
		&tar.Header{Name: "kept/", Typeflag: tar.TypeDir, Mode: 0o755},
		file("kept/old.txt", "old"),
		file("gone/x.txt", "x"),
	); err != nil {
		t.Fatalf("first Deploy = %v", err)
	}
	if err := deployFiles(t, sb, "rev-2", &tar.Header{Name: "kept/", Typeflag: tar.TypeDir, Mode: 0o755}); err != nil {
		t.Fatalf("second Deploy = %v", err)
	}
	for _, name := range []string{"assets/old.js", "kept/old.txt", "gone/x.txt"} {
		if exists(t, filepath.Join(sb.dir, name)) {
			t.Errorf("%s survived a deploy whose commit deleted it", name)
		}
	}
	if got := readFile(t, filepath.Join(sb.dir, "assets/config.json")); got != "image" {
		t.Errorf("assets/config.json = %q; want the image's file untouched", got)
	}
	for _, name := range []string{"kept", "gone"} {
		if !exists(t, filepath.Join(sb.dir, name)) {
			t.Errorf("%s/ is gone; a deploy removes files and symlinks, never directories", name)
		}
	}
}

func TestDeployKeepsThePreviousRecordWhenTheUnpackFails(t *testing.T) {
	sb := boot(t, config(t, processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}})))
	waitReady(t, sb)
	if err := deployFiles(t, sb, "rev-1", file("a.txt", "a"), file("b.txt", "b")); err != nil {
		t.Fatalf("first Deploy = %v", err)
	}
	if err := deployFiles(t, sb, "rev-2", file("a.txt", "a2"), file("../evil", "x")); err == nil {
		t.Fatal("Deploy of an escaping entry succeeded")
	}
	if !exists(t, filepath.Join(sb.dir, "b.txt")) {
		t.Errorf("a failed deploy removed b.txt")
	}
	if err := deployFiles(t, sb, "rev-3", file("a.txt", "a3")); err != nil {
		t.Fatalf("third Deploy = %v", err)
	}
	if exists(t, filepath.Join(sb.dir, "b.txt")) {
		t.Errorf("b.txt survived; the failed deploy replaced the record of what rev-1 delivered")
	}
}

func TestDeployKeepsADeliveredSymlinkTheNextArchiveHoldsAsADirectory(t *testing.T) {
	sb := boot(t, config(t, processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}})))
	waitReady(t, sb)
	if err := deployFiles(t, sb, "rev-1", file("real/a.txt", "a"), &tar.Header{Name: "lib", Typeflag: tar.TypeSymlink, Linkname: "real"}); err != nil {
		t.Fatalf("first Deploy = %v", err)
	}
	if err := deployFiles(t, sb, "rev-2", file("real/a.txt", "a"), &tar.Header{Name: "lib/", Typeflag: tar.TypeDir, Mode: 0o755}, file("lib/x.txt", "x")); err != nil {
		t.Fatalf("second Deploy = %v", err)
	}
	if !exists(t, filepath.Join(sb.dir, "lib/x.txt")) {
		t.Errorf("lib/x.txt is unreachable; the deploy removed lib, which its own archive holds as a directory")
	}
	if got := readFile(t, filepath.Join(sb.dir, "real/x.txt")); got != "x" {
		t.Errorf("real/x.txt = %q; want lib, still the symlink to real, to have taken lib/x.txt", got)
	}
}

func TestDeployReportsAFailingDeployCommand(t *testing.T) {
	s := processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}})
	s.Deploy = []string{"sh", "-c", `[ "$SBX_REVISION" = rev-4 ] || { echo nope; exit 4; }`}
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
	if ready, err := sb.client.Ready(context.Background()); err != nil || ready {
		t.Errorf("Ready after a failed deploy = %v, %v; want false", ready, err)
	}
	if err := deployFiles(t, sb, "rev-4", file("b.txt", "b")); err != nil {
		t.Fatalf("Deploy after the failed one = %v", err)
	}
	if exists(t, filepath.Join(sb.dir, "a.txt")) {
		t.Errorf("a.txt survived; the deploy whose command failed was not recorded as delivering it")
	}
}

func TestDeployNeverLetsAReadyCheckFromBeforeItMarkTheNewCodeReady(t *testing.T) {
	gate := t.TempDir()
	s := processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}})
	s.Ready = []string{"sh", "-c", `touch "$GATE/started"; while [ ! -f "$GATE/ready" ]; do sleep 0.05; done; touch "$GATE/passed"`}
	s.Deploy = []string{"sh", "-c", `while [ ! -f "$GATE/deploy" ]; do sleep 0.05; done`}
	cfg := config(t, s)
	cfg.Launch.Env = map[string]string{"GATE": gate}
	sb := boot(t, cfg)
	eventually(t, "the boot ready check to start", func() bool {
		_, err := os.Stat(filepath.Join(gate, "started"))
		return err == nil
	})

	progress := &syncBuffer{}
	deployed := make(chan error, 1)
	go func() {
		deployed <- sb.client.Deploy(context.Background(), "rev-g", bytes.NewReader(archive(t, file("a.txt", "a"))), progress)
	}()
	eventually(t, "the deploy command", func() bool { return strings.Contains(progress.String(), "Running the deploy command") })
	if err := os.WriteFile(filepath.Join(gate, "ready"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the boot ready check to pass", func() bool {
		_, err := os.Stat(filepath.Join(gate, "passed"))
		return err == nil
	})
	for range 10 {
		if ready, err := sb.client.Ready(context.Background()); err != nil || ready {
			t.Fatalf("Ready during the deploy = %v, %v; want false", ready, err)
		}
		time.Sleep(30 * time.Millisecond)
	}
	if err := os.WriteFile(filepath.Join(gate, "deploy"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := <-deployed; err != nil {
		t.Fatalf("Deploy = %v", err)
	}
	waitReady(t, sb)
}

func TestReadyCheckFromBeforeADeployLogsNoFailure(t *testing.T) {
	gate := t.TempDir()
	s := processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}})
	s.Ready = []string{"sh", "-c", `[ -f a.txt ] && exit 0; touch "$GATE/started"; while [ ! -f "$GATE/fail" ]; do sleep 0.05; done; echo stale probe; touch "$GATE/failed"; exit 1`}
	cfg := config(t, s)
	cfg.Launch.Env = map[string]string{"GATE": gate}
	sb := boot(t, cfg)
	eventually(t, "the boot ready check to start", func() bool {
		_, err := os.Stat(filepath.Join(gate, "started"))
		return err == nil
	})
	if err := deployFiles(t, sb, "rev-s", file("a.txt", "a")); err != nil {
		t.Fatalf("Deploy = %v", err)
	}
	if err := os.WriteFile(filepath.Join(gate, "fail"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the boot ready check to fail", func() bool {
		_, err := os.Stat(filepath.Join(gate, "failed"))
		return err == nil
	})
	time.Sleep(200 * time.Millisecond)
	if strings.Contains(sb.log.String(), "stale probe") {
		t.Errorf("the superseded check logged its failure:\n%s", sb.log.String())
	}
}

func TestReadyCheckOutlivesADeployWhoseClientLeft(t *testing.T) {
	gate := t.TempDir()
	up := filepath.Join(gate, "up")
	if err := os.WriteFile(up, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	s := processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}})
	s.Ready = []string{"test", "-f", up}
	sb := boot(t, config(t, s))
	waitReady(t, sb)
	if err := os.Remove(up); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	progress := &syncBuffer{}
	deployed := make(chan error, 1)
	go func() {
		deployed <- sb.client.Deploy(ctx, "rev-l", bytes.NewReader(archive(t, file("a.txt", "a"))), progress)
	}()
	eventually(t, "the ready wait", func() bool { return strings.Contains(progress.String(), "Waiting for the ready check") })
	cancel()
	<-deployed
	time.Sleep(200 * time.Millisecond)
	if err := os.WriteFile(up, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	waitReady(t, sb)
}

func TestDeployKeepsTheArchivesModificationTimes(t *testing.T) {
	sb := boot(t, config(t, processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}})))
	waitReady(t, sb)
	stamp := time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)
	h := file("lib/main.c", "int main;")
	h.ModTime = stamp
	if err := sb.client.Deploy(context.Background(), "rev-m", bytes.NewReader(archive(t, h)), io.Discard); err != nil {
		t.Fatalf("Deploy = %v", err)
	}
	info, err := os.Stat(filepath.Join(sb.dir, "lib/main.c"))
	if err != nil || !info.ModTime().Equal(stamp) {
		t.Fatalf("lib/main.c mtime = %v, %v; want %v", info, err, stamp)
	}
}

func TestDeployRestartKillsAServicesChildren(t *testing.T) {
	cfg := config(t, processSpec(map[string]spec.Service{"web": {Command: []string{"sh", "-c", orphanScript}}}))
	sb := boot(t, cfg)
	waitReady(t, sb)
	pid := childPID(t, cfg.Dir)
	if err := sb.client.Deploy(context.Background(), "rev-k", bytes.NewReader(archive(t, file("a.txt", "a"))), io.Discard); err != nil {
		t.Fatalf("Deploy = %v", err)
	}
	eventually(t, "the old child to die", func() bool { return !alive(pid) })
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

func TestDeployAcceptsTheNextDeployOnceOneHasAnswered(t *testing.T) {
	sb := boot(t, config(t, processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}})))
	for range 50 {
		err := sb.client.Deploy(context.Background(), "rev", bytes.NewReader(archive(t, &tar.Header{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"})), io.Discard)
		var agentErr *agent.Error
		if !errors.As(err, &agentErr) || agentErr.Status == http.StatusConflict {
			t.Fatalf("Deploy right after another answered = %v; want the agent's error, not a 409", err)
		}
	}
}

func TestDeployRefusesUnsafeArchiveEntries(t *testing.T) {
	cases := map[string]*tar.Header{
		"absolute path":    file("/etc/evil", "x"),
		"parent path":      file("../evil", "x"),
		"absolute symlink": {Name: "link", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"},
		"escaping symlink": {Name: "lib/link", Typeflag: tar.TypeSymlink, Linkname: "../../etc"},
		"device":           {Name: "tty", Typeflag: tar.TypeChar, Devmajor: 5},
	}
	s := processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}})
	cfg := config(t, s)
	sb := boot(t, cfg)
	waitReady(t, sb)
	for name, entry := range cases {
		t.Run(name, func(t *testing.T) {
			err := sb.client.Deploy(context.Background(), "rev", bytes.NewReader(archive(t, entry)), io.Discard)
			var agentErr *agent.Error
			if !errors.As(err, &agentErr) || agentErr.Status != 0 {
				t.Fatalf("Deploy = %v; want the agent's error", err)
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

	err := filepath.WalkDir(cfg.Dir, func(path string, d fs.DirEntry, err error) error {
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
	if strings.Contains(sb.log.String(), secret) {
		t.Errorf("the agent's log holds the secret:\n%s", sb.log.String())
	}
	for _, call := range sb.docker.read(t, "calls") {
		if strings.Contains(call, secret) {
			t.Errorf("docker argv holds the secret: %s", call)
		}
	}
}

func TestDeployKeepsAFileItDeliversThroughAnotherSpelling(t *testing.T) {
	cfg := config(t, processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}}))
	if err := os.Mkdir(filepath.Join(cfg.Dir, "real"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real", filepath.Join(cfg.Dir, "lib")); err != nil {
		t.Fatal(err)
	}
	sb := boot(t, cfg)
	waitReady(t, sb)
	if err := deployFiles(t, sb, "rev-1", file("lib/x.txt", "x1")); err != nil {
		t.Fatalf("first Deploy = %v", err)
	}
	if err := deployFiles(t, sb, "rev-2", file("real/x.txt", "x2")); err != nil {
		t.Fatalf("second Deploy = %v", err)
	}
	if !exists(t, filepath.Join(sb.dir, "real/x.txt")) {
		t.Errorf("real/x.txt is gone; removing lib/x.txt reached the file this deploy delivered")
	}
}

func TestDeployRemovesAFileWhoseNameIsNotUTF8(t *testing.T) {
	if runtime.GOOS == "darwin" {
		t.Skip("APFS refuses a filename that is not UTF-8")
	}
	sb := boot(t, config(t, processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}})))
	waitReady(t, sb)
	name := "caf\xe9.txt"
	if err := deployFiles(t, sb, "rev-1", file(name, "x")); err != nil {
		t.Fatalf("first Deploy = %v", err)
	}
	if err := deployFiles(t, sb, "rev-2", file("a.txt", "a")); err != nil {
		t.Fatalf("second Deploy = %v", err)
	}
	if exists(t, filepath.Join(sb.dir, name)) {
		t.Errorf("%q survived a deploy whose commit deleted it", name)
	}
	if err := deployFiles(t, sb, "rev-3", file(filepath.Join(name, "sub", "x.txt"), "x")); err != nil {
		t.Fatalf("third Deploy = %v", err)
	}
	if err := deployFiles(t, sb, "rev-4", file(name, "now a file")); err != nil {
		t.Fatalf("fourth Deploy, replacing a directory whose name is not UTF-8 = %v", err)
	}
	if got := readFile(t, filepath.Join(sb.dir, name)); got != "now a file" {
		t.Errorf("%q = %q; want the file the commit holds", name, got)
	}
}

func TestDeployReplacesADeliveredDirectoryWithAFileAndBack(t *testing.T) {
	sb := boot(t, config(t, processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}})))
	waitReady(t, sb)
	if err := deployFiles(t, sb, "rev-1", file("pkg/a/x.txt", "x"), file("pkg/y.txt", "y"), file("note", "note")); err != nil {
		t.Fatalf("first Deploy = %v", err)
	}
	if err := deployFiles(t, sb, "rev-2", file("pkg", "now a file"), &tar.Header{Name: "note/", Typeflag: tar.TypeDir, Mode: 0o755}, file("note/n.txt", "n")); err != nil {
		t.Fatalf("second Deploy = %v", err)
	}
	if got := readFile(t, filepath.Join(sb.dir, "pkg")); got != "now a file" {
		t.Errorf("pkg = %q; want the file the commit holds", got)
	}
	if got := readFile(t, filepath.Join(sb.dir, "note/n.txt")); got != "n" {
		t.Errorf("note/n.txt = %q; want the file under the directory that replaced note", got)
	}
	if err := deployFiles(t, sb, "rev-3", file("pkg/z.txt", "z"), file("note", "note again")); err != nil {
		t.Fatalf("third Deploy = %v", err)
	}
	if got := readFile(t, filepath.Join(sb.dir, "pkg/z.txt")); got != "z" {
		t.Errorf("pkg/z.txt = %q; want the file under the directory that replaced pkg", got)
	}
	if got := readFile(t, filepath.Join(sb.dir, "note")); got != "note again" {
		t.Errorf("note = %q; want the file that replaced the directory", got)
	}
}

func TestDeployNamesTheFileAndActionWhenADirectoryHoldsWhatNoDeployDelivered(t *testing.T) {
	cfg := config(t, processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}}))
	if err := os.Mkdir(filepath.Join(cfg.Dir, "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg.Dir, "data/image.txt"), []byte("image"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfg.Dir, "plain"), []byte("image"), 0o644); err != nil {
		t.Fatal(err)
	}
	sb := boot(t, cfg)
	waitReady(t, sb)
	err := deployFiles(t, sb, "rev-1", file("data", "file"))
	if err == nil || !strings.Contains(err.Error(), `could not replace "data"`) {
		t.Errorf("Deploy over a directory holding image files = %v; want an error naming data and the replace", err)
	}
	err = deployFiles(t, sb, "rev-2", file("plain/x.txt", "x"))
	if err == nil || !strings.Contains(err.Error(), `needs "plain" to be a directory`) {
		t.Errorf("Deploy under an image file = %v; want an error naming plain and the directory it needs", err)
	}
	for _, name := range []string{"data/image.txt", "plain"} {
		if got := readFile(t, filepath.Join(sb.dir, name)); got != "image" {
			t.Errorf("%s = %q; want the image's file untouched", name, got)
		}
	}
}

func TestDeployDoesNotRetryAStaleRemovalThatFailed(t *testing.T) {
	sb := boot(t, config(t, processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}})))
	waitReady(t, sb)
	if err := deployFiles(t, sb, "rev-1", file("locked/a.txt", "a"), file("old.txt", "o"), file("keep.txt", "k")); err != nil {
		t.Fatalf("first Deploy = %v", err)
	}
	locked := filepath.Join(sb.dir, "locked")
	if err := os.Chmod(locked, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(locked, 0o755) })
	if os.Geteuid() == 0 {
		t.Skip("root removes files from a read-only directory")
	}
	err := deployFiles(t, sb, "rev-2", file("keep.txt", "k2"))
	if err == nil || !strings.Contains(err.Error(), `could not remove "locked/a.txt"`) {
		t.Fatalf("second Deploy = %v; want an error naming locked/a.txt and the removal", err)
	}
	if exists(t, filepath.Join(sb.dir, "old.txt")) {
		t.Errorf("old.txt survived; one failed removal stopped the others")
	}
	if err := os.Chmod(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := deployFiles(t, sb, "rev-3", file("keep.txt", "k3")); err != nil {
		t.Errorf("third Deploy = %v", err)
	}
	if !exists(t, filepath.Join(sb.dir, "locked/a.txt")) {
		t.Errorf("locked/a.txt is gone; the third deploy retried the removal the second one failed")
	}
}

func TestDeployKeepsASymlinkNoDeployDeliveredInADirectoryItReplaces(t *testing.T) {
	cfg := config(t, processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}}))
	if err := os.MkdirAll(filepath.Join(cfg.Dir, "pkg"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(cfg.Dir, "real"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../real", filepath.Join(cfg.Dir, "pkg/link")); err != nil {
		t.Fatal(err)
	}
	sb := boot(t, cfg)
	waitReady(t, sb)
	if err := deployFiles(t, sb, "rev-1", file("pkg/link/old.txt", "o")); err != nil {
		t.Fatalf("first Deploy = %v", err)
	}
	err := deployFiles(t, sb, "rev-2", file("pkg", "now a file"))
	if err == nil || !strings.Contains(err.Error(), `could not replace "pkg"`) || !strings.Contains(err.Error(), "pkg/link") {
		t.Errorf("Deploy over a directory holding the image's symlink = %v; want an error naming pkg and pkg/link", err)
	}
	if _, err := os.Readlink(filepath.Join(sb.dir, "pkg/link")); err != nil {
		t.Errorf("pkg/link, the image's symlink, is gone: %v", err)
	}
}

func TestDeployReplacesADirectoryWithAFileThroughAnInProjectSymlink(t *testing.T) {
	cfg := config(t, processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}}))
	if err := os.Mkdir(filepath.Join(cfg.Dir, "real"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("real", filepath.Join(cfg.Dir, "lib")); err != nil {
		t.Fatal(err)
	}
	sb := boot(t, cfg)
	waitReady(t, sb)
	if err := deployFiles(t, sb, "rev-1", file("lib/cache/x", "x")); err != nil {
		t.Fatalf("first Deploy = %v", err)
	}
	if err := deployFiles(t, sb, "rev-2", file("real/cache", "now a file")); err != nil {
		t.Fatalf("second Deploy = %v", err)
	}
	if got := readFile(t, filepath.Join(sb.dir, "real/cache")); got != "now a file" {
		t.Errorf("real/cache = %q; want the file the commit holds", got)
	}
}

func TestDeployReplacesADeliveredDanglingSymlinkWithADirectory(t *testing.T) {
	sb := boot(t, config(t, processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}})))
	waitReady(t, sb)
	if err := deployFiles(t, sb, "rev-1", &tar.Header{Name: "assets", Typeflag: tar.TypeSymlink, Linkname: "absent"}); err != nil {
		t.Fatalf("first Deploy = %v", err)
	}
	if err := deployFiles(t, sb, "rev-2", file("assets/index.html", "i")); err != nil {
		t.Fatalf("second Deploy = %v", err)
	}
	if got := readFile(t, filepath.Join(sb.dir, "assets/index.html")); got != "i" {
		t.Errorf("assets/index.html = %q; want the file under the directory that replaced the symlink", got)
	}
}

func TestDeployReportsTheNestedDirectoryThatBlocksAReplacement(t *testing.T) {
	sb := boot(t, config(t, processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}})))
	waitReady(t, sb)
	if err := deployFiles(t, sb, "rev-1", file("pkg/a/b/x", "x")); err != nil {
		t.Fatalf("first Deploy = %v", err)
	}
	if err := os.Chmod(filepath.Join(sb.dir, "pkg/a"), 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(filepath.Join(sb.dir, "pkg/a"), 0o755) })
	if os.Geteuid() == 0 {
		t.Skip("root removes directories from a read-only directory")
	}
	err := deployFiles(t, sb, "rev-2", file("pkg", "now a file"))
	if err == nil || !strings.Contains(err.Error(), `could not remove "pkg/a/b"`) {
		t.Errorf("Deploy = %v; want an error naming the nested pkg/a/b it could not remove", err)
	}
}

func TestDeployTouchesNothingWhenTheArchiveIsTruncated(t *testing.T) {
	sb := boot(t, config(t, processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}})))
	waitReady(t, sb)
	if err := deployFiles(t, sb, "rev-1", file("a.txt", "a"), file("b.txt", "b")); err != nil {
		t.Fatalf("first Deploy = %v", err)
	}
	body := archive(t, file("a.txt", "a2"), file("c.txt", strings.Repeat("c", 4096)))
	err := sb.client.Deploy(context.Background(), "rev-2", bytes.NewReader(body[:len(body)-20]), io.Discard)
	if err == nil || !strings.Contains(err.Error(), "not a gzip tar") {
		t.Fatalf("Deploy of a truncated archive = %v; want the agent's error", err)
	}
	if got := readFile(t, filepath.Join(sb.dir, "a.txt")); got != "a" {
		t.Errorf("a.txt = %q; want the truncated archive to have written nothing", got)
	}
	if !exists(t, filepath.Join(sb.dir, "b.txt")) {
		t.Errorf("b.txt is gone; the truncated archive removed what rev-1 delivered")
	}
}

func TestDeployKeepsAServiceFileUnderASymlinkTheCommitReplaces(t *testing.T) {
	sb := boot(t, config(t, processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}})))
	waitReady(t, sb)
	if err := deployFiles(t, sb, "rev-1", file("d/f", "delivered")); err != nil {
		t.Fatalf("first Deploy = %v", err)
	}
	if err := os.RemoveAll(filepath.Join(sb.dir, "d")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(sb.dir, "svc"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sb.dir, "svc/f"), []byte("service"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("svc", filepath.Join(sb.dir, "d")); err != nil {
		t.Fatal(err)
	}
	if err := deployFiles(t, sb, "rev-2", file("d", "now a file")); err != nil {
		t.Fatalf("second Deploy = %v", err)
	}
	if got := readFile(t, filepath.Join(sb.dir, "svc/f")); got != "service" {
		t.Errorf("svc/f = %q; want the service's file untouched", got)
	}
	if got := readFile(t, filepath.Join(sb.dir, "d")); got != "now a file" {
		t.Errorf("d = %q; want the file that replaced the symlink", got)
	}
}

func TestDeployThatFailsKeepsTheFilesItsCommitDropped(t *testing.T) {
	cfg := config(t, processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}}))
	if err := os.WriteFile(filepath.Join(cfg.Dir, "plain"), []byte("image"), 0o644); err != nil {
		t.Fatal(err)
	}
	sb := boot(t, cfg)
	waitReady(t, sb)
	if err := deployFiles(t, sb, "rev-1", file("old.txt", "o")); err != nil {
		t.Fatalf("first Deploy = %v", err)
	}
	if err := deployFiles(t, sb, "rev-2", file("plain/x.txt", "x")); err == nil {
		t.Fatal("Deploy under an image file succeeded")
	}
	if !exists(t, filepath.Join(sb.dir, "old.txt")) {
		t.Errorf("old.txt is gone; a deploy that failed removed what the running revision delivered")
	}
}

func TestDeployRecordsAFileThatFollowsADirectoryEntryOfTheSameName(t *testing.T) {
	sb := boot(t, config(t, processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}})))
	waitReady(t, sb)
	if err := deployFiles(t, sb, "rev-1", &tar.Header{Name: "x/", Typeflag: tar.TypeDir, Mode: 0o755}, file("x", "file")); err != nil {
		t.Fatalf("first Deploy = %v", err)
	}
	if err := deployFiles(t, sb, "rev-2", file("a.txt", "a")); err != nil {
		t.Fatalf("second Deploy = %v", err)
	}
	if exists(t, filepath.Join(sb.dir, "x")) {
		t.Errorf("x survived a deploy whose commit deleted it")
	}
}

func TestDeployRefusesAnArchiveMissingItsGzipTrailer(t *testing.T) {
	sb := boot(t, config(t, processSpec(map[string]spec.Service{"web": {Command: []string{"sleep", "60"}}})))
	waitReady(t, sb)
	body := archive(t, file("a.txt", "a"))
	err := sb.client.Deploy(context.Background(), "rev", bytes.NewReader(body[:len(body)-8]), io.Discard)
	if err == nil || !strings.Contains(err.Error(), "not a gzip tar") {
		t.Fatalf("Deploy without the gzip trailer = %v; want the agent's error", err)
	}
	if exists(t, filepath.Join(sb.dir, "a.txt")) {
		t.Errorf("a.txt was written from an archive missing its trailer")
	}
}
