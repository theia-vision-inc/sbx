// Package local runs each sandbox as a QEMU virtual machine on this Mac (HVF) or Linux machine (KVM): a
// copy-on-write disk over a packaged golden, a loopback forward to the guest agent, and QMP for pause and resume.
package local

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/theia-vision-inc/sbx/agent"
	"github.com/theia-vision-inc/sbx/build"
	"github.com/theia-vision-inc/sbx/provider"
)

const (
	providerName = "local"
	agentPort    = 19080
	stateStopped = "stopped"
	tailBytes    = 2048
)

var sandboxID = regexp.MustCompile(`^[0-9a-f]{12}$`)

// Config is the CLI config's [providers.local] table: where the provider keeps its goldens and sandboxes and how large each VM is.
type Config struct {
	Dir       string `toml:"dir"`
	Domain    string `toml:"domain"`
	Repo      string `toml:"repo"`
	MemoryMiB int    `toml:"memory_mib"`
	CPUs      int    `toml:"cpus"`
	DiskGiB   int    `toml:"disk_gib"`
}

// command runs one host tool, args[0] being the program, writing its output to out.
type command func(ctx context.Context, args []string, out io.Writer) error

// Provider is the local provider.
type Provider struct {
	cfg   Config
	host  host
	run   command
	poll  time.Duration
	ready time.Duration
}

var _ provider.Provider = (*Provider)(nil)

// record is what the runtime directory keeps about one sandbox.
type record struct {
	Image   build.ImageKey `json:"image"`
	Arch    string         `json:"arch"`
	Forward int            `json:"forward"`
	Token   string         `json:"token"`
}

// New returns a provider for this machine, keeping its state under cfg.Dir (default ~/.sbx/local).
func New(cfg Config) (*Provider, error) {
	h, ok := hostFor(runtime.GOOS, runtime.GOARCH)
	if !ok {
		return nil, refuse("config", "", "runs on macOS arm64 with HVF or Linux amd64 or arm64 with KVM, not %s/%s", runtime.GOOS, runtime.GOARCH)
	}
	if cfg.Domain == "" {
		return nil, refuse("config", "", "needs the public domain sandboxes are named under")
	}
	if cfg.Dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fail("config", "", err)
		}
		cfg.Dir = filepath.Join(home, ".sbx", "local")
	}
	dir, err := filepath.Abs(cfg.Dir)
	if err != nil {
		return nil, fail("config", "", err)
	}
	cfg.Dir = dir
	cfg.MemoryMiB = or(cfg.MemoryMiB, 4096)
	cfg.CPUs = or(cfg.CPUs, 4)
	cfg.DiskGiB = or(cfg.DiskGiB, 24)
	return &Provider{cfg: cfg, host: h, run: execute, poll: 250 * time.Millisecond, ready: 2 * time.Minute}, nil
}

func or(v, fallback int) int {
	if v == 0 {
		return fallback
	}
	return v
}

func execute(ctx context.Context, args []string, out io.Writer) error {
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Stdout, cmd.Stderr = out, out
	return cmd.Run()
}

func fail(op, id string, err error) error {
	e := &provider.Error{Provider: providerName, Op: op, ID: id, Err: err}
	var refused *qmpError
	if errors.As(err, &refused) {
		e.Code, e.Message = refused.Class, refused.Desc
	}
	return e
}

func refuse(op, id, format string, args ...any) error {
	return &provider.Error{Provider: providerName, Op: op, ID: id, Message: fmt.Sprintf(format, args...)}
}

func toolError(op, id, tool string, output []byte, err error) error {
	message := fmt.Sprintf("%s failed: %v", tool, err)
	if out := strings.TrimSpace(string(tail(output))); out != "" {
		message += ": " + out
	}
	return &provider.Error{Provider: providerName, Op: op, ID: id, Message: message, Err: err}
}

func tail(b []byte) []byte {
	if len(b) > tailBytes {
		return b[len(b)-tailBytes:]
	}
	return b
}

func (p *Provider) tool(ctx context.Context, op, id string, args ...string) error {
	var out bytes.Buffer
	if err := p.run(ctx, args, &out); err != nil {
		return toolError(op, id, args[0], out.Bytes(), err)
	}
	return nil
}

func random(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

// Capabilities reports a VM per sandbox on this machine, its architecture and its memory as the quota.
func (p *Provider) Capabilities() provider.Capabilities {
	return provider.Capabilities{
		Isolation:      provider.IsolationVM,
		Hosting:        provider.HostingSelf,
		MemorySnapshot: false,
		AutoResume:     false,
		MaxLifetime:    0,
		RawTCP:         false,
		Archs:          []string{p.host.arch},
		MemoryQuota:    fmt.Sprintf("this machine's memory: each sandbox takes %d MiB", p.cfg.MemoryMiB),
	}
}

func (p *Provider) dir(id string) string { return filepath.Join(p.cfg.Dir, id) }

func writePrivate(file string, v any) error {
	body, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return os.WriteFile(file, body, 0o600)
}

func freePort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port, nil
}

// Launch boots a VM from the checked golden for opts.Image and returns once the guest agent reports ready.
func (p *Provider) Launch(ctx context.Context, opts provider.LaunchOptions) (*provider.Sandbox, error) {
	if opts.Arch != p.host.arch {
		return nil, refuse("launch", "", "runs %s on this machine, not %s", p.host.arch, opts.Arch)
	}
	golden, err := p.golden("launch", opts.Image, opts.Arch)
	if err != nil {
		return nil, err
	}
	id := hex.EncodeToString(random(6))
	rec := record{Image: opts.Image, Arch: opts.Arch, Token: base64.RawURLEncoding.EncodeToString(random(32))}
	launch, err := opts.Config(id, p.cfg.Domain, rec.Token)
	if err != nil {
		return nil, refuse("launch", "", "%v", err)
	}
	if err := os.MkdirAll(p.cfg.Dir, 0o700); err != nil {
		return nil, fail("launch", "", err)
	}
	if err := os.Mkdir(p.dir(id), 0o700); err != nil {
		return nil, fail("launch", id, err)
	}
	if err := p.boot(ctx, id, golden, rec, launch); err != nil {
		return nil, p.abandon(ctx, id, err)
	}
	return &provider.Sandbox{ID: id, State: provider.StateRunning, Image: opts.Image, Arch: opts.Arch}, nil
}

func (p *Provider) boot(ctx context.Context, id, golden string, rec record, launch provider.LaunchConfig) error {
	dir := p.dir(id)
	if err := os.Mkdir(filepath.Join(dir, "launch"), 0o700); err != nil {
		return fail("launch", id, err)
	}
	if err := writePrivate(filepath.Join(dir, "launch", "launch.json"), launch); err != nil {
		return fail("launch", id, err)
	}
	forward, err := freePort()
	if err != nil {
		return fail("launch", id, err)
	}
	rec.Forward = forward
	if err := writePrivate(filepath.Join(dir, "sandbox.json"), rec); err != nil {
		return fail("launch", id, err)
	}
	overlay := filepath.Join(dir, "root.qcow2")
	if err := p.tool(ctx, "launch", id, "qemu-img", "create", "-q", "-f", "qcow2", "-F", "qcow2", "-b", filepath.Join(golden, "root.qcow2"), overlay); err != nil {
		return err
	}
	if err := p.start(ctx, id, p.host.command(p.cfg, dir, golden, forward)); err != nil {
		return err
	}
	return p.awaitReady(ctx, id, rec, launch)
}

func (p *Provider) start(ctx context.Context, id string, args []string) error {
	logFile := filepath.Join(p.dir(id), "qemu.log")
	log, err := os.OpenFile(logFile, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return fail("launch", id, err)
	}
	err = p.run(ctx, args, log)
	log.Close()
	if err != nil {
		output, _ := os.ReadFile(logFile)
		return toolError("launch", id, args[0], output, err)
	}
	return nil
}

func (p *Provider) awaitReady(ctx context.Context, id string, rec record, launch provider.LaunchConfig) error {
	waiting, cancel := context.WithTimeout(ctx, p.ready)
	defer cancel()
	guest := p.agent(rec)
	var last error
	for {
		ready, err := guest.Ready(waiting)
		if ready {
			return nil
		}
		if err != nil {
			last = err
		}
		state, err := p.state(waiting, "launch", id)
		if err != nil {
			last = err
		}
		if state == stateStopped {
			return refuse("launch", id, "QEMU exited before the guest agent was ready; serial console: %s", p.console(id, rec, launch))
		}
		if err := sleep(waiting, p.poll); err != nil {
			message := fmt.Sprintf("not ready within %s (last error: %v); serial console: %s", p.ready, last, p.console(id, rec, launch))
			return &provider.Error{Provider: providerName, Op: "launch", ID: id, Message: message, Err: err}
		}
	}
}

// console is the tail of the sandbox's serial log with the agent token and the launch secrets redacted.
func (p *Provider) console(id string, rec record, launch provider.LaunchConfig) string {
	serial, _ := os.ReadFile(filepath.Join(p.dir(id), "serial.log"))
	text := string(serial)
	for _, secret := range append([]string{rec.Token}, slices.Collect(maps.Values(launch.Secrets))...) {
		if secret != "" {
			text = strings.ReplaceAll(text, secret, "[redacted]")
		}
	}
	return strings.TrimSpace(string(tail([]byte(text))))
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

func (p *Provider) abandon(ctx context.Context, id string, err error) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if terr := p.Terminate(cleanup, id); terr != nil {
		return errors.Join(err, terr)
	}
	return err
}

func (p *Provider) record(op, id string) (record, error) {
	var rec record
	if !sandboxID.MatchString(id) {
		return rec, &provider.NotFoundError{ID: id}
	}
	raw, err := os.ReadFile(filepath.Join(p.dir(id), "sandbox.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return rec, &provider.NotFoundError{ID: id}
	}
	if err != nil {
		return rec, fail(op, id, err)
	}
	if err := json.Unmarshal(raw, &rec); err != nil {
		return rec, fail(op, id, err)
	}
	return rec, nil
}

// monitor opens the sandbox's QMP monitor; errStopped when QEMU is gone.
func (p *Provider) monitor(ctx context.Context, op, id string) (*monitor, error) {
	m, err := dialQMP(ctx, filepath.Join(p.dir(id), "qmp.sock"))
	if err != nil && !errors.Is(err, errStopped) {
		return nil, fail(op, id, err)
	}
	return m, err
}

func (p *Provider) live(ctx context.Context, op, id string) (*monitor, error) {
	if _, err := p.record(op, id); err != nil {
		return nil, err
	}
	m, err := p.monitor(ctx, op, id)
	if errors.Is(err, errStopped) {
		return nil, refuse(op, id, "QEMU is not running; terminate the sandbox to remove it")
	}
	return m, err
}

func (p *Provider) state(ctx context.Context, op, id string) (string, error) {
	m, err := p.monitor(ctx, op, id)
	if errors.Is(err, errStopped) {
		return stateStopped, nil
	}
	if err != nil {
		return "", err
	}
	defer m.close()
	var status struct {
		Status string `json:"status"`
	}
	if err := m.execute("query-status", nil, &status); err != nil {
		return "", fail(op, id, err)
	}
	switch status.Status {
	case "running":
		return provider.StateRunning, nil
	case "paused":
		return provider.StateSuspended, nil
	}
	return status.Status, nil
}

// Get returns the sandbox; one whose QEMU has exited is stopped until it is terminated.
func (p *Provider) Get(ctx context.Context, id string) (*provider.Sandbox, error) {
	rec, err := p.record("get", id)
	if err != nil {
		return nil, err
	}
	state, err := p.state(ctx, "get", id)
	if err != nil {
		return nil, err
	}
	return &provider.Sandbox{ID: id, State: state, Image: rec.Image, Arch: rec.Arch}, nil
}

// List returns every sandbox recorded in the runtime directory, by id, logging and skipping one whose state can't be read.
func (p *Provider) List(ctx context.Context) ([]provider.Sandbox, error) {
	entries, err := os.ReadDir(p.cfg.Dir)
	if errors.Is(err, fs.ErrNotExist) {
		return []provider.Sandbox{}, nil
	}
	if err != nil {
		return nil, fail("list", "", err)
	}
	sandboxes := []provider.Sandbox{}
	for _, entry := range entries {
		if !entry.IsDir() || !sandboxID.MatchString(entry.Name()) {
			continue
		}
		s, err := p.Get(ctx, entry.Name())
		var gone *provider.NotFoundError
		if errors.As(err, &gone) {
			continue
		}
		if err != nil && ctx.Err() != nil {
			return nil, err
		}
		if err != nil {
			slog.WarnContext(ctx, "List skipped a sandbox whose state could not be read", "sandbox_id", entry.Name(), "error", err)
			continue
		}
		sandboxes = append(sandboxes, *s)
	}
	return sandboxes, nil
}

// Suspend pauses the VM's processors through QMP; its memory stays in this machine's RAM.
func (p *Provider) Suspend(ctx context.Context, id string) error {
	m, err := p.live(ctx, "suspend", id)
	if err != nil {
		return err
	}
	defer m.close()
	if err := m.execute("stop", nil, nil); err != nil {
		return fail("suspend", id, err)
	}
	return nil
}

// Resume continues the VM through QMP and sets the guest clock to this machine's through the QEMU guest agent.
func (p *Provider) Resume(ctx context.Context, id string) error {
	m, err := p.live(ctx, "resume", id)
	if err != nil {
		return err
	}
	err = m.execute("cont", nil, nil)
	m.close()
	if err != nil {
		return fail("resume", id, err)
	}
	qga, err := dial(ctx, filepath.Join(p.dir(id), "qga.sock"))
	if err != nil {
		return fail("resume", id, err)
	}
	defer qga.close()
	if err := qga.execute("guest-set-time", map[string]int64{"time": time.Now().UnixNano()}, nil); err != nil {
		return fail("resume", id, err)
	}
	return nil
}

// Terminate quits the VM and removes its overlay disk and runtime directory; a sandbox that is gone is left as it is.
func (p *Provider) Terminate(ctx context.Context, id string) error {
	if !sandboxID.MatchString(id) {
		return nil
	}
	if _, err := os.Stat(p.dir(id)); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	m, err := p.monitor(ctx, "terminate", id)
	switch {
	case errors.Is(err, errStopped):
	case err != nil:
		return err
	default:
		err = m.quit()
		m.close()
		if err != nil {
			return fail("terminate", id, err)
		}
	}
	if err := os.RemoveAll(p.dir(id)); err != nil {
		return fail("terminate", id, err)
	}
	return nil
}

func (p *Provider) agent(rec record) *agent.Client {
	return agent.NewClient("http://127.0.0.1:"+strconv.Itoa(rec.Forward), http.Header{agent.TokenHeader: {rec.Token}})
}

// Exec runs command in the sandbox through its guest agent and returns the exit code.
func (p *Provider) Exec(ctx context.Context, id string, command []string, env map[string]string, stdout, stderr io.Writer) (int, error) {
	rec, err := p.record("exec", id)
	if err != nil {
		return 0, err
	}
	code, err := p.agent(rec).Exec(ctx, command, env, stdout, stderr)
	if err != nil {
		return 0, fail("exec", id, err)
	}
	return code, nil
}

// Logs writes a service's log lines through the guest agent, following them while follow is set.
func (p *Provider) Logs(ctx context.Context, id, service string, follow bool, w io.Writer) error {
	rec, err := p.record("logs", id)
	if err != nil {
		return err
	}
	if err := p.agent(rec).Logs(ctx, service, follow, w); err != nil {
		return fail("logs", id, err)
	}
	return nil
}

// Deploy sends a gzip tar of project files to the guest agent as revision, writing its progress lines to progress.
func (p *Provider) Deploy(ctx context.Context, id, revision string, tarGz io.Reader, progress io.Writer) error {
	rec, err := p.record("deploy", id)
	if err != nil {
		return err
	}
	if err := p.agent(rec).Deploy(ctx, revision, tarGz, progress); err != nil {
		return fail("deploy", id, err)
	}
	return nil
}

// Route reaches a guest port through the loopback forward to the guest agent's TCP-over-WebSocket bridge.
func (p *Provider) Route(_ context.Context, id string, guestPort int) (provider.Route, error) {
	rec, err := p.record("route", id)
	if err != nil {
		return provider.Route{}, err
	}
	return provider.Route{
		Endpoint: fmt.Sprintf("ws://127.0.0.1:%d/tcp/%d", rec.Forward, guestPort),
		Header:   http.Header{agent.TokenHeader: {rec.Token}},
	}, nil
}
