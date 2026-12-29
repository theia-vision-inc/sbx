// Package agent is the guest agent and its client. Serve starts a spec's services inside the sandbox, seeds once, runs
// the ready check, and serves health, exec, logs, deploy and port bridges over HTTP on Port; a launch config given at
// boot or delivered later restarts the services with its secrets. Client is how a provider or the CLI reaches it.
package agent

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/theia-vision-inc/sbx/ingress/bridge"
	"github.com/theia-vision-inc/sbx/spec"
)

// Port is the guest TCP port the agent listens on.
const Port = 19080

// Headers the agent reads.
const (
	TokenHeader    = "X-Sbx-Agent-Token"
	RevisionHeader = "X-Sbx-Revision"
)

const (
	readyInterval = 500 * time.Millisecond
	stopGrace     = 5 * time.Second
)

// Launch is the per-sandbox config a provider writes at launch; its values never enter the image.
type Launch struct {
	ID         string            `json:"id"`
	Domain     string            `json:"domain"`
	AgentToken string            `json:"agent_token"`
	Secrets    map[string]string `json:"secrets"`
	Env        map[string]string `json:"env"`
}

// Config is what Serve runs: the spec, its launch config (nil starts prepared), the token a prepared agent checks until
// a launch config brings its own, the directories, the log and any provider hooks.
type Config struct {
	Spec   *spec.Spec
	Launch *Launch
	Token  string
	Dir    string
	State  string
	Images string
	Log    *slog.Logger
	Hooks  func(*Agent) http.Handler
}

// Agent is a serving guest agent, the handle Config.Hooks receives.
type Agent struct {
	cfg        Config
	ctx        context.Context
	processes  map[string]*process
	containers map[string]*container
	deploying  chan struct{}
	booted     chan struct{}
	tasks      sync.WaitGroup

	mu        sync.Mutex
	launch    *Launch
	seeded    bool
	loadError string
	seedError string
	prepared  bool
	ready     bool
	gen       uint64
}

// Serve starts the spec's services, seeds once, runs the ready check and serves the agent API on l until ctx ends.
func Serve(ctx context.Context, l net.Listener, cfg Config) error {
	if err := validate(cfg); err != nil {
		l.Close()
		return err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	a := &Agent{
		cfg:        cfg,
		ctx:        ctx,
		processes:  map[string]*process{},
		containers: map[string]*container{},
		deploying:  make(chan struct{}, 1),
		booted:     make(chan struct{}),
		launch:     cfg.Launch,
	}
	for _, name := range slices.Sorted(maps.Keys(cfg.Spec.Services)) {
		service := cfg.Spec.Services[name]
		if service.Image != "" {
			a.containers[name] = &container{name: name, service: service, restart: make(chan chan struct{})}
			continue
		}
		p := &process{
			name:    name,
			argv:    service.Command,
			dir:     cfg.Dir,
			env:     func() []string { return append(os.Environ(), environ(a.currentLaunch(), service.Env, nil)...) },
			logs:    &logBuffer{followers: map[chan logLine]struct{}{}},
			restart: make(chan chan struct{}),
			log:     cfg.Log,
		}
		a.processes[name] = p
		a.run(func() { p.supervise(ctx) })
	}
	pulled := len(cfg.Spec.Image.Pull) > 0
	loaded := make(chan bool, 1)
	if !pulled {
		loaded <- true
	}
	if usesDocker(cfg.Spec) {
		a.run(func() {
			a.startDocker(ctx)
			if pulled {
				loaded <- a.loadImages(ctx)
			}
			for _, c := range a.containers {
				a.run(func() { a.superviseContainer(ctx, c) })
			}
		})
	}
	a.run(func() { a.boot(loaded) })

	server := &http.Server{
		Handler:           a.handler(),
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	served := make(chan error, 1)
	go func() { served <- server.Serve(l) }()
	var err error
	select {
	case <-ctx.Done():
	case err = <-served:
	}
	cancel()
	shutdown, done := context.WithTimeout(context.Background(), stopGrace+time.Second)
	defer done()
	if shutdownErr := server.Shutdown(shutdown); shutdownErr != nil {
		cfg.Log.Warn("Agent API did not shut down cleanly", "error", shutdownErr)
	}
	a.tasks.Wait()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

func (a *Agent) run(task func()) {
	a.tasks.Add(1)
	go func() {
		defer a.tasks.Done()
		task()
	}()
}

func validate(cfg Config) error {
	if cfg.State == "" {
		return errors.New("the agent needs a state directory for the seed marker, the files each deploy delivered and dockerd's pid file")
	}
	if cfg.Launch == nil {
		return nil
	}
	return checkSecrets(cfg.Spec.Secrets, cfg.Launch.Secrets)
}

func checkSecrets(names []string, values map[string]string) error {
	var missing, unexpected []string
	for _, name := range names {
		if _, ok := values[name]; !ok {
			missing = append(missing, name)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(values)) {
		if !slices.Contains(names, name) {
			unexpected = append(unexpected, name)
		}
	}
	if len(missing) == 0 && len(unexpected) == 0 {
		return nil
	}
	return fmt.Errorf("the launch config's secrets must be exactly the spec's: missing %v, unexpected %v", missing, unexpected)
}

func (a *Agent) currentLaunch() Launch {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.launch == nil {
		return Launch{}
	}
	return *a.launch
}

func (a *Agent) token() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.launch == nil {
		return a.cfg.Token
	}
	return a.launch.AgentToken
}

func environ(launch Launch, service, request map[string]string) []string {
	env := []string{"SBX_ID=" + launch.ID, "SBX_DOMAIN=" + launch.Domain}
	for _, m := range []map[string]string{service, launch.Env, launch.Secrets, request} {
		for _, k := range slices.Sorted(maps.Keys(m)) {
			env = append(env, k+"="+m[k])
		}
	}
	return env
}

func (a *Agent) commandEnv(request map[string]string) []string {
	return append(os.Environ(), environ(a.currentLaunch(), nil, request)...)
}

func command(ctx context.Context, dir string, argv, env []string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM) }
	cmd.WaitDelay = stopGrace
	return cmd
}

// wait waits for cmd, then kills what is left of its process group so no child outlives it.
func wait(cmd *exec.Cmd) error {
	err := cmd.Wait()
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	return err
}

func exitCode(cmd *exec.Cmd) int {
	if cmd.ProcessState == nil {
		return -1
	}
	if status, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && status.Signaled() {
		return 128 + int(status.Signal())
	}
	return cmd.ProcessState.ExitCode()
}

// isReady reports whether the launch config has arrived and the ready check has passed since it did or since the last deploy.
func (a *Agent) isReady() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.launch != nil && a.ready
}

// Prepared reports whether the seed has run and the ready check has passed since boot.
func (a *Agent) Prepared() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.prepared
}

func (a *Agent) unready() uint64 {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.ready = false
	a.gen++
	return a.gen
}

func (a *Agent) current(gen uint64) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.gen == gen
}

func (a *Agent) markReady(gen uint64) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.gen != gen {
		return false
	}
	a.ready = true
	a.prepared = a.prepared || a.seeded
	return true
}

// checkReady runs the ready command until it passes or a deploy supersedes gen; the channel closes when it passes.
func (a *Agent) checkReady(gen uint64) <-chan struct{} {
	passed := make(chan struct{})
	a.run(func() {
		started := time.Now()
		var logged string
		for a.current(gen) {
			launch := a.currentLaunch()
			cmd := command(a.ctx, a.cfg.Dir, a.cfg.Spec.Ready, append(os.Environ(), environ(launch, nil, nil)...))
			output := &tailWriter{}
			// os/exec waits for a non-file writer's pipe to close, which a background child holds open.
			r, w, err := os.Pipe()
			if err == nil {
				drained := make(chan struct{})
				go func() {
					_, _ = io.Copy(output, r)
					close(drained)
				}()
				cmd.Stdout, cmd.Stderr = w, w
				err = cmd.Start()
				_ = w.Close()
				if err == nil {
					err = wait(cmd)
				}
				// A child that left the process group survives wait's kill and can hold the pipe open.
				_ = r.SetReadDeadline(time.Now().Add(stopGrace))
				<-drained
				_ = r.Close()
			}
			if err == nil {
				if a.markReady(gen) {
					a.cfg.Log.Info("Sandbox ready", "elapsed", time.Since(started))
					close(passed)
				}
				return
			}
			reason := output.lastLine()
			if reason == "" {
				reason = err.Error()
			}
			for _, value := range launch.Secrets {
				if value != "" {
					reason = strings.ReplaceAll(reason, value, "[redacted]")
				}
			}
			if reason != logged && a.current(gen) && a.ctx.Err() == nil {
				a.cfg.Log.Warn("Ready check failed", "reason", reason)
				logged = reason
			}
			select {
			case <-a.ctx.Done():
				return
			case <-time.After(readyInterval):
			}
		}
	})
	return passed
}

func (a *Agent) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", a.healthz)
	mux.HandleFunc("POST /exec", a.exec)
	mux.HandleFunc("GET /logs", a.logs)
	mux.HandleFunc("POST /deploy", a.deploy)
	mux.HandleFunc("/tcp/{port}", func(w http.ResponseWriter, r *http.Request) {
		port, err := strconv.Atoi(r.PathValue("port"))
		if err != nil || port < 1 || port > 65535 || strconv.Itoa(port) != r.PathValue("port") {
			http.NotFound(w, r)
			return
		}
		path := "/tcp/" + strconv.Itoa(port)
		http.StripPrefix(path, bridge.Handler(net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), "")).ServeHTTP(w, r)
	})
	if a.cfg.Hooks != nil {
		mux.Handle("/", a.cfg.Hooks(a))
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := []byte(a.token())
		if len(token) > 0 && subtle.ConstantTimeCompare([]byte(r.Header.Get(TokenHeader)), token) != 1 {
			a.cfg.Log.Info("Agent request refused its token", "path", r.URL.Path)
			httpError(w, http.StatusForbidden, "The agent token is missing or wrong.")
			return
		}
		mux.ServeHTTP(w, r)
	})
}

func httpError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
}

func (a *Agent) healthz(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	a.mu.Lock()
	loadError, seedError := a.loadError, a.seedError
	a.mu.Unlock()
	_ = json.NewEncoder(w).Encode(health{Ready: a.isReady(), Prepared: a.Prepared(), LoadError: loadError, SeedError: seedError})
}

type health struct {
	Ready     bool   `json:"ready"`
	Prepared  bool   `json:"prepared"`
	LoadError string `json:"load_error,omitempty"`
	SeedError string `json:"seed_error,omitempty"`
}

type execRequest struct {
	Command []string          `json:"command"`
	Env     map[string]string `json:"env"`
}

type execLine struct {
	Stdout string `json:"stdout,omitempty"`
	Stderr string `json:"stderr,omitempty"`
	Exit   *int   `json:"exit,omitempty"`
	Error  string `json:"error,omitempty"`
}

func (a *Agent) exec(w http.ResponseWriter, r *http.Request) {
	var req execRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil || len(req.Command) == 0 {
		httpError(w, http.StatusBadRequest, "The body must be JSON with a non-empty command.")
		return
	}
	s := &stream{w: w}
	cmd := command(r.Context(), a.cfg.Dir, req.Command, a.commandEnv(req.Env))
	stdout := &chunkWriter{send: func(p string) { s.send(execLine{Stdout: p}) }}
	stderr := &chunkWriter{send: func(p string) { s.send(execLine{Stderr: p}) }}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	if err := cmd.Start(); err != nil {
		s.send(execLine{Error: sentence(err)})
		return
	}
	err := wait(cmd)
	stdout.flush()
	stderr.flush()
	code := exitCode(cmd)
	a.cfg.Log.Info("Exec finished", "program", req.Command[0], "exit_code", code)
	if cmd.ProcessState == nil {
		s.send(execLine{Error: sentence(err)})
		return
	}
	s.send(execLine{Exit: &code})
}

type logLine struct {
	Service string `json:"service"`
	Stream  string `json:"stream"`
	Line    string `json:"line"`
}

func (a *Agent) logs(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("service")
	service, ok := a.cfg.Spec.Services[name]
	if !ok {
		httpError(w, http.StatusNotFound, fmt.Sprintf("The spec has no service named %q.", name))
		return
	}
	follow := r.URL.Query().Get("follow") == "true"
	s := &stream{w: w}
	if service.Image != "" {
		a.containerLogs(r.Context(), name, follow, s)
		return
	}
	lines, followed, done := a.processes[name].logs.read(follow)
	defer done()
	s.start()
	for _, line := range lines {
		s.send(line)
	}
	if !follow {
		return
	}
	for {
		select {
		case line := <-followed:
			s.send(line)
		case <-r.Context().Done():
			return
		}
	}
}

type stream struct {
	w       http.ResponseWriter
	mu      sync.Mutex
	started bool
	err     error
}

func (s *stream) start() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.startLocked()
}

func (s *stream) startLocked() {
	if s.started {
		return
	}
	s.started = true
	s.w.Header().Set("Content-Type", "application/x-ndjson")
	s.w.WriteHeader(http.StatusOK)
	s.err = http.NewResponseController(s.w).Flush()
}

func (s *stream) send(v any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.startLocked()
	if s.err != nil {
		return
	}
	if s.err = json.NewEncoder(s.w).Encode(v); s.err == nil {
		s.err = http.NewResponseController(s.w).Flush()
	}
}

// chunkWriter sends each write as one chunk, holding back a trailing partial UTF-8 character for the next.
type chunkWriter struct {
	send    func(string)
	partial []byte
}

func (c *chunkWriter) Write(p []byte) (int, error) {
	data := append(c.partial, p...)
	cut := len(data)
	for i := len(data) - 1; i >= 0 && i > len(data)-utf8.UTFMax; i-- {
		if utf8.RuneStart(data[i]) {
			if !utf8.FullRune(data[i:]) {
				cut = i
			}
			break
		}
	}
	if cut > 0 {
		c.send(string(data[:cut]))
	}
	c.partial = append([]byte(nil), data[cut:]...)
	return len(p), nil
}

func (c *chunkWriter) flush() {
	if len(c.partial) > 0 {
		c.send(string(c.partial))
		c.partial = nil
	}
}

func sentence(err error) string {
	text := err.Error()
	r, size := utf8.DecodeRuneInString(text)
	text = string(unicode.ToUpper(r)) + text[size:]
	if !strings.HasSuffix(text, ".") {
		text += "."
	}
	return text
}
