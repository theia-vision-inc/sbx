package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestMain runs the test binary as a fake sbx when a rig's wrapper script names a fake script.
func TestMain(m *testing.M) {
	if script := os.Getenv("SBX_ACCEPTANCE_FAKE"); script != "" {
		os.Exit(fakeSbx(script, os.Args[1:]))
	}
	os.Exit(m.Run())
}

// fakeScript is what the fake sbx answers: per-provider capabilities, URLs, delays and failures.
type fakeScript struct {
	State      string                   `json:"state"`
	Registry   string                   `json:"registry"`
	Serve      string                   `json:"serve"`
	DeployFile string                   `json:"deploy_file"`
	Providers  map[string]*fakeProvider `json:"providers"`
}

type fakeProvider struct {
	Capabilities map[string]any    `json:"capabilities"`
	URLs         map[string]string `json:"urls"`
	Image        string            `json:"image"`
	Delay        map[string]string `json:"delay"`
	Fail         map[string]string `json:"fail"`
	SuspendAfter string            `json:"suspend_after"`
	SkipDeploy   bool              `json:"skip_deploy"`
	KeepAfterRm  bool              `json:"keep_after_rm"`
	// Built replaces the architectures publish reports it built, which default to those the registry lacked.
	Built    []string `json:"built"`
	NewState string   `json:"new_state"`
}

type fakeSandbox struct {
	ID       string    `json:"id"`
	Provider string    `json:"provider"`
	Launched time.Time `json:"launched"`
}

func fakeSbx(scriptFile string, args []string) int {
	var sc fakeScript
	if err := readJSON(scriptFile, &sc); err != nil {
		fmt.Fprintln(os.Stderr, "sbx:", err)
		return 1
	}
	fs := flag.NewFlagSet("sbx", flag.ContinueOnError)
	providerName := fs.String("provider", "", "")
	fs.String("pin", "", "")
	specFile := fs.String("spec", "sbx.toml", "")
	if len(args) == 0 || fs.Parse(args[1:]) != nil {
		return 2
	}
	command, rest := args[0], fs.Args()
	p, ok := sc.Providers[*providerName]
	if !ok {
		fmt.Fprintf(os.Stderr, "sbx: provider %q is not one sbx knows\n", *providerName)
		return 1
	}
	var sandboxes []fakeSandbox
	if err := readJSON(sc.State, &sandboxes); err != nil && !os.IsNotExist(err) {
		fmt.Fprintln(os.Stderr, "sbx:", err)
		return 1
	}
	launched := ""
	if command == "new" && p.Fail["new"] == "" {
		launched = fmt.Sprintf("%s%d", *providerName, len(sandboxes)+1)
		sandboxes = append(sandboxes, fakeSandbox{ID: launched, Provider: *providerName, Launched: time.Now()})
		if writeJSON(sc.State, sandboxes) != nil {
			return 1
		}
	}
	if delay := p.Delay[command]; delay != "" {
		d, _ := time.ParseDuration(delay)
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
		defer stop()
		select {
		case <-time.After(d):
		case <-ctx.Done():
			sandboxes = slices.DeleteFunc(sandboxes, func(sb fakeSandbox) bool { return sb.ID == launched })
			if writeJSON(sc.State, sandboxes) != nil {
				return 1
			}
			fmt.Fprintln(os.Stderr, "sbx: interrupted; the half-launched sandbox was terminated")
			return 1
		}
	}
	if msg := p.Fail[command]; msg != "" {
		fmt.Fprintln(os.Stderr, "level=INFO msg=\"some log line\"")
		fmt.Fprintln(os.Stderr, "sbx:", msg)
		return 1
	}
	image := p.Image
	if image == "" {
		image = "key-1"
	}
	archs, _ := p.Capabilities["archs"].([]any)
	var out any
	switch command {
	case "capabilities":
		out = p.Capabilities
	case "publish":
		var registry []string
		if err := readJSON(sc.Registry, &registry); err != nil && !os.IsNotExist(err) {
			return 1
		}
		built := p.Built
		if built == nil {
			built = []string{}
			for _, arch := range archs {
				if a := image + "-" + arch.(string); !slices.Contains(registry, a) {
					built, registry = append(built, arch.(string)), append(registry, a)
				}
			}
		}
		if writeJSON(sc.Registry, registry) != nil {
			return 1
		}
		out = map[string]any{"image": image, "archs": archs, "built": built}
	case "new":
		state := p.NewState
		if state == "" {
			state = "running"
		}
		out = map[string]any{"id": launched, "state": state, "urls": p.URLs}
	case "ls":
		list := []map[string]string{}
		for _, sb := range sandboxes {
			if sb.Provider != *providerName {
				continue
			}
			state := "running"
			if after, err := time.ParseDuration(p.SuspendAfter); err == nil && time.Since(sb.Launched) >= after {
				state = "suspended"
			}
			list = append(list, map[string]string{"id": sb.ID, "state": state})
		}
		out = list
	case "deploy":
		dir := filepath.Dir(*specFile)
		head, err := exec.Command("git", "-C", dir, "rev-parse", "HEAD").Output()
		if err != nil {
			fmt.Fprintln(os.Stderr, "sbx: git rev-parse HEAD:", err)
			return 1
		}
		if !p.SkipDeploy {
			body, err := exec.Command("git", "-C", dir, "show", "HEAD:./"+sc.DeployFile).Output()
			if err != nil {
				fmt.Fprintln(os.Stderr, "sbx: the deploy file is not in the last commit:", err)
				return 1
			}
			served := filepath.Join(sc.Serve, sc.DeployFile)
			if err := os.MkdirAll(filepath.Dir(served), 0o755); err != nil {
				return 1
			}
			if err := os.WriteFile(served, body, 0o644); err != nil {
				return 1
			}
		}
		out = map[string]string{"id": rest[0], "revision": strings.TrimSpace(string(head))}
	case "rm":
		if !p.KeepAfterRm {
			sandboxes = slices.DeleteFunc(sandboxes, func(sb fakeSandbox) bool { return sb.ID == rest[0] })
		}
		out = map[string]string{"id": rest[0]}
	default:
		return 2
	}
	if writeJSON(sc.State, sandboxes) != nil {
		return 1
	}
	line, _ := json.Marshal(out)
	fmt.Println(string(line))
	return 0
}

// writeJSON replaces file through a rename, so a fake killed mid-call never leaves it half written.
func writeJSON(file string, v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(file), ".state-*")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(raw); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), file)
}

func readJSON(file string, v any) error {
	raw, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, v)
}
