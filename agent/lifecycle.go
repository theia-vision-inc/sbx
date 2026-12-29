package agent

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"
)

// ErrDelivered is Deliver's refusal of a launch config when the agent already has one.
var ErrDelivered = errors.New("the agent already has its launch config")

// Deliver gives an agent started prepared its launch config, restarting every service with it and re-running ready.
func (a *Agent) Deliver(launch Launch) error {
	if err := checkSecrets(a.cfg.Spec.Secrets, launch.Secrets); err != nil {
		return err
	}
	a.mu.Lock()
	if a.launch != nil {
		a.mu.Unlock()
		return ErrDelivered
	}
	a.launch = &launch
	a.ready = false
	a.gen++
	gen := a.gen
	a.mu.Unlock()
	a.cfg.Log.Info("Launch config delivered", "id", launch.ID)
	a.run(func() {
		select {
		case <-a.booted:
		case <-a.ctx.Done():
			return
		}
		var restarts sync.WaitGroup
		for _, p := range a.processes {
			restarts.Go(func() { restartNow(a.ctx, p.restart) })
		}
		for _, c := range a.containers {
			restarts.Go(func() { restartNow(a.ctx, c.restart) })
		}
		restarts.Wait()
		a.checkReady(gen)
	})
	return nil
}

// boot waits for the pulled images to load, seeds the sandbox when it needs it, then runs the first ready check unless either failed.
func (a *Agent) boot(loaded <-chan bool) {
	seeded := <-loaded && a.seed()
	close(a.booted)
	if seeded {
		a.checkReady(0)
	}
}

func (a *Agent) seed() bool {
	if len(a.cfg.Spec.Seed) > 0 {
		marker := filepath.Join(a.cfg.State, "seeded")
		if _, err := os.Stat(marker); err == nil {
			a.cfg.Log.Info("Seed already ran", "marker", marker)
		} else {
			if !errors.Is(err, fs.ErrNotExist) {
				a.cfg.Log.Warn("Seed marker unreadable; seeding", "marker", marker, "error", err)
			}
			if !a.runSeed(marker) {
				return false
			}
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.seeded = true
	return true
}

func (a *Agent) loadFailed(archive string, err error) {
	reason := err.Error()
	for i, ref := range a.cfg.Spec.Image.Pull {
		if archive == fmt.Sprintf("%d.tar", i) {
			reason = ref + ": " + reason
			break
		}
	}
	a.mu.Lock()
	a.loadError = reason
	a.mu.Unlock()
	a.cfg.Log.Error("Image load failed", "error", reason)
}

func (a *Agent) seedFailed(reason string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.seedError = reason
}

func (a *Agent) runSeed(marker string) bool {
	started := time.Now()
	cmd := command(a.ctx, a.cfg.Dir, a.cfg.Spec.Seed, append(os.Environ(), environ(Launch{}, nil, nil)...))
	output := &tailWriter{}
	cmd.Stdout, cmd.Stderr = output, output
	if err := cmd.Start(); err != nil {
		a.cfg.Log.Error("Seed failed to start", "program", a.cfg.Spec.Seed[0], "error", err)
		a.seedFailed(fmt.Sprintf("Seed failed to start: %v", err))
		return false
	}
	if err := wait(cmd); err != nil {
		if a.ctx.Err() == nil {
			a.cfg.Log.Error("Seed failed", "exit_code", exitCode(cmd), "output", output.tail())
		}
		reason := fmt.Sprintf("Seed exited with code %d: %s", exitCode(cmd), output.lastLine())
		if !errors.As(err, new(*exec.ExitError)) {
			reason = fmt.Sprintf("Seed failed: %v", err)
		}
		a.seedFailed(reason)
		return false
	}
	a.cfg.Log.Info("Seed finished", "elapsed", time.Since(started))
	err := os.MkdirAll(a.cfg.State, 0o755)
	if err == nil {
		err = os.WriteFile(marker, nil, 0o644)
	}
	if err != nil {
		a.cfg.Log.Warn("Seed marker not written; a cold boot of this disk seeds again", "marker", marker, "error", err)
	}
	return true
}
