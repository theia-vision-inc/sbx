package build_test

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/theia-vision-inc/sbx/build"
	"github.com/theia-vision-inc/sbx/spec"
)

const (
	postgres = "docker.io/library/postgres@sha256:c935aff069a7bbe5c286411a08e9678850d79be7848b190a0e4637b266478626"
	lambda   = "public.ecr.aws/lambda/python@sha256:f99d1050f745ce3a25f34a449147e9caf0b898d092f6ee2e3d7714a6ec270300"
	floci    = "ghcr.io/floci/floci@sha256:0000000000000000000000000000000000000000000000000000000000000001"
)

func project(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "project")
	for path, body := range files {
		writeFile(t, filepath.Join(dir, path), body)
	}
	return dir
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func demoProject(t *testing.T) string {
	t.Helper()
	return project(t, map[string]string{
		"Dockerfile":     "FROM scratch\nCOPY app /app\n",
		"Dockerfile.alt": "FROM scratch\nCOPY app /app\n",
		"app/main.go":    "package main\n",
		"app/go.sum":     "lock\n",
		".dockerignore":  "tmp\n",
	})
}

func demoSpec() *spec.Spec {
	return &spec.Spec{
		Name:  "demo",
		Image: spec.Image{Dockerfile: "Dockerfile", Pull: []string{postgres, lambda}},
		Services: map[string]spec.Service{
			"floci": {Image: floci},
			"web":   {Command: []string{"./web"}},
		},
		Ready: []string{"true"},
	}
}

func keyOf(t *testing.T, dir string, s *spec.Spec) build.ImageKey {
	t.Helper()
	key, err := build.Builder{}.Build(context.Background(), dir, s, nil)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	return key
}

func newRegistry(t *testing.T) string {
	t.Helper()
	server := httptest.NewServer(registry.New(registry.Logger(log.New(io.Discard, "", 0))))
	t.Cleanup(server.Close)
	return strings.TrimPrefix(server.URL, "http://") + "/sbx/demo"
}

func push(t *testing.T, ref string) {
	t.Helper()
	tag, err := name.ParseReference(ref)
	if err != nil {
		t.Fatal(err)
	}
	img, err := random.Image(64, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.Write(tag, img); err != nil {
		t.Fatal(err)
	}
}

// fakeCLI records every command line and, like a real build, pushes an image to the tag it names.
type fakeCLI struct {
	t     *testing.T
	calls [][]string
}

func (f *fakeCLI) run(_ context.Context, args []string) error {
	f.calls = append(f.calls, args)
	for i, arg := range args {
		if arg == "--tag" || arg == "--image-name" {
			push(f.t, args[i+1])
		}
	}
	return nil
}

func builder(t *testing.T) (build.Builder, *fakeCLI) {
	t.Helper()
	cli := &fakeCLI{t: t}
	return build.Builder{Repo: newRegistry(t), CLI: cli.run}, cli
}

func platforms(calls [][]string) []string {
	var out []string
	for _, call := range calls {
		if i := slices.Index(call, "--platform"); i >= 0 {
			out = append(out, call[i+1])
		}
	}
	return out
}

//----//
// TESTS FOR Builder.Build (the image key)
//----//

func TestBuildKeyIsStable(t *testing.T) {
	dir := demoProject(t)
	first := keyOf(t, dir, demoSpec())
	if len(first) != 64 {
		t.Fatalf("key = %q, want 64 hex characters", first)
	}
	if again := keyOf(t, dir, demoSpec()); again != first {
		t.Errorf("same inputs gave %s then %s", first, again)
	}
	reordered := demoSpec()
	reordered.Image.Pull = []string{lambda, postgres}
	if got := keyOf(t, dir, reordered); got != first {
		t.Errorf("reordered pull list changed the key: %s, want %s", got, first)
	}
	if got := keyOf(t, demoProject(t), demoSpec()); got != first {
		t.Errorf("the same project in another directory changed the key: %s, want %s", got, first)
	}
}

func TestBuildKeyChanges(t *testing.T) {
	cases := map[string]func(t *testing.T, dir string, s *spec.Spec){
		"context file content": func(t *testing.T, dir string, _ *spec.Spec) {
			writeFile(t, filepath.Join(dir, "app/main.go"), "package main // changed\n")
		},
		"new context file": func(t *testing.T, dir string, _ *spec.Spec) {
			writeFile(t, filepath.Join(dir, "app/extra.go"), "package main\n")
		},
		"lockfile": func(t *testing.T, dir string, _ *spec.Spec) {
			writeFile(t, filepath.Join(dir, "app/go.sum"), "lock 2\n")
		},
		"file mode": func(t *testing.T, dir string, _ *spec.Spec) {
			if err := os.Chmod(filepath.Join(dir, "app/main.go"), 0o755); err != nil {
				t.Fatal(err)
			}
		},
		"dockerfile": func(t *testing.T, dir string, _ *spec.Spec) {
			writeFile(t, filepath.Join(dir, "Dockerfile"), "FROM scratch\nCOPY app /srv\n")
		},
		"ignore file": func(t *testing.T, dir string, _ *spec.Spec) {
			writeFile(t, filepath.Join(dir, ".dockerignore"), "tmp\nother\n")
		},
		"pinned pull image": func(t *testing.T, _ string, s *spec.Spec) {
			s.Image.Pull[0] = strings.Replace(postgres, "c935", "d935", 1)
		},
		"pinned service image": func(t *testing.T, _ string, s *spec.Spec) {
			s.Services["floci"] = spec.Service{Image: strings.Replace(floci, "0001", "0002", 1)}
		},
		"image section": func(t *testing.T, _ string, s *spec.Spec) {
			s.Image.Dockerfile = "Dockerfile.alt"
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			dir := demoProject(t)
			before := keyOf(t, dir, demoSpec())
			s := demoSpec()
			change(t, dir, s)
			if after := keyOf(t, dir, s); after == before {
				t.Errorf("key did not change: %s", after)
			}
		})
	}
}

func TestBuildKeyFollowsSymlinkTargets(t *testing.T) {
	dir := demoProject(t)
	link := filepath.Join(dir, "app/current")
	if err := os.Symlink("main.go", link); err != nil {
		t.Fatal(err)
	}
	before := keyOf(t, dir, demoSpec())
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("go.sum", link); err != nil {
		t.Fatal(err)
	}
	if after := keyOf(t, dir, demoSpec()); after == before {
		t.Errorf("retargeted symlink kept key %s", after)
	}
}

func TestBuildKeyFollowsASymlinkedProjectDirectory(t *testing.T) {
	dir := demoProject(t)
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	if got, want := keyOf(t, link, demoSpec()), keyOf(t, dir, demoSpec()); got != want {
		t.Errorf("key through the symlink = %s, want the project's %s", got, want)
	}
}

func TestBuildKeyIgnoresFilesOutsideTheContext(t *testing.T) {
	cases := map[string]func(t *testing.T, dir string){
		"ignored file": func(t *testing.T, dir string) {
			writeFile(t, filepath.Join(dir, "tmp/cache.bin"), "scratch")
		},
		"file in an ignored directory": func(t *testing.T, dir string) {
			writeFile(t, filepath.Join(dir, "tmp/deep/cache.bin"), "scratch")
		},
		"file beside the project": func(t *testing.T, dir string) {
			writeFile(t, filepath.Join(filepath.Dir(dir), "notes.txt"), "outside")
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			dir := demoProject(t)
			before := keyOf(t, dir, demoSpec())
			change(t, dir)
			if after := keyOf(t, dir, demoSpec()); after != before {
				t.Errorf("key changed from %s to %s", before, after)
			}
		})
	}
}

func TestBuildKeyHonoursIgnoreExceptions(t *testing.T) {
	dir := demoProject(t)
	writeFile(t, filepath.Join(dir, ".dockerignore"), "tmp\n!tmp/keep\n")
	before := keyOf(t, dir, demoSpec())
	writeFile(t, filepath.Join(dir, "tmp/drop"), "scratch")
	if after := keyOf(t, dir, demoSpec()); after != before {
		t.Errorf("ignored tmp/drop changed the key")
	}
	writeFile(t, filepath.Join(dir, "tmp/keep"), "kept")
	if after := keyOf(t, dir, demoSpec()); after == before {
		t.Errorf("tmp/keep, excepted from the ignore, did not change the key")
	}
}

func TestBuildKeyPrefersTheDockerfilesOwnIgnoreFile(t *testing.T) {
	dir := demoProject(t)
	writeFile(t, filepath.Join(dir, "Dockerfile.dockerignore"), "app/go.sum\n")
	before := keyOf(t, dir, demoSpec())
	writeFile(t, filepath.Join(dir, "app/go.sum"), "lock 2\n")
	if after := keyOf(t, dir, demoSpec()); after != before {
		t.Errorf("a file Dockerfile.dockerignore ignores changed the key")
	}
	writeFile(t, filepath.Join(dir, "tmp/cache.bin"), "scratch")
	if after := keyOf(t, dir, demoSpec()); after == before {
		t.Errorf("the root .dockerignore applied although Dockerfile.dockerignore exists")
	}
}

//----//
// TESTS FOR Builder.Build (cache and command lines)
//----//

func TestBuildMissRunsBuildx(t *testing.T) {
	b, cli := builder(t)
	dir := demoProject(t)
	key, err := b.Build(context.Background(), dir, demoSpec(), []string{"arm64"})
	if err != nil {
		t.Fatal(err)
	}
	cache := b.Repo + ":cache-demo-arm64"
	want := [][]string{{
		"docker", "buildx", "build",
		"--platform", "linux/arm64",
		"--file", filepath.Join(dir, "Dockerfile"),
		"--tag", b.Repo + ":" + string(key) + "-arm64",
		"--push",
		"--cache-from", "type=registry,ref=" + cache,
		"--cache-to", "type=registry,ref=" + cache + ",mode=max",
		dir,
	}}
	if !slices.EqualFunc(cli.calls, want, slices.Equal) {
		t.Errorf("calls = %q\nwant  %q", cli.calls, want)
	}
}

func TestBuildUnchangedSpecIsAFullCacheHit(t *testing.T) {
	b, cli := builder(t)
	dir := demoProject(t)
	first, err := b.Build(context.Background(), dir, demoSpec(), []string{"amd64"})
	if err != nil {
		t.Fatal(err)
	}
	cli.calls = nil
	again, err := b.Build(context.Background(), dir, demoSpec(), []string{"amd64", "arm64"})
	if err != nil {
		t.Fatal(err)
	}
	if got := platforms(cli.calls); again != first || !slices.Equal(got, []string{"linux/arm64"}) {
		t.Fatalf("adding arm64: key %s (want %s), built %v (want only linux/arm64)", again, first, got)
	}
	cli.calls = nil
	if _, err := b.Build(context.Background(), dir, demoSpec(), []string{"amd64", "arm64"}); err != nil {
		t.Fatal(err)
	}
	if len(cli.calls) != 0 {
		t.Errorf("unchanged rebuild ran %q, want nothing", cli.calls)
	}
}

func TestBuildCodeChangeRebuildsFromTheSameLayerCache(t *testing.T) {
	b, cli := builder(t)
	dir := demoProject(t)
	first, err := b.Build(context.Background(), dir, demoSpec(), []string{"arm64"})
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "app/main.go"), "package main // changed\n")
	second, err := b.Build(context.Background(), dir, demoSpec(), []string{"arm64"})
	if err != nil {
		t.Fatal(err)
	}
	if second == first || len(cli.calls) != 2 {
		t.Fatalf("keys %s, %s; calls %d, want a new key and a second build", first, second, len(cli.calls))
	}
	cacheFrom := func(call []string) string { return call[slices.Index(call, "--cache-from")+1] }
	if a, b := cacheFrom(cli.calls[0]), cacheFrom(cli.calls[1]); a != b {
		t.Errorf("the rebuild reads layer cache %s, the first build wrote %s", b, a)
	}
}

func TestBuildWithS3LayerCache(t *testing.T) {
	b, cli := builder(t)
	b.S3 = &build.S3Cache{Bucket: "sbx-cache", Region: "us-east-1"}
	if _, err := b.Build(context.Background(), demoProject(t), demoSpec(), []string{"amd64"}); err != nil {
		t.Fatal(err)
	}
	call := cli.calls[0]
	from := call[slices.Index(call, "--cache-from")+1]
	to := call[slices.Index(call, "--cache-to")+1]
	if want := "type=s3,region=us-east-1,bucket=sbx-cache,name=demo-amd64"; from != want || to != want+",mode=max" {
		t.Errorf("cache-from %q, cache-to %q; want %q (+mode=max)", from, to, want)
	}
}

func TestBuildDevcontainerRunsTheDevcontainerCLI(t *testing.T) {
	b, cli := builder(t)
	dir := project(t, map[string]string{
		".devcontainer/devcontainer.json": `{"image": "mcr.microsoft.com/devcontainers/base@sha256:` + strings.Repeat("a", 64) + `"}`,
		"src/app.py":                      "print()\n",
	})
	s := demoSpec()
	s.Image = spec.Image{Devcontainer: ".devcontainer/devcontainer.json"}
	key, err := b.Build(context.Background(), dir, s, []string{"amd64"})
	if err != nil {
		t.Fatal(err)
	}
	cache := b.Repo + ":cache-demo-amd64"
	want := [][]string{{
		"devcontainer", "build",
		"--workspace-folder", dir,
		"--config", filepath.Join(dir, ".devcontainer/devcontainer.json"),
		"--image-name", b.Repo + ":" + string(key) + "-amd64",
		"--platform", "linux/amd64",
		"--push",
		"--cache-from", "type=registry,ref=" + cache,
		"--cache-to", "type=registry,ref=" + cache + ",mode=max",
	}}
	if !slices.EqualFunc(cli.calls, want, slices.Equal) {
		t.Errorf("calls = %q\nwant  %q", cli.calls, want)
	}
	writeFile(t, filepath.Join(dir, ".devcontainer/devcontainer.json"), `{"image": "other"}`)
	if keyOf(t, dir, s) == key {
		t.Errorf("a changed devcontainer.json kept the key")
	}
}

func TestBuildDeniedHeadOnANewRepositoryIsAMiss(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			var created atomic.Bool
			inner := registry.New(registry.Logger(log.New(io.Discard, "", 0)))
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !created.Load() && strings.Contains(r.URL.Path, "/manifests/") {
					w.WriteHeader(status)
					return
				}
				inner.ServeHTTP(w, r)
			}))
			t.Cleanup(server.Close)
			b, cli := builder(t)
			b.Repo = strings.TrimPrefix(server.URL, "http://") + "/sbx/new"
			b.CLI = func(ctx context.Context, args []string) error {
				created.Store(true)
				return cli.run(ctx, args)
			}
			if _, err := b.Build(context.Background(), demoProject(t), demoSpec(), []string{"amd64"}); err != nil {
				t.Fatalf("Build: %v", err)
			}
			if len(cli.calls) != 1 {
				t.Errorf("calls = %q, want one build", cli.calls)
			}
		})
	}
}

//----//
// TESTS FOR Builder.Built (which architectures the registry holds)
//----//

func TestBuiltReportsOnlyTheArchitecturesPushed(t *testing.T) {
	b, _ := builder(t)
	key := keyOf(t, demoProject(t), demoSpec())
	push(t, b.Repo+":"+string(key)+"-arm64")
	for arch, want := range map[string]bool{"arm64": true, "amd64": false} {
		if got, err := b.Built(context.Background(), key, arch); err != nil || got != want {
			t.Errorf("Built(%s) = %v, %v; want %v", arch, got, err, want)
		}
	}
	b.Repo = "Not A Repo"
	_, err := b.Built(context.Background(), key, "arm64")
	var got *build.RegistryError
	if !errors.As(err, &got) || got.Err == nil {
		t.Errorf("Built on an invalid repository = %v; want a *RegistryError with its cause", err)
	}
}

//----//
// TESTS FOR Builder.Build (errors)
//----//

func TestBuildThatPushesNothingIsACLIError(t *testing.T) {
	b, _ := builder(t)
	var ran []string
	b.CLI = func(_ context.Context, args []string) error {
		ran = args
		return nil
	}
	_, err := b.Build(context.Background(), demoProject(t), demoSpec(), []string{"amd64"})
	var got *build.CLIError
	if !errors.As(err, &got) || got.Err == nil || !slices.Equal(got.Args, ran) {
		t.Fatalf("Build error = %v, want a *CLIError naming the command that pushed nothing", err)
	}
}

func TestBuildInvalidIgnorePatternIsAnIgnoreFileError(t *testing.T) {
	for _, pattern := range []string{"[a-", "[z-a]"} {
		t.Run(pattern, func(t *testing.T) {
			dir := demoProject(t)
			file := filepath.Join(dir, ".dockerignore")
			writeFile(t, file, pattern+"\n")
			_, err := build.Builder{}.Build(context.Background(), dir, demoSpec(), nil)
			var got *build.IgnoreFileError
			if !errors.As(err, &got) || got.File != file || got.Err == nil {
				t.Fatalf("Build error = %v, want an *IgnoreFileError naming %s with its cause", err, file)
			}
		})
	}
}

func TestBuildRegistryFailureIsARegistryError(t *testing.T) {
	closed := httptest.NewServer(registry.New())
	closed.Close()
	cases := map[string]string{
		"unreachable registry": strings.TrimPrefix(closed.URL, "http://") + "/sbx/demo",
		"invalid repository":   "Not A Repo",
	}
	for name, repo := range cases {
		t.Run(name, func(t *testing.T) {
			b, cli := builder(t)
			b.Repo = repo
			_, err := b.Build(context.Background(), demoProject(t), demoSpec(), []string{"amd64"})
			var got *build.RegistryError
			if !errors.As(err, &got) || got.Err == nil {
				t.Fatalf("Build error = %v, want a *RegistryError with its cause", err)
			}
			if len(cli.calls) != 0 {
				t.Errorf("built %q despite the registry failure", cli.calls)
			}
		})
	}
}

//----//
// TESTS FOR Exec (the vendor CLI seam)
//----//

func TestExec(t *testing.T) {
	if err := build.Exec(context.Background(), []string{"sh", "-c", "exit 0"}); err != nil {
		t.Fatalf("Exec: %v", err)
	}
	failed := []string{"sh", "-c", "exit 3"}
	err := build.Exec(context.Background(), failed)
	var cliErr *build.CLIError
	var exitErr *exec.ExitError
	if !errors.As(err, &cliErr) || !slices.Equal(cliErr.Args, failed) || !errors.As(err, &exitErr) || exitErr.ExitCode() != 3 {
		t.Errorf("Exec error = %#v, want a *CLIError naming its command and wrapping exit status 3", err)
	}
	err = build.Exec(context.Background(), []string{"sbx-no-such-cli", "build"})
	if !errors.As(err, &cliErr) || !errors.Is(err, exec.ErrNotFound) {
		t.Errorf("Exec error = %#v, want a *CLIError wrapping exec.ErrNotFound", err)
	}
}
