//go:build linux

package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

const (
	initScriptEnv = "SBX_AGENT_TEST_INIT_SCRIPT"
	mainArgsEnv   = "SBX_AGENT_TEST_MAIN_ARGS"
)

// TestMain runs supervise in a subprocess made a child subreaper, the closest a test gets to PID 1, or main with given args.
func TestMain(m *testing.M) {
	if args := os.Getenv(mainArgsEnv); args != "" {
		os.Args = append([]string{os.Args[0]}, strings.Split(args, "\n")...)
		main()
		os.Exit(0)
	}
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

//----//
// TESTS FOR main (the signals that stop the agent)
//----//

func TestAgentStopsItsServicesOnEveryForwardedSignal(t *testing.T) {
	for _, sig := range stopSignals {
		t.Run(sig.String(), func(t *testing.T) {
			dir := t.TempDir()
			specFile := write(t, filepath.Join(dir, "sbx.toml"), `name = "demo"
ready = ["true"]

[image]
dockerfile = "Dockerfile"

[services.web]
command = ["sh", "-c", "echo $$ > web.pid; exec sleep 60"]
`)
			launch := write(t, filepath.Join(dir, "launch.json"), `{}`)
			cmd := exec.Command(os.Args[0], "-test.run=^$")
			cmd.Env = append(os.Environ(), mainArgsEnv+"="+strings.Join([]string{"--launch", launch, "--listen", freeAddress(t), specFile}, "\n"))
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			pidFile := filepath.Join(dir, "web.pid")
			deadline := time.Now().Add(10 * time.Second)
			for {
				if body, err := os.ReadFile(pidFile); err == nil && strings.HasSuffix(string(body), "\n") {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("the service never started")
				}
				time.Sleep(20 * time.Millisecond)
			}
			if err := cmd.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			if code := exitStatus(t, cmd); code != 0 {
				t.Errorf("the agent exited %d after %v; want 0, stopped cleanly", code, sig)
			}
			body, err := os.ReadFile(pidFile)
			if err != nil {
				t.Fatal(err)
			}
			pid, err := strconv.Atoi(strings.TrimSpace(string(body)))
			if err != nil {
				t.Fatal(err)
			}
			if err := syscall.Kill(pid, 0); err == nil {
				_ = syscall.Kill(pid, syscall.SIGKILL)
				t.Errorf("the service outlived the agent stopped by %v", sig)
			}
		})
	}
}
