package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/theia-vision-inc/sbx/spec"
)

// Case statuses in the report.
const (
	statusPass          = "pass"
	statusFail          = "fail"
	statusNotApplicable = "not_applicable"
)

// report is what the run prints: whether every provider passed, and each provider's cases and times.
type report struct {
	Pass      bool             `json:"pass"`
	Providers []providerReport `json:"providers"`
}

type providerReport struct {
	Provider     string          `json:"provider"`
	Pass         bool            `json:"pass"`
	Capabilities json.RawMessage `json:"capabilities,omitempty"`
	Image        string          `json:"image,omitempty"`
	CacheHit     bool            `json:"cache_hit"`
	Times        times           `json:"times"`
	Cases        []caseResult    `json:"cases"`
}

// times are in seconds, null where the case did not run or does not apply.
type times struct {
	Build     *float64 `json:"build"`
	ColdStart *float64 `json:"cold_start"`
	Resume    *float64 `json:"resume"`
	Deploy    *float64 `json:"deploy"`
}

type caseResult struct {
	Case   string `json:"case"`
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}

// notApplicable is a case the provider's declared capabilities or the spec rule out, with the reason.
type notApplicable string

func (n notApplicable) Error() string { return string(n) }

// resumePoll is how often the resume probe retries, short so a retry adds little to the resume time.
const resumePoll = 100 * time.Millisecond

// waitDelay is how long an interrupted sbx call has to clean up, as a provider abandoning a launch does, before it is killed.
const waitDelay = time.Minute

// driver runs the cases through the sbx binary in the project directory; the targets apply to memory-snapshot providers.
type driver struct {
	roots        *x509.CertPool
	poll         time.Duration
	settle       time.Duration
	startTarget  time.Duration
	resumeTarget time.Duration
	sbx          string
	project      string
	spec         *spec.Spec
	cfg          *acceptance
	log          *slog.Logger
	stderr       io.Writer
}

// sandbox is what sbx new prints.
type sandbox struct {
	ID    string            `json:"id"`
	State string            `json:"state"`
	URLs  map[string]string `json:"urls"`
}

// published is the image key the run's first publish printed and the architectures published under it so far.
type published struct {
	key   string
	by    string
	archs map[string]string
}

// capabilities is what the run branches on from sbx capabilities.
type capabilities struct {
	AutoResume     bool `json:"auto_resume"`
	MemorySnapshot bool `json:"memory_snapshot"`
}

func (d *driver) run(ctx context.Context, providers []string) report {
	rep := report{Pass: true, Providers: []providerReport{}}
	seen := &published{archs: map[string]string{}}
	for _, name := range providers {
		p := d.provider(ctx, name, seen)
		rep.Pass = rep.Pass && p.Pass
		rep.Providers = append(rep.Providers, p)
	}
	return rep
}

func (d *driver) provider(ctx context.Context, name string, seen *published) providerReport {
	r := &providerReport{Provider: name, Pass: true}
	record := func(c string, err error) bool {
		result := caseResult{Case: c, Status: statusPass}
		var na notApplicable
		switch {
		case errors.As(err, &na):
			result.Status, result.Reason = statusNotApplicable, na.Error()
		case err != nil:
			result.Status, result.Reason = statusFail, err.Error()
			r.Pass = false
		}
		d.log.Info("Case finished", "provider", name, "case", c, "status", result.Status, "reason", result.Reason)
		r.Cases = append(r.Cases, result)
		return result.Status != statusFail
	}

	caps, err := d.capabilities(ctx, name, r)
	if !record("capabilities", err) || !record("publish", d.publish(ctx, name, r, seen)) {
		return *r
	}
	sb, err := d.launch(ctx, name, caps, r)
	record("ready", err)
	if sb == nil {
		return *r
	}
	if sb.State == "running" {
		record("https", d.https(ctx, sb))
		record("devices", d.devices(ctx, sb))
		record("deploy", d.deploy(ctx, name, sb, r))
		if caps.AutoResume {
			record("resume", d.resume(ctx, name, caps, sb, r))
		} else {
			record("resume", notApplicable("the provider declares auto_resume false: a suspended sandbox does not resume on its next connection"))
		}
	}
	record("rm", d.remove(context.WithoutCancel(ctx), name, sb.ID))
	return *r
}

// capabilities records the provider's declared capabilities and returns those the run branches on.
func (d *driver) capabilities(ctx context.Context, name string, r *providerReport) (capabilities, error) {
	var caps capabilities
	if _, err := d.call(ctx, &r.Capabilities, "capabilities", "--provider", name); err != nil {
		return caps, err
	}
	err := json.Unmarshal(r.Capabilities, &caps)
	return caps, err
}

// publish times sbx publish and checks the key is the one every earlier provider published and that it built only architectures the provider runs and no earlier provider published.
func (d *driver) publish(ctx context.Context, name string, r *providerReport, seen *published) error {
	var out struct {
		Image string   `json:"image"`
		Archs []string `json:"archs"`
		Built []string `json:"built"`
	}
	elapsed, err := d.call(ctx, &out, "publish", "--provider", name, "--pin", d.cfg.pin)
	if err != nil {
		return err
	}
	r.Times.Build, r.Image = seconds(elapsed), out.Image
	if seen.key == "" {
		seen.key, seen.by = out.Image, name
	}
	if out.Image != seen.key {
		return fmt.Errorf("sbx publish built image key %s, but %s published %s from the same project: the project changed during the run", out.Image, seen.by, seen.key)
	}
	r.CacheHit = len(out.Built) == 0
	for _, arch := range out.Built {
		if !slices.Contains(out.Archs, arch) {
			return fmt.Errorf("sbx publish built %s, which %s does not run", arch, name)
		}
		if by, ok := seen.archs[arch]; ok {
			return fmt.Errorf("sbx publish rebuilt %s, which %s published earlier in the run under the same key", arch, by)
		}
	}
	for _, arch := range out.Archs {
		if _, ok := seen.archs[arch]; !ok {
			seen.archs[arch] = name
		}
	}
	return nil
}

// launch times sbx new, which returns once the sandbox is ready, holding a memory-snapshot provider to the start target; it returns the sandbox whenever one was launched.
func (d *driver) launch(ctx context.Context, name string, caps capabilities, r *providerReport) (*sandbox, error) {
	var sb sandbox
	elapsed, err := d.call(ctx, &sb, "new", "--provider", name, "--pin", d.cfg.pin)
	if err != nil {
		return nil, err
	}
	if sb.ID == "" {
		return nil, errors.New("sbx new printed no sandbox id")
	}
	r.Times.ColdStart = seconds(elapsed)
	switch {
	case sb.State != "running":
		return &sb, fmt.Errorf("sbx new returned sandbox %s in state %q, not running", sb.ID, sb.State)
	case caps.MemorySnapshot && elapsed > d.startTarget:
		return &sb, fmt.Errorf("sbx new took %s, past the %s cold start target of a memory-snapshot provider", elapsed.Round(time.Millisecond), d.startTarget)
	}
	return &sb, nil
}

// https checks that every https URL answers over TLS verified against the system trust store.
func (d *driver) https(ctx context.Context, sb *sandbox) error {
	names := ports(sb, "https://")
	if len(names) == 0 {
		return notApplicable("the spec declares no https port")
	}
	var failures []string
	for _, port := range names {
		if err := d.until(ctx, d.poll, func(ctx context.Context) error {
			_, err := d.fetch(ctx, sb.URLs[port])
			return err
		}); err != nil {
			failures = append(failures, port+": "+err.Error())
		}
	}
	return joined(failures)
}

// devices checks that a TLS handshake to every tls URL, with the port's device credentials, reaches the guest.
func (d *driver) devices(ctx context.Context, sb *sandbox) error {
	names := ports(sb, "tls://")
	if len(names) == 0 {
		return notApplicable("the spec declares no tls port")
	}
	var failures []string
	for _, port := range names {
		if err := d.until(ctx, d.poll, func(ctx context.Context) error { return d.handshake(ctx, port, sb.URLs[port]) }); err != nil {
			failures = append(failures, port+": "+err.Error())
		}
	}
	return joined(failures)
}

// deploy commits a fresh marker to deploy.file, deploys that commit and times it until deploy.port serves the marker at deploy.path.
func (d *driver) deploy(ctx context.Context, name string, sb *sandbox, r *providerReport) error {
	base, ok := sb.URLs[d.cfg.deployPort]
	if !ok {
		return fmt.Errorf("sbx new printed no URL for deploy.port %s", d.cfg.deployPort)
	}
	raw := make([]byte, 16)
	if _, err := rand.Read(raw); err != nil {
		return err
	}
	marker := hex.EncodeToString(raw)
	dir, revision, cleanup, err := d.commit(ctx, marker)
	defer cleanup()
	if err != nil {
		return err
	}
	start := time.Now()
	var out struct {
		Revision string `json:"revision"`
	}
	if _, err := d.call(ctx, &out, "deploy", "--provider", name, "--spec", filepath.Join(dir, "sbx.toml"), sb.ID); err != nil {
		return err
	}
	if out.Revision != revision {
		return fmt.Errorf("sbx deploy sent revision %s, not the new commit %s", out.Revision, revision)
	}
	target := strings.TrimSuffix(base, "/") + d.cfg.deployPath
	if err := d.until(ctx, d.poll, func(ctx context.Context) error {
		body, err := d.fetch(ctx, target)
		if err == nil && !strings.Contains(body, marker) {
			err = fmt.Errorf("%s does not serve the new commit's %s", target, d.cfg.deployFile)
		}
		return err
	}); err != nil {
		return err
	}
	r.Times.Deploy = seconds(time.Since(start))
	return nil
}

// commit checks HEAD out in a temporary worktree and commits marker to deploy.file there, leaving the project's own checkout untouched.
func (d *driver) commit(ctx context.Context, marker string) (dir, revision string, cleanup func(), err error) {
	cleanup = func() {}
	prefix, err := git(ctx, d.project, "rev-parse", "--show-prefix")
	if err != nil {
		return "", "", cleanup, err
	}
	tmp, err := os.MkdirTemp("", "sbx-acceptance-")
	if err != nil {
		return "", "", cleanup, err
	}
	tree := filepath.Join(tmp, "tree")
	cleanup = func() {
		if _, err := git(context.WithoutCancel(ctx), d.project, "worktree", "remove", "--force", "--force", tree); err != nil {
			d.log.Warn("The deploy commit's worktree was not removed", "path", tree, "error", err)
		}
		_ = os.RemoveAll(tmp)
	}
	if _, err := git(ctx, d.project, "worktree", "add", "--quiet", "--detach", tree, "HEAD"); err != nil {
		return "", "", cleanup, err
	}
	dir = filepath.Join(tree, prefix)
	file := filepath.Join(dir, d.cfg.deployFile)
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return "", "", cleanup, err
	}
	if err := os.WriteFile(file, []byte(marker+"\n"), 0o644); err != nil {
		return "", "", cleanup, err
	}
	if _, err := git(ctx, dir, "add", "--force", "--", d.cfg.deployFile); err != nil {
		return "", "", cleanup, err
	}
	if _, err := git(ctx, dir, "-c", "user.name=sbx-acceptance", "-c", "user.email=sbx-acceptance@localhost", "-c", "commit.gpgsign=false",
		"commit", "--quiet", "--no-verify", "-m", "sbx acceptance deploy "+marker); err != nil {
		return "", "", cleanup, err
	}
	revision, err = git(ctx, dir, "rev-parse", "HEAD")
	return dir, revision, cleanup, err
}

// resume waits past policy.idle until sbx ls reports the sandbox suspended, then times the first request until it answers, holding a memory-snapshot provider to the resume target.
func (d *driver) resume(ctx context.Context, name string, caps capabilities, sb *sandbox, r *providerReport) error {
	idle := d.spec.Policy.Idle
	if idle <= 0 {
		return errors.New("the spec sets no policy.idle, so the run cannot tell when the sandbox suspends")
	}
	probe := func(ctx context.Context) error {
		if names := ports(sb, "https://"); len(names) > 0 {
			_, err := d.fetch(ctx, sb.URLs[names[0]])
			return err
		}
		if names := ports(sb, "tls://"); len(names) > 0 {
			return d.handshake(ctx, names[0], sb.URLs[names[0]])
		}
		return errors.New("the spec declares no port to reach the sandbox on")
	}
	d.log.Info("Leaving the sandbox idle past policy.idle", "provider", name, "id", sb.ID, "idle", idle)
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(idle):
	}
	if err := d.until(ctx, d.poll, func(ctx context.Context) error {
		state, err := d.state(ctx, name, sb.ID)
		if err == nil && state != "suspended" {
			err = fmt.Errorf("sbx ls reports %s in state %q, not suspended, after policy.idle %s", sb.ID, state, idle)
		}
		return err
	}); err != nil {
		return err
	}
	start := time.Now()
	if err := d.until(ctx, resumePoll, probe); err != nil {
		return err
	}
	elapsed := time.Since(start)
	r.Times.Resume = seconds(elapsed)
	if caps.MemorySnapshot && elapsed > d.resumeTarget {
		return fmt.Errorf("the first request answered after %s, past the %s resume target of a memory-snapshot provider", elapsed.Round(time.Millisecond), d.resumeTarget)
	}
	return nil
}

// remove runs sbx rm, then waits until sbx ls no longer lists the sandbox.
func (d *driver) remove(ctx context.Context, name, id string) error {
	if _, err := d.call(ctx, nil, "rm", "--provider", name, id); err != nil {
		return err
	}
	return d.until(ctx, d.poll, func(ctx context.Context) error {
		state, err := d.state(ctx, name, id)
		if err == nil && state != "" {
			err = fmt.Errorf("sbx ls still lists %s, in state %q, after sbx rm", id, state)
		}
		return err
	})
}

// state is the sandbox's state as sbx ls reports it, empty when ls does not list it.
func (d *driver) state(ctx context.Context, name, id string) (string, error) {
	var list []sandbox
	if _, err := d.call(ctx, &list, "ls", "--provider", name); err != nil {
		return "", err
	}
	for _, sb := range list {
		if sb.ID == id {
			return sb.State, nil
		}
	}
	return "", nil
}

// call runs sbx with args in the project, passing its logs through, decodes its JSON into out and returns how long it took.
func (d *driver) call(ctx context.Context, out any, args ...string) (time.Duration, error) {
	ctx, cancel := context.WithTimeout(ctx, d.cfg.timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, d.sbx, args...)
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = waitDelay
	cmd.Dir = d.project
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = io.MultiWriter(d.stderr, &stderr)
	start := time.Now()
	err := cmd.Run()
	elapsed := time.Since(start)
	if err != nil {
		reason := lastLine(stderr.String())
		switch {
		case errors.Is(ctx.Err(), context.DeadlineExceeded):
			reason = "timed out after " + d.cfg.timeout.String()
		case reason == "":
			reason = err.Error()
		}
		return elapsed, fmt.Errorf("sbx %s: %s", args[0], strings.TrimPrefix(reason, "sbx: "))
	}
	if out != nil {
		if err := json.Unmarshal(stdout.Bytes(), out); err != nil {
			return elapsed, fmt.Errorf("sbx %s printed %q, not its JSON: %v", args[0], strings.TrimSpace(stdout.String()), err)
		}
	}
	return elapsed, nil
}

// until runs check every interval until it passes or the case timeout ends, returning the last failure the timeout did not cut short.
func (d *driver) until(ctx context.Context, every time.Duration, check func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, d.cfg.timeout)
	defer cancel()
	deadline, _ := ctx.Deadline()
	var last error
	for {
		err := check(ctx)
		if err == nil {
			return nil
		}
		// A dial can hit the deadline before ctx reports it, so the clock decides what the timeout cut short.
		if last == nil || ctx.Err() == nil && time.Now().Before(deadline) {
			last = err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("after %s: %w", d.cfg.timeout, last)
		case <-time.After(every):
		}
	}
}

func git(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		if line := lastLine(stderr.String()); line != "" {
			return "", fmt.Errorf("git %s: %s", strings.Join(args, " "), line)
		}
		return "", fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return strings.TrimSpace(string(out)), nil
}

// ports are the names of the sandbox's URLs with scheme, in order.
func ports(sb *sandbox, scheme string) []string {
	var names []string
	for _, name := range slices.Sorted(maps.Keys(sb.URLs)) {
		if strings.HasPrefix(sb.URLs[name], scheme) {
			names = append(names, name)
		}
	}
	return names
}

func joined(failures []string) error {
	if len(failures) == 0 {
		return nil
	}
	return errors.New(strings.Join(failures, "; "))
}

func lastLine(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(lines[len(lines)-1])
}

func seconds(d time.Duration) *float64 {
	s := math.Round(d.Seconds()*1000) / 1000
	return &s
}
