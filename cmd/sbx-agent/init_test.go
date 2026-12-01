//go:build linux

package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

const initScriptEnv = "SBX_AGENT_TEST_INIT_SCRIPT"

// TestMain runs supervise in a subprocess made a child subreaper, the closest a test gets to PID 1.
func TestMain(m *testing.M) {
	if script := os.Getenv(initScriptEnv); script != "" {
		if err := unix.Prctl(unix.PR_SET_CHILD_SUBREAPER, 1, 0, 0, 0); err != nil {
			os.Exit(100)
		}
		os.Exit(supervise([]string{"/bin/sh", "-c", script, "sh", os.Getenv("SBX_AGENT_TEST_DIR")}))
	}
	os.Exit(m.Run())
}

func startInit(t *testing.T, script string) (*exec.Cmd, string) {
	t.Helper()
	dir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	cmd.Env = append(os.Environ(), initScriptEnv+"="+script, "SBX_AGENT_TEST_DIR="+dir)
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	return cmd, dir
}

func exitStatus(t *testing.T, cmd *exec.Cmd) int {
	t.Helper()
	err := cmd.Wait()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatal(err)
	}
	return cmd.ProcessState.ExitCode()
}

//----//
// TESTS FOR supervise (sbx-agent as PID 1)
//----//

func TestSuperviseReapsOrphansAndExitsWithTheAgent(t *testing.T) {
	cmd, _ := startInit(t, `(sleep 0.2 & echo $! > "$1/orphan"); sleep 1
pid=$(cat "$1/orphan"); stat=$(ps -o stat= -p "$pid")
[ -z "$stat" ] || { echo "orphan $pid left as $stat" >&2; exit 3; }
exit 5`)
	if code := exitStatus(t, cmd); code != 5 {
		t.Errorf("init exited %d; want the agent's 5 with its orphan reaped", code)
	}
}

func TestSuperviseForwardsTerminationToTheAgent(t *testing.T) {
	cmd, dir := startInit(t, `trap 'exit 7' TERM; touch "$1/up"; while :; do sleep 0.05; done`)
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(filepath.Join(dir, "up")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the agent never started")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if code := exitStatus(t, cmd); code != 7 {
		t.Errorf("init exited %d after SIGTERM; want the agent's 7", code)
	}
}
