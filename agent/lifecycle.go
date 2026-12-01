package agent

import (
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"time"
)

// ErrDelivered is Deliver's refusal of a launch config when the agent already has one.
var ErrDelivered = errors.New("the agent already has its launch config")

// Deliver gives an agent started with Prepare its launch config, restarting every service with it and re-running ready.
func (a *Agent) Deliver(launch Launch) error {
	if err := checkSecrets(a.cfg.Spec.Secrets, launch.Secrets); err != nil {
		return err
	}
	a.mu.Lock()
	if a.launched {
		a.mu.Unlock()
		return ErrDelivered
	}
	a.launch, a.launched = launch, true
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
		for _, name := range slices.Sorted(maps.Keys(a.processes)) {
			restartNow(a.ctx, a.processes[name].restart)
		}
		for _, name := range slices.Sorted(maps.Keys(a.containers)) {
			restartNow(a.ctx, a.containers[name].restart)
		}
		a.checkReady(gen)
	})
	return nil
}

// boot seeds the sandbox when it needs it, then runs the first ready check unless the seed failed.
func (a *Agent) boot() {
	seeded := a.seed()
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

func (a *Agent) runSeed(marker string) bool {
	started := time.Now()
	cmd := command(a.ctx, a.cfg.Dir, a.cfg.Spec.Seed, a.commandEnv(nil))
	output := &tailWriter{}
	cmd.Stdout, cmd.Stderr = output, output
	if err := cmd.Start(); err != nil {
		a.cfg.Log.Error("Seed failed to start", "program", a.cfg.Spec.Seed[0], "error", err)
		return false
	}
	if err := wait(cmd); err != nil {
		if a.ctx.Err() == nil {
			a.cfg.Log.Error("Seed failed", "exit_code", exitCode(cmd), "output", output.lastLine())
		}
		return false
	}
	a.cfg.Log.Info("Seed finished", "elapsed", time.Since(started))
	if err := os.MkdirAll(a.cfg.State, 0o755); err != nil {
		a.cfg.Log.Warn("Seed marker not written; a cold boot of this disk seeds again", "marker", marker, "error", err)
	} else if err := os.WriteFile(marker, nil, 0o644); err != nil {
		a.cfg.Log.Warn("Seed marker not written; a cold boot of this disk seeds again", "marker", marker, "error", err)
	}
	return true
}
