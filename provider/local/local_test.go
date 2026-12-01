package local

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/theia-vision-inc/sbx/build"
	"github.com/theia-vision-inc/sbx/provider"
	"github.com/theia-vision-inc/sbx/spec"
)

const key build.ImageKey = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

var mac = host{arch: "arm64", binary: "qemu-system-aarch64", machine: "virt,accel=hvf", console: "ttyAMA0"}

// fakeVM is one QEMU the fake runner started: its QMP monitor, guest agent socket and sbx agent.
type fakeVM struct {
	name     string
	token    string
	launch   map[string]any
	mu       sync.Mutex
	status   string
	qmp      []string
	clock    []int64
	clockErr bool
	ready    atomic.Int32
	execs    []map[string]any
	closers  []io.Closer
}

func (vm *fakeVM) record(command string) {
	vm.mu.Lock()
	defer vm.mu.Unlock()
	vm.qmp = append(vm.qmp, command)
}

func (vm *fakeVM) commands() []string {
	vm.mu.Lock()
	defer vm.mu.Unlock()
	return slices.Clone(vm.qmp)
}

func (vm *fakeVM) kill() {
	for _, c := range vm.closers {
		_ = c.Close()
	}
}

func (vm *fakeVM) serveQMP(conn net.Conn) {
	defer conn.Close()
	enc := json.NewEncoder(conn)
	_ = enc.Encode(map[string]any{"QMP": map[string]any{"version": map[string]any{}, "capabilities": []string{}}})
	dec := json.NewDecoder(conn)
	for {
		var cmd struct {
			Execute string `json:"execute"`
		}
		if dec.Decode(&cmd) != nil {
			return
		}
		vm.record(cmd.Execute)
		vm.mu.Lock()
		var reply any = map[string]any{}
		switch cmd.Execute {
		case "query-name":
			reply = map[string]string{"name": vm.name}
		case "query-status":
			reply = map[string]any{"status": vm.status, "running": vm.status == "running"}
		case "stop":
			vm.status = "paused"
			_ = enc.Encode(map[string]any{"event": "STOP", "timestamp": map[string]int{"seconds": 1}})
		case "cont":
			vm.status = "running"
		}
		vm.mu.Unlock()
		_ = enc.Encode(map[string]any{"return": reply})
		if cmd.Execute == "quit" {
			vm.kill()
			return
		}
	}
}

func (vm *fakeVM) serveQGA(conn net.Conn) {
	defer conn.Close()
	var cmd struct {
		Execute   string `json:"execute"`
		Arguments struct {
			Time int64 `json:"time"`
		} `json:"arguments"`
	}
	if json.NewDecoder(conn).Decode(&cmd) != nil || cmd.Execute != "guest-set-time" {
		return
	}
	vm.mu.Lock()
	failing := vm.clockErr
	if !failing {
		vm.clock = append(vm.clock, cmd.Arguments.Time)
	}
	vm.mu.Unlock()
	if failing {
		_ = json.NewEncoder(conn).Encode(map[string]any{"error": map[string]string{"class": "GenericError", "desc": "settimeofday: Operation not permitted"}})
		return
	}
	_ = json.NewEncoder(conn).Encode(map[string]any{"return": map[string]any{}})
}

func (vm *fakeVM) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-Sbx-Agent-Token") != vm.token {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	enc := json.NewEncoder(w)
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/healthz":
		_ = enc.Encode(map[string]bool{"ready": vm.ready.Add(-1) < 0})
	case r.Method == http.MethodPost && r.URL.Path == "/exec":
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		vm.mu.Lock()
		vm.execs = append(vm.execs, body)
		vm.mu.Unlock()
		_ = enc.Encode(map[string]string{"stdout": "hello "})
		_ = enc.Encode(map[string]string{"stderr": "warn\n"})
		_ = enc.Encode(map[string]string{"stdout": "world\n"})
		_ = enc.Encode(map[string]int{"exit": 3})
	case r.Method == http.MethodGet && r.URL.Path == "/logs" && r.URL.Query().Get("service") == "chrome":
		_ = enc.Encode(map[string]string{"service": "chrome", "stream": "stdout", "line": "started"})
		_ = enc.Encode(map[string]string{"service": "chrome", "stream": "stderr", "line": "devtools on 9222"})
	default:
		w.WriteHeader(http.StatusNotFound)
	}
}

func serveUnix(t *testing.T, path string, handle func(net.Conn)) io.Closer {
	t.Helper()
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatalf("listen %s: %v", path, err)
	}
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go handle(conn)
		}
	}()
	return l
}

// fakeHost stands in for qemu-img, mke2fs and QEMU, recording each command line.
type fakeHost struct {
	t        *testing.T
	mu       sync.Mutex
	commands [][]string
	vms      []*fakeVM
	notReady int32
	fail     map[string]error
	tarNames []string
}

func (f *fakeHost) run(_ context.Context, args []string, out io.Writer) error {
	f.mu.Lock()
	f.commands = append(f.commands, args)
	f.mu.Unlock()
	if err := f.fail[args[0]]; err != nil {
		fmt.Fprintf(out, "%s: simulated failure\n", args[0])
		return err
	}
	switch {
	case args[0] == "mke2fs":
		return f.mke2fs(args)
	case args[0] == "qemu-img" && args[1] == "convert":
		return os.WriteFile(args[len(args)-1], []byte("QFI\xfb golden root"), 0o644)
	case args[0] == "qemu-img" && args[1] == "create":
		return os.WriteFile(args[len(args)-1], []byte("QFI\xfb overlay"), 0o600)
	case strings.HasPrefix(args[0], "qemu-system-"):
		return f.qemu(args)
	}
	return fmt.Errorf("unexpected command %v", args)
}

func (f *fakeHost) mke2fs(args []string) error {
	i := slices.Index(args, "-d")
	file, err := os.Open(args[i+1])
	if err != nil {
		return err
	}
	defer file.Close()
	r := tar.NewReader(file)
	for {
		h, err := r.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		f.tarNames = append(f.tarNames, h.Name)
	}
}

func option(args []string, flag, prefix string) string {
	for i, a := range args {
		if a == flag && strings.HasPrefix(args[i+1], prefix) {
			return args[i+1]
		}
	}
	return ""
}

func field(opts, name string) string {
	for _, part := range strings.Split(opts, ",") {
		if v, ok := strings.CutPrefix(part, name+"="); ok {
			return v
		}
	}
	return ""
}

func (f *fakeHost) qemu(args []string) error {
	vm := &fakeVM{name: strings.TrimPrefix(option(args, "-name", "guest="), "guest="), status: "running"}
	vm.ready.Store(f.notReady)
	launchDir := strings.TrimPrefix(field(option(args, "-drive", "file=fat:"), "file"), "fat:ro:")
	raw, err := os.ReadFile(filepath.Join(launchDir, "launch.json"))
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, &vm.launch); err != nil {
		return err
	}
	vm.token, _ = vm.launch["agent_token"].(string)
	qmp := strings.TrimSuffix(strings.TrimPrefix(option(args, "-qmp", "unix:"), "unix:"), ",server=on,wait=off")
	qga := field(option(args, "-chardev", "socket,id=qga"), "path")
	netdev := option(args, "-netdev", "user,")
	fwd := strings.TrimSuffix(strings.TrimPrefix(field(netdev, "hostfwd"), "tcp:127.0.0.1:"), "-:19080")
	l, err := net.Listen("tcp", "127.0.0.1:"+fwd)
	if err != nil {
		return err
	}
	agent := httptest.NewUnstartedServer(vm)
	agent.Listener = l
	agent.Start()
	vm.closers = []io.Closer{serveUnix(f.t, qmp, vm.serveQMP), serveUnix(f.t, qga, vm.serveQGA), closerFunc(agent.Close)}
	f.t.Cleanup(vm.kill)
	f.mu.Lock()
	f.vms = append(f.vms, vm)
	f.mu.Unlock()
	return nil
}

type closerFunc func()

func (c closerFunc) Close() error {
	c()
	return nil
}

func (f *fakeHost) ran() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.commands)
}

func harness(t *testing.T, h host) (*Provider, *fakeHost) {
	t.Helper()
	fake := &fakeHost{t: t, fail: map[string]error{}}
	dir, err := os.MkdirTemp("", "sbx")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	p := &Provider{
		cfg:   Config{Dir: dir, Domain: "local.example.com", Repo: "registry.example.com/theia", MemoryMiB: 4096, CPUs: 4, DiskGiB: 24},
		host:  h,
		run:   fake.run,
		poll:  time.Millisecond,
		ready: 2 * time.Second,
	}
	return p, fake
}

func digest(b []byte) string {
	sum := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// golden writes a packaged golden for key and arch, as Publish leaves it.
func golden(t *testing.T, p *Provider, arch string) string {
	t.Helper()
	dir := filepath.Join(p.cfg.Dir, "images", string(key)+"-"+arch)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	for file, body := range map[string]string{"root.qcow2": "QFI\xfb golden root", "kernel": "vmlinuz", "initrd": "initrd.img"} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		files[file] = digest([]byte(body))
	}
	manifest, _ := json.Marshal(map[string]any{"key": key, "arch": arch, "files": files})
	if err := os.WriteFile(filepath.Join(dir, "manifest.json"), manifest, 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func theiaOptions(t *testing.T, arch string) provider.LaunchOptions {
	t.Helper()
	s, err := spec.Load("../../spec/testdata/theia.toml")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	return provider.LaunchOptions{
		Image: key,
		Arch:  arch,
		Spec:  s,
		Secrets: map[string]string{
			"WORKOS_API_KEY":           "sk_test_x",
			"WORKOS_CLIENT_ID":         "client_x",
			"WORKOS_M2M_CLIENT_SECRET": "m2m",
		},
		Env: map[string]string{"THEIA_ENV": "sandbox"},
	}
}

func providerError(t *testing.T, err error) *provider.Error {
	t.Helper()
	var got *provider.Error
	if !errors.As(err, &got) {
		t.Fatalf("error = %v (%T), want a *provider.Error", err, err)
	}
	return got
}

func launch(t *testing.T, p *Provider) *provider.Sandbox {
	t.Helper()
	golden(t, p, p.host.arch)
	s, err := p.Launch(context.Background(), theiaOptions(t, p.host.arch))
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	return s
}

//----//
// TESTS FOR hostFor and Capabilities (the accelerator and architecture per host)
//----//

func TestHostPicksTheAcceleratorPerOS(t *testing.T) {
	cases := []struct {
		goos, goarch string
		want         host
	}{
		{"darwin", "arm64", mac},
		{"linux", "arm64", host{arch: "arm64", binary: "qemu-system-aarch64", machine: "virt,accel=kvm", console: "ttyAMA0"}},
		{"linux", "amd64", host{arch: "amd64", binary: "qemu-system-x86_64", machine: "q35,accel=kvm", console: "ttyS0"}},
	}
	for _, c := range cases {
		got, ok := hostFor(c.goos, c.goarch)
		if !ok || got != c.want {
			t.Errorf("hostFor(%s, %s) = %+v, %v; want %+v", c.goos, c.goarch, got, ok, c.want)
		}
	}
	for _, unsupported := range [][2]string{{"darwin", "amd64"}, {"windows", "amd64"}, {"linux", "riscv64"}} {
		if _, ok := hostFor(unsupported[0], unsupported[1]); ok {
			t.Errorf("hostFor(%v) is supported, want refused", unsupported)
		}
	}
}

func TestCapabilitiesReportTheHostsArchitecture(t *testing.T) {
	for _, h := range []host{mac, {arch: "amd64", binary: "qemu-system-x86_64", machine: "q35,accel=kvm", console: "ttyS0"}} {
		p, _ := harness(t, h)
		want := provider.Capabilities{
			Isolation:      provider.IsolationVM,
			Hosting:        provider.HostingSelf,
			MemorySnapshot: false,
			AutoResume:     false,
			MaxLifetime:    0,
			RawTCP:         false,
			Archs:          []string{h.arch},
			MemoryQuota:    "this machine's memory: each sandbox takes 4096 MiB",
		}
		if got := p.Capabilities(); !reflect.DeepEqual(got, want) {
			t.Errorf("Capabilities on %s = %+v, want %+v", h.arch, got, want)
		}
	}
}

func TestNewAppliesDefaultsForThisHost(t *testing.T) {
	dir := t.TempDir()
	p, err := New(Config{Dir: dir, Domain: "local.example.com"})
	if _, ok := hostFor(runtime.GOOS, runtime.GOARCH); !ok {
		if err == nil {
			t.Fatal("New on an unsupported host succeeded")
		}
		return
	}
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if p.cfg.MemoryMiB != 4096 || p.cfg.CPUs != 4 || p.cfg.DiskGiB != 24 || p.cfg.Dir != dir {
		t.Errorf("defaults = %+v", p.cfg)
	}
	if _, err := New(Config{Dir: dir}); err == nil {
		t.Error("New without a domain succeeded")
	}
}

//----//
// TESTS FOR Publish (the golden built from the image key's OCI image)
//----//

func layer(t *testing.T, files map[string]string, links map[string]string) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	for _, name := range slices.Sorted(maps.Keys(files)) {
		_ = w.WriteHeader(&tar.Header{Name: name, Mode: 0o644, Size: int64(len(files[name])), Typeflag: tar.TypeReg, Uid: 0})
		_, _ = w.Write([]byte(files[name]))
	}
	for link, target := range links {
		_ = w.WriteHeader(&tar.Header{Name: link, Linkname: target, Typeflag: tar.TypeSymlink, Mode: 0o777})
	}
	_ = w.Close()
	return buf.Bytes()
}

func pushImage(t *testing.T, repo, tag string, files map[string]string) {
	t.Helper()
	b := layer(t, files, map[string]string{"boot/vmlinuz": "vmlinuz-6.12.0-arm64"})
	l, err := tarball.LayerFromOpener(func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(b)), nil })
	if err != nil {
		t.Fatal(err)
	}
	img, err := mutate.AppendLayers(empty.Image, l)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := name.ParseReference(repo + ":" + tag)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.Write(ref, img); err != nil {
		t.Fatalf("push: %v", err)
	}
}

func publishHarness(t *testing.T, files map[string]string) (*Provider, *fakeHost) {
	t.Helper()
	reg := httptest.NewServer(registry.New(registry.Logger(log.New(io.Discard, "", 0))))
	t.Cleanup(reg.Close)
	p, fake := harness(t, mac)
	p.cfg.Repo = strings.TrimPrefix(reg.URL, "http://") + "/theia"
	pushImage(t, p.cfg.Repo, string(key)+"-arm64", files)
	return p, fake
}

var bootable = map[string]string{
	"boot/vmlinuz-6.12.0-arm64":    "kernel bytes",
	"boot/initrd.img-6.12.0-arm64": "initrd bytes",
	"etc/hostname":                 "sandbox\n",
	"usr/local/bin/sbx-agent":      "agent",
}

func TestPublishBuildsTheGoldenFromTheImage(t *testing.T) {
	p, fake := publishHarness(t, bootable)
	if err := p.Publish(context.Background(), key, "arm64"); err != nil {
		t.Fatalf("Publish: %v", err)
	}
	dir := filepath.Join(p.cfg.Dir, "images", string(key)+"-arm64")
	ran := fake.ran()
	if len(ran) != 2 {
		t.Fatalf("ran %v, want mke2fs then qemu-img convert", ran)
	}
	tmp := filepath.Dir(ran[0][len(ran[0])-1])
	wantMkfs := []string{"mke2fs", "-t", "ext4", "-q", "-F", "-m", "0", "-d", filepath.Join(tmp, "rootfs.tar"), filepath.Join(tmp, "root.ext4")}
	if !reflect.DeepEqual(ran[0], wantMkfs) {
		t.Errorf("mke2fs = %v, want %v", ran[0], wantMkfs)
	}
	wantConvert := []string{"qemu-img", "convert", "-c", "-f", "raw", "-O", "qcow2", filepath.Join(tmp, "root.ext4"), filepath.Join(tmp, "root.qcow2")}
	if !reflect.DeepEqual(ran[1], wantConvert) {
		t.Errorf("qemu-img = %v, want %v", ran[1], wantConvert)
	}
	for _, want := range []string{"boot/vmlinuz-6.12.0-arm64", "boot/vmlinuz", "etc/hostname", "usr/local/bin/sbx-agent"} {
		if !slices.Contains(fake.tarNames, want) {
			t.Errorf("rootfs tarball %v lacks %s", fake.tarNames, want)
		}
	}
	for file, want := range map[string]string{"kernel": "kernel bytes", "initrd": "initrd bytes"} {
		got, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil || string(got) != want {
			t.Errorf("%s = %q, %v; want %q", file, got, err, want)
		}
	}
	entries, _ := os.ReadDir(dir)
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if want := []string{"initrd", "kernel", "manifest.json", "root.qcow2"}; !reflect.DeepEqual(names, want) {
		t.Errorf("golden holds %v, want %v", names, want)
	}
	var manifest struct {
		Key   build.ImageKey    `json:"key"`
		Arch  string            `json:"arch"`
		Files map[string]string `json:"files"`
	}
	raw, _ := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err := json.Unmarshal(raw, &manifest); err != nil {
		t.Fatal(err)
	}
	wantFiles := map[string]string{"root.qcow2": digest([]byte("QFI\xfb golden root")), "kernel": digest([]byte("kernel bytes")), "initrd": digest([]byte("initrd bytes"))}
	if manifest.Key != key || manifest.Arch != "arm64" || !reflect.DeepEqual(manifest.Files, wantFiles) {
		t.Errorf("manifest = %+v", manifest)
	}
	if leftovers, _ := filepath.Glob(filepath.Join(p.cfg.Dir, "images", ".publish-*")); len(leftovers) != 0 {
		t.Errorf("publish left %v behind", leftovers)
	}

	if err := p.Publish(context.Background(), key, "arm64"); err != nil {
		t.Fatalf("second Publish: %v", err)
	}
	if got := len(fake.ran()); got != 2 {
		t.Errorf("second Publish ran %d more commands, want a cache hit", got-2)
	}
}

func TestPublishRefusesAnImageWithoutAKernel(t *testing.T) {
	p, fake := publishHarness(t, map[string]string{"etc/hostname": "sandbox\n", "boot/initrd.img-6.12.0-arm64": "initrd"})
	err := p.Publish(context.Background(), key, "arm64")
	if got := providerError(t, err); !strings.Contains(got.Message, "boot/vmlinuz-") {
		t.Errorf("message = %q, want it to name boot/vmlinuz-", got.Message)
	}
	if len(fake.ran()) != 0 {
		t.Errorf("ran %v for an image without a kernel", fake.ran())
	}
	if entries, _ := os.ReadDir(filepath.Join(p.cfg.Dir, "images")); len(entries) != 0 {
		t.Errorf("images holds %v after a refused publish", entries)
	}
}

func TestPublishNamesAMissingTool(t *testing.T) {
	p, fake := publishHarness(t, bootable)
	fake.fail["mke2fs"] = &exec.Error{Name: "mke2fs", Err: exec.ErrNotFound}
	err := p.Publish(context.Background(), key, "arm64")
	got := providerError(t, err)
	if !errors.Is(err, exec.ErrNotFound) || !strings.Contains(got.Message, "mke2fs") {
		t.Errorf("error = %v, want mke2fs named with exec.ErrNotFound as its cause", err)
	}
}

func TestPublishRefusesAnotherArchitecture(t *testing.T) {
	p, _ := harness(t, mac)
	if got := providerError(t, p.Publish(context.Background(), key, "amd64")); !strings.Contains(got.Message, "arm64") {
		t.Errorf("message = %q", got.Message)
	}
}

//----//
// TESTS FOR Launch (golden check, QEMU command line, readiness and cleanup)
//----//

func TestLaunchRefusesATamperedGolden(t *testing.T) {
	p, fake := harness(t, mac)
	dir := golden(t, p, "arm64")
	if err := os.WriteFile(filepath.Join(dir, "kernel"), []byte("evil"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := p.Launch(context.Background(), theiaOptions(t, "arm64"))
	if got := providerError(t, err); !strings.Contains(got.Message, "kernel") || !strings.Contains(got.Message, "digest") {
		t.Errorf("message = %q, want the kernel's digest named", got.Message)
	}
	if len(fake.ran()) != 0 {
		t.Errorf("ran %v from a tampered golden", fake.ran())
	}
	if ids, _ := p.List(context.Background()); len(ids) != 0 {
		t.Errorf("List = %v after a refused launch", ids)
	}
}

func TestLaunchRefusesAMissingGolden(t *testing.T) {
	p, _ := harness(t, mac)
	_, err := p.Launch(context.Background(), theiaOptions(t, "arm64"))
	if got := providerError(t, err); !strings.Contains(got.Message, "publish") {
		t.Errorf("message = %q, want a hint to publish", got.Message)
	}
}

func TestLaunchBuildsTheQEMUCommandAndWaitsForTheAgent(t *testing.T) {
	x86 := host{arch: "amd64", binary: "qemu-system-x86_64", machine: "q35,accel=kvm", console: "ttyS0"}
	for _, h := range []host{mac, x86} {
		t.Run(h.arch, func(t *testing.T) {
			p, fake := harness(t, h)
			fake.notReady = 3
			gold := golden(t, p, h.arch)
			s, err := p.Launch(context.Background(), theiaOptions(t, h.arch))
			if err != nil {
				t.Fatalf("Launch: %v", err)
			}
			if s.State != provider.StateRunning || s.Image != key || s.Arch != h.arch || len(s.ID) != 12 {
				t.Errorf("Launch = %+v", *s)
			}
			dir := filepath.Join(p.cfg.Dir, s.ID)
			ran := fake.ran()
			if len(ran) != 2 {
				t.Fatalf("ran %v, want qemu-img create then QEMU", ran)
			}
			wantOverlay := []string{"qemu-img", "create", "-q", "-f", "qcow2", "-F", "qcow2", "-b", filepath.Join(gold, "root.qcow2"), filepath.Join(dir, "root.qcow2")}
			if !reflect.DeepEqual(ran[0], wantOverlay) {
				t.Errorf("overlay = %v, want %v", ran[0], wantOverlay)
			}
			var rec struct {
				Forward int `json:"forward"`
			}
			raw, _ := os.ReadFile(filepath.Join(dir, "sandbox.json"))
			_ = json.Unmarshal(raw, &rec)
			vm := fake.vms[0]
			wantQEMU := []string{
				h.binary,
				"-name", "guest=sbx:" + s.ID,
				"-machine", h.machine, "-cpu", "host", "-m", "4096", "-smp", "4",
				"-nodefaults", "-display", "none", "-monitor", "none", "-no-reboot", "-daemonize",
				"-serial", "file:" + filepath.Join(dir, "serial.log"),
				"-qmp", "unix:" + filepath.Join(dir, "qmp.sock") + ",server=on,wait=off",
				"-chardev", "socket,id=qga,path=" + filepath.Join(dir, "qga.sock") + ",server=on,wait=off",
				"-device", "virtio-serial-pci",
				"-device", "virtserialport,chardev=qga,name=org.qemu.guest_agent.0",
				"-kernel", filepath.Join(gold, "kernel"),
				"-initrd", filepath.Join(gold, "initrd"),
				"-append", "root=/dev/vda rw rootwait console=" + h.console,
				"-drive", "file=" + filepath.Join(dir, "root.qcow2") + ",format=qcow2,if=none,id=root",
				"-device", "virtio-blk-pci,drive=root",
				"-drive", "file=fat:ro:" + filepath.Join(dir, "launch") + ",format=raw,if=none,readonly=on,id=launch",
				"-device", "virtio-blk-pci,drive=launch",
				"-netdev", "user,id=net0,ipv6=off,hostfwd=tcp:127.0.0.1:" + strconv.Itoa(rec.Forward) + "-:19080",
				"-device", "virtio-net-pci,netdev=net0",
			}
			if !reflect.DeepEqual(ran[1], wantQEMU) {
				t.Errorf("QEMU =\n%v\nwant\n%v", ran[1], wantQEMU)
			}
			wantLaunch := map[string]any{
				"id": s.ID, "domain": "local.example.com", "agent_token": vm.token,
				"secrets": map[string]any{"WORKOS_API_KEY": "sk_test_x", "WORKOS_CLIENT_ID": "client_x", "WORKOS_M2M_CLIENT_SECRET": "m2m"},
				"env":     map[string]any{"THEIA_ENV": "sandbox"},
			}
			if len(vm.token) < 32 || !reflect.DeepEqual(vm.launch, wantLaunch) {
				t.Errorf("launch config = %v, want %v", vm.launch, wantLaunch)
			}
			for _, private := range []string{dir, filepath.Join(dir, "launch"), filepath.Join(dir, "launch", "launch.json"), filepath.Join(dir, "sandbox.json")} {
				if info, err := os.Stat(private); err != nil || info.Mode().Perm()&0o077 != 0 {
					t.Errorf("%s is not private: %v %v", private, info.Mode(), err)
				}
			}
			if vm.ready.Load() >= 0 {
				t.Errorf("Launch returned before the agent reported ready")
			}
		})
	}
}

func TestLaunchRefusesAnotherArchitecture(t *testing.T) {
	p, _ := harness(t, mac)
	_, err := p.Launch(context.Background(), theiaOptions(t, "amd64"))
	if got := providerError(t, err); !strings.Contains(got.Message, "arm64") {
		t.Errorf("message = %q", got.Message)
	}
}

func TestQEMUStartFailureIsTranslatedWithItsCause(t *testing.T) {
	p, fake := harness(t, mac)
	cause := errors.New("exit status 1")
	fake.fail["qemu-system-aarch64"] = cause
	golden(t, p, "arm64")
	_, err := p.Launch(context.Background(), theiaOptions(t, "arm64"))
	got := providerError(t, err)
	if !errors.Is(err, cause) || got.Op != "launch" || !strings.Contains(got.Message, "simulated failure") {
		t.Errorf("error = %+v, want QEMU's output and its cause", got)
	}
	if entries, _ := filepath.Glob(filepath.Join(p.cfg.Dir, "[0-9a-f]*")); len(entries) != 0 {
		t.Errorf("failed launch left %v behind", entries)
	}
}

func TestLaunchCleansUpWhenTheGuestNeverGetsReady(t *testing.T) {
	p, fake := harness(t, mac)
	fake.notReady = 1 << 30
	p.ready = 50 * time.Millisecond
	golden(t, p, "arm64")
	_, err := p.Launch(context.Background(), theiaOptions(t, "arm64"))
	if got := providerError(t, err); !strings.Contains(got.Message, "not ready") {
		t.Errorf("message = %q", got.Message)
	}
	if got := fake.vms[0].commands(); !slices.Contains(got, "quit") {
		t.Errorf("QMP saw %v, want quit", got)
	}
	if entries, _ := filepath.Glob(filepath.Join(p.cfg.Dir, "[0-9a-f]*")); len(entries) != 0 {
		t.Errorf("failed launch left %v behind", entries)
	}
}

func TestLaunchFailsFastWhenQEMUExits(t *testing.T) {
	p, fake := harness(t, mac)
	fake.notReady = 1 << 30
	golden(t, p, "arm64")
	go func() {
		for {
			fake.mu.Lock()
			n := len(fake.vms)
			fake.mu.Unlock()
			if n > 0 {
				fake.vms[0].kill()
				return
			}
			time.Sleep(time.Millisecond)
		}
	}()
	start := time.Now()
	_, err := p.Launch(context.Background(), theiaOptions(t, "arm64"))
	if got := providerError(t, err); !strings.Contains(got.Message, "QEMU exited") {
		t.Errorf("message = %q", got.Message)
	}
	if time.Since(start) > time.Second {
		t.Errorf("Launch took %s to notice QEMU exited", time.Since(start))
	}
}

//----//
// TESTS FOR Get, List, Suspend, Resume and Terminate (the runtime directory and QMP)
//----//

func TestGetAndListReadTheRuntimeDirectory(t *testing.T) {
	p, fake := harness(t, mac)
	a, b := launch(t, p), launch(t, p)
	ctx := context.Background()
	got, err := p.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	ids := []string{a.ID, b.ID}
	slices.Sort(ids)
	want := []provider.Sandbox{
		{ID: ids[0], State: provider.StateRunning, Image: key, Arch: "arm64"},
		{ID: ids[1], State: provider.StateRunning, Image: key, Arch: "arm64"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("List = %+v, want %+v", got, want)
	}
	fake.vms[0].kill()
	stopped, err := p.Get(ctx, a.ID)
	if err != nil || stopped.State != "stopped" {
		t.Errorf("Get of a VM whose QEMU exited = %+v, %v; want stopped", stopped, err)
	}
	var missing *provider.NotFoundError
	if _, err := p.Get(ctx, "ffffffffffff"); !errors.As(err, &missing) {
		t.Errorf("Get of an unknown id = %v, want NotFoundError", err)
	}
	if _, err := p.Get(ctx, "../images"); !errors.As(err, &missing) {
		t.Errorf("Get of a path = %v, want NotFoundError", err)
	}
}

func TestSuspendAndResumeThroughQMPSetTheClock(t *testing.T) {
	p, fake := harness(t, mac)
	s := launch(t, p)
	ctx := context.Background()
	vm := fake.vms[0]
	if err := p.Suspend(ctx, s.ID); err != nil {
		t.Fatalf("Suspend: %v", err)
	}
	if got, _ := p.Get(ctx, s.ID); got.State != provider.StateSuspended {
		t.Errorf("state after Suspend = %s", got.State)
	}
	before := time.Now().UnixNano()
	if err := p.Resume(ctx, s.ID); err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if got, _ := p.Get(ctx, s.ID); got.State != provider.StateRunning {
		t.Errorf("state after Resume = %s", got.State)
	}
	vm.mu.Lock()
	clock := slices.Clone(vm.clock)
	vm.mu.Unlock()
	if len(clock) != 1 || clock[0] < before || clock[0] > time.Now().UnixNano() {
		t.Errorf("guest clock set to %v, want once to the host's time", clock)
	}
	cmds := vm.commands()
	if !slices.Contains(cmds, "stop") || !slices.Contains(cmds, "cont") || slices.Index(cmds, "stop") > slices.Index(cmds, "cont") {
		t.Errorf("QMP saw %v, want stop then cont", cmds)
	}
}

func TestResumeFailsWhenTheClockCannotBeSet(t *testing.T) {
	p, fake := harness(t, mac)
	s := launch(t, p)
	fake.vms[0].mu.Lock()
	fake.vms[0].clockErr = true
	fake.vms[0].mu.Unlock()
	ctx := context.Background()
	if err := p.Suspend(ctx, s.ID); err != nil {
		t.Fatalf("Suspend: %v", err)
	}
	got := providerError(t, p.Resume(ctx, s.ID))
	if got.Code != "GenericError" || !strings.Contains(got.Message, "settimeofday") {
		t.Errorf("error = %+v, want the guest agent's class and description", got)
	}
}

func TestMonitorOwnershipMismatchIsRefused(t *testing.T) {
	p, fake := harness(t, mac)
	s := launch(t, p)
	fake.vms[0].mu.Lock()
	fake.vms[0].name = "sbx:someoneelse"
	fake.vms[0].mu.Unlock()
	got := providerError(t, p.Suspend(context.Background(), s.ID))
	if !strings.Contains(got.Message, "sbx:someoneelse") {
		t.Errorf("message = %q", got.Message)
	}
	if slices.Contains(fake.vms[0].commands(), "stop") {
		t.Error("stopped a VM the monitor did not name as this sandbox")
	}
}

func TestSuspendOfAStoppedVMIsRefused(t *testing.T) {
	p, fake := harness(t, mac)
	s := launch(t, p)
	fake.vms[0].kill()
	if got := providerError(t, p.Suspend(context.Background(), s.ID)); !strings.Contains(got.Message, "not running") {
		t.Errorf("message = %q", got.Message)
	}
}

func TestTerminateIsIdempotentAndCleansUp(t *testing.T) {
	p, fake := harness(t, mac)
	s := launch(t, p)
	ctx := context.Background()
	if err := p.Terminate(ctx, s.ID); err != nil {
		t.Fatalf("Terminate: %v", err)
	}
	if got := fake.vms[0].commands(); got[len(got)-1] != "quit" {
		t.Errorf("QMP saw %v, want quit last", got)
	}
	if _, err := os.Stat(filepath.Join(p.cfg.Dir, s.ID)); !os.IsNotExist(err) {
		t.Errorf("runtime directory remains: %v", err)
	}
	if _, err := os.Stat(filepath.Join(p.cfg.Dir, "images", string(key)+"-arm64", "root.qcow2")); err != nil {
		t.Errorf("Terminate touched the golden: %v", err)
	}
	if err := p.Terminate(ctx, s.ID); err != nil {
		t.Errorf("second Terminate: %v", err)
	}
	var missing *provider.NotFoundError
	if _, err := p.Get(ctx, s.ID); !errors.As(err, &missing) {
		t.Errorf("Get after Terminate = %v", err)
	}
}

func TestTerminateCleansUpAStoppedVM(t *testing.T) {
	p, fake := harness(t, mac)
	s := launch(t, p)
	fake.vms[0].kill()
	if err := p.Terminate(context.Background(), s.ID); err != nil {
		t.Fatalf("Terminate: %v", err)
	}
	if _, err := os.Stat(filepath.Join(p.cfg.Dir, s.ID)); !os.IsNotExist(err) {
		t.Errorf("runtime directory remains: %v", err)
	}
}

//----//
// TESTS FOR Exec, Logs and Route (the guest agent through the loopback forward)
//----//

func TestExecLogsAndRouteThroughTheAgent(t *testing.T) {
	p, fake := harness(t, mac)
	s := launch(t, p)
	ctx := context.Background()
	vm := fake.vms[0]

	var stdout, stderr bytes.Buffer
	code, err := p.Exec(ctx, s.ID, []string{"psql", "-c", "select 1"}, map[string]string{"PGUSER": "theia"}, &stdout, &stderr)
	if err != nil || code != 3 || stdout.String() != "hello world\n" || stderr.String() != "warn\n" {
		t.Errorf("Exec = %d, %v, %q, %q", code, err, stdout.String(), stderr.String())
	}
	if got := vm.execs[0]; !reflect.DeepEqual(got["command"], []any{"psql", "-c", "select 1"}) {
		t.Errorf("agent got %v", got)
	}

	var logs bytes.Buffer
	if err := p.Logs(ctx, s.ID, "chrome", false, &logs); err != nil || logs.String() != "started\ndevtools on 9222\n" {
		t.Errorf("Logs = %q, %v", logs.String(), err)
	}
	got := providerError(t, p.Logs(ctx, s.ID, "nope", false, &logs))
	if got.Op != "logs" || got.ID != s.ID {
		t.Errorf("unknown service error = %+v", got)
	}

	route, err := p.Route(ctx, s.ID, 8883)
	if err != nil {
		t.Fatalf("Route: %v", err)
	}
	var rec struct {
		Forward int `json:"forward"`
	}
	raw, _ := os.ReadFile(filepath.Join(p.cfg.Dir, s.ID, "sandbox.json"))
	_ = json.Unmarshal(raw, &rec)
	if want := fmt.Sprintf("ws://127.0.0.1:%d/tcp/8883", rec.Forward); route.Endpoint != want || route.Header.Get("X-Sbx-Agent-Token") != vm.token {
		t.Errorf("Route = %+v, want %s with the agent token", route, want)
	}

	var missing *provider.NotFoundError
	if _, err := p.Route(ctx, "ffffffffffff", 8883); !errors.As(err, &missing) {
		t.Errorf("Route of an unknown id = %v", err)
	}
	if _, err := p.Exec(ctx, "ffffffffffff", []string{"true"}, nil, io.Discard, io.Discard); !errors.As(err, &missing) {
		t.Errorf("Exec of an unknown id = %v", err)
	}
}

func TestTheInterfaceRunsLaunchToTerminate(t *testing.T) {
	p, _ := harness(t, mac)
	golden(t, p, "arm64")
	var sbx provider.Provider = p
	ctx := context.Background()
	s, err := sbx.Launch(ctx, theiaOptions(t, "arm64"))
	if err != nil {
		t.Fatalf("Launch: %v", err)
	}
	resolve := provider.Resolver(sbx, theiaOptions(t, "arm64").Spec, "local.example.com")
	route, err := resolve(ctx, "device-"+s.ID+".local.example.com", 8443)
	if err != nil || !strings.HasSuffix(route.Endpoint, "/tcp/4443") {
		t.Errorf("resolve device port = %+v, %v", route, err)
	}
	for _, step := range []func(context.Context, string) error{sbx.Suspend, sbx.Resume, sbx.Terminate} {
		if err := step(ctx, s.ID); err != nil {
			t.Fatalf("lifecycle step: %v", err)
		}
	}
	if list, err := sbx.List(ctx); err != nil || len(list) != 0 {
		t.Errorf("List after Terminate = %v, %v", list, err)
	}
}

//----//
// TESTS FOR execute (the real host tool seam)
//----//

func TestHostToolFailureKeepsItsOutputAndCause(t *testing.T) {
	p, _ := harness(t, mac)
	p.run = execute
	err := p.tool(context.Background(), "publish", "", "sh", "-c", "echo 'mke2fs: tarball input unsupported' >&2; exit 3")
	var exit *exec.ExitError
	if got := providerError(t, err); !errors.As(err, &exit) || exit.ExitCode() != 3 || !strings.Contains(got.Message, "tarball input unsupported") {
		t.Errorf("error = %+v, want the tool's output with its exit status as the cause", got)
	}
	err = p.tool(context.Background(), "publish", "", "sbx-no-such-tool")
	if got := providerError(t, err); !errors.Is(err, exec.ErrNotFound) || !strings.Contains(got.Message, "sbx-no-such-tool") {
		t.Errorf("error = %+v, want the missing tool named", got)
	}
}
