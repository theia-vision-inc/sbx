package build_test

import (
	"archive/tar"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/google/go-containerregistry/pkg/v1/types"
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
		"sbx.toml":       "name = \"demo\"\n",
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
		Image: spec.Image{Dockerfile: "Dockerfile"},
		Services: map[string]spec.Service{
			"floci": {Image: floci},
			"web":   {Command: []string{"./web"}},
		},
		Ready: []string{"true"},
	}
}

// agents writes an sbx-agent binary per architecture, with the same content on every call, and returns the paths.
func agents(t *testing.T) map[string]string {
	t.Helper()
	dir := t.TempDir()
	paths := map[string]string{}
	for _, arch := range []string{"arm64", "amd64"} {
		paths[arch] = filepath.Join(dir, "sbx-agent-"+arch)
		writeFile(t, paths[arch], "agent for "+arch+"\n")
	}
	return paths
}

func specFile(dir string) string { return filepath.Join(dir, "sbx.toml") }

func keyOf(t *testing.T, dir string, s *spec.Spec) build.ImageKey {
	t.Helper()
	key, _, err := build.Builder{Agent: agents(t)}.Build(context.Background(), specFile(dir), s, nil)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	return key
}

func newRegistry(t *testing.T) string {
	t.Helper()
	return serveRegistry(t, func(h http.Handler) http.Handler { return h })
}

// serveRegistry serves an in-process registry behind wrap and returns a repository in it.
func serveRegistry(t *testing.T, wrap func(http.Handler) http.Handler) string {
	t.Helper()
	server := httptest.NewServer(wrap(registry.New(registry.Logger(log.New(io.Discard, "", 0)))))
	t.Cleanup(server.Close)
	return strings.TrimPrefix(server.URL, "http://") + "/sbx/demo"
}

// userImage is what a user's Dockerfile builds: two layers and an entrypoint, command and environment of its own.
func userImage(t *testing.T) v1.Image {
	t.Helper()
	img, err := random.Image(64, 2)
	if err != nil {
		t.Fatal(err)
	}
	img, err = mutate.Config(img, v1.Config{Entrypoint: []string{"/init"}, Cmd: []string{"serve"}, Env: []string{"APP=1"}, User: "node"})
	if err != nil {
		t.Fatal(err)
	}
	return img
}

func push(t *testing.T, ref string) {
	t.Helper()
	tag, err := name.ParseReference(ref)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.Write(tag, userImage(t)); err != nil {
		t.Fatal(err)
	}
}

// pushIndex pushes what buildx pushes by default: an OCI index holding a provenance attestation and the platform's image.
func pushIndex(t *testing.T, ref, arch string) {
	t.Helper()
	tag, err := name.ParseReference(ref)
	if err != nil {
		t.Fatal(err)
	}
	attestation, err := random.Image(16, 1)
	if err != nil {
		t.Fatal(err)
	}
	oci := func(img v1.Image) v1.Image {
		return mutate.ConfigMediaType(mutate.MediaType(img, types.OCIManifestSchema1), types.OCIConfigJSON)
	}
	index := mutate.IndexMediaType(mutate.AppendManifests(empty.Index,
		mutate.IndexAddendum{Add: oci(attestation), Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "unknown", Architecture: "unknown"}}},
		mutate.IndexAddendum{Add: oci(userImage(t)), Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: arch, Variant: "v8"}}},
	), types.OCIImageIndex)
	if err := remote.WriteIndex(tag, index); err != nil {
		t.Fatal(err)
	}
}

// fakeCLI records every command line and, like a real build, pushes an image to the tag it names, as an index when index is set.
type fakeCLI struct {
	t     *testing.T
	index bool
	calls [][]string
}

func (f *fakeCLI) run(_ context.Context, args []string) error {
	f.calls = append(f.calls, args)
	if f.index {
		pushIndex(f.t, pushedTag(args), strings.TrimPrefix(args[slices.Index(args, "--platform")+1], "linux/"))
	} else {
		push(f.t, pushedTag(args))
	}
	return nil
}

func builder(t *testing.T) (build.Builder, *fakeCLI) {
	t.Helper()
	cli := &fakeCLI{t: t}
	return build.Builder{Repo: newRegistry(t), CLI: cli.run, Agent: agents(t)}, cli
}

// baseTag is the tag the first build pushed the user's image to, failing unless it is <repo>:<base key>-<arch>-base.
func baseTag(t *testing.T, repo string, calls [][]string, arch string) string {
	t.Helper()
	if len(calls) == 0 {
		t.Fatal("no build ran")
	}
	tag := pushedTag(calls[0])
	if !regexp.MustCompile("^" + regexp.QuoteMeta(repo) + ":[0-9a-f]{64}-" + arch + "-base$").MatchString(tag) {
		t.Fatalf("the user image went to %q; want %s:<base key>-%s-base", tag, repo, arch)
	}
	return tag
}

// pushedTag is the tag a build command line pushes the user's image to.
func pushedTag(call []string) string {
	for i, arg := range call {
		if arg == "--tag" || arg == "--image-name" {
			return call[i+1]
		}
	}
	return ""
}

func image(t *testing.T, ref string) v1.Image {
	t.Helper()
	tag, err := name.ParseReference(ref)
	if err != nil {
		t.Fatal(err)
	}
	img, err := remote.Image(tag, remote.WithPlatform(v1.Platform{OS: "linux", Architecture: "arm64"}))
	if err != nil {
		t.Fatalf("pull %s: %v", ref, err)
	}
	return img
}

type layerFile struct {
	Mode int64
	Body string
}

// layerFiles reads every entry of a layer, keyed by its path.
func layerFiles(t *testing.T, layer v1.Layer) map[string]layerFile {
	t.Helper()
	rc, err := layer.Uncompressed()
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	files := map[string]layerFile{}
	tr := tar.NewReader(rc)
	for {
		header, err := tr.Next()
		if err == io.EOF {
			return files
		}
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		files[header.Name] = layerFile{Mode: header.Mode, Body: string(body)}
	}
}

func layerDigests(t *testing.T, img v1.Image) []v1.Hash {
	t.Helper()
	layers, err := img.Layers()
	if err != nil {
		t.Fatal(err)
	}
	var out []v1.Hash
	for _, layer := range layers {
		digest, err := layer.Digest()
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, digest)
	}
	return out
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

func pullingSpec(refs ...string) *spec.Spec {
	s := demoSpec()
	s.Image.Pull = refs
	return s
}

func TestBuildKeyIsStable(t *testing.T) {
	dir := demoProject(t)
	first := keyOf(t, dir, pullingSpec(postgres, lambda))
	if len(first) != 64 {
		t.Fatalf("key = %q, want 64 hex characters", first)
	}
	if again := keyOf(t, dir, pullingSpec(postgres, lambda)); again != first {
		t.Errorf("same inputs gave %s then %s", first, again)
	}
	if got := keyOf(t, dir, pullingSpec(lambda, postgres)); got != first {
		t.Errorf("reordered pull list changed the key: %s, want %s", got, first)
	}
	if got := keyOf(t, demoProject(t), pullingSpec(postgres, lambda)); got != first {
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
			before := keyOf(t, dir, pullingSpec(postgres, lambda))
			s := pullingSpec(postgres, lambda)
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
	if _, _, err := b.Build(context.Background(), specFile(dir), demoSpec(), []string{"arm64"}); err != nil {
		t.Fatal(err)
	}
	cache := b.Repo + ":cache-demo-arm64"
	want := [][]string{{
		"docker", "buildx", "build",
		"--platform", "linux/arm64",
		"--file", filepath.Join(dir, "Dockerfile"),
		"--tag", baseTag(t, b.Repo, cli.calls, "arm64"),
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
	var writes atomic.Int32
	b, cli := builder(t)
	b.Repo = serveRegistry(t, func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodHead && r.Method != http.MethodGet {
				writes.Add(1)
			}
			h.ServeHTTP(w, r)
		})
	})
	dir := demoProject(t)
	first, built, err := b.Build(context.Background(), specFile(dir), demoSpec(), []string{"amd64"})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(built, []string{"amd64"}) {
		t.Fatalf("first build reports built %v; want [amd64]", built)
	}
	cli.calls = nil
	again, built, err := b.Build(context.Background(), specFile(dir), demoSpec(), []string{"amd64", "arm64"})
	if err != nil {
		t.Fatal(err)
	}
	if got := platforms(cli.calls); again != first || !slices.Equal(got, []string{"linux/arm64"}) || !slices.Equal(built, []string{"arm64"}) {
		t.Fatalf("adding arm64: key %s (want %s), built %v reported %v (want only linux/arm64)", again, first, got, built)
	}
	cli.calls = nil
	before := writes.Load()
	_, built, err = b.Build(context.Background(), specFile(dir), demoSpec(), []string{"amd64", "arm64"})
	if err != nil {
		t.Fatal(err)
	}
	if len(cli.calls) != 0 || writes.Load() != before || built == nil || len(built) != 0 {
		t.Errorf("unchanged rebuild ran %q, wrote to the registry %d times and reports built %#v; want nothing and an empty list", cli.calls, writes.Load()-before, built)
	}
}

func TestBuildCodeChangeRebuildsFromTheSameLayerCache(t *testing.T) {
	b, cli := builder(t)
	dir := demoProject(t)
	first, _, err := b.Build(context.Background(), specFile(dir), demoSpec(), []string{"arm64"})
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "app/main.go"), "package main // changed\n")
	second, _, err := b.Build(context.Background(), specFile(dir), demoSpec(), []string{"arm64"})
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
	if _, _, err := b.Build(context.Background(), specFile(demoProject(t)), demoSpec(), []string{"amd64"}); err != nil {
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
		"sbx.toml":                        "name = \"demo\"\n",
	})
	s := demoSpec()
	s.Image = spec.Image{Devcontainer: ".devcontainer/devcontainer.json"}
	key, _, err := b.Build(context.Background(), specFile(dir), s, []string{"amd64"})
	if err != nil {
		t.Fatal(err)
	}
	cache := b.Repo + ":cache-demo-amd64"
	want := [][]string{{
		"devcontainer", "build",
		"--workspace-folder", dir,
		"--config", filepath.Join(dir, ".devcontainer/devcontainer.json"),
		"--image-name", baseTag(t, b.Repo, cli.calls, "amd64"),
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

func TestRegistryErrorPositionalLiteral(t *testing.T) {
	cause := &transport.Error{StatusCode: http.StatusForbidden}
	err := &build.RegistryError{"registry.example.com/sbx/demo:latest", cause}
	if err.Unwrap() != cause || !strings.Contains(err.Error(), "log in to registry.example.com") || !strings.Contains(err.Error(), "push permissions for writes") {
		t.Errorf("RegistryError = %v; want the original cause with registry login and push permission advice", err)
	}
}

func TestBuildDeniedHeadIsAMissOnlyBeforePush(t *testing.T) {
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
			_, err := b.Built(context.Background(), "demo", "arm64")
			var regErr *build.RegistryError
			var cause *transport.Error
			if !errors.As(err, &regErr) || regErr.Ref != b.Repo+":demo-arm64" || !errors.As(err, &cause) || regErr.Unwrap() != cause || cause.StatusCode != status {
				t.Errorf("Built = %v; want a RegistryError directly wrapping status %d", err, status)
			}
			b.CLI = func(context.Context, []string) error { return nil }
			if _, _, err := b.Build(context.Background(), specFile(demoProject(t)), demoSpec(), []string{"amd64"}); !errors.As(err, &regErr) ||
				!errors.As(err, &cause) || cause.StatusCode != status || cause.Request == nil || cause.Request.Method != http.MethodHead || !strings.HasSuffix(regErr.Ref, "-base") {
				t.Errorf("denied after push = %v; want a RegistryError for HEAD on the base tag with status %d", err, status)
			}
			b.CLI = func(ctx context.Context, args []string) error {
				created.Store(true)
				return cli.run(ctx, args)
			}
			if _, _, err := b.Build(context.Background(), specFile(demoProject(t)), demoSpec(), []string{"amd64"}); err != nil {
				t.Fatalf("Build: %v", err)
			}
			if len(cli.calls) != 1 {
				t.Errorf("calls = %q, want one build", cli.calls)
			}
		})
	}
}

func TestBuildStopsWhenTheCacheCheckIsNotADenial(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/manifests/") {
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	t.Cleanup(server.Close)
	b, cli := builder(t)
	b.Repo = strings.TrimPrefix(server.URL, "http://") + "/sbx/demo"
	_, _, err := b.Build(context.Background(), specFile(demoProject(t)), demoSpec(), []string{"amd64"})
	var regErr *build.RegistryError
	var cause *transport.Error
	if !errors.As(err, &regErr) || !errors.As(err, &cause) || cause.StatusCode != http.StatusBadRequest || strings.Contains(err.Error(), "access denied") {
		t.Errorf("Build = %v; want a RegistryError for status 400 without access advice", err)
	}
	if len(cli.calls) != 0 {
		t.Errorf("calls = %q, want no build after a failed cache check", cli.calls)
	}
}

//----//
// TESTS FOR Builder.Build (composing the guest agent and spec into the image)
//----//

func TestBuildComposesTheAgentAndSpecIntoTheUserImage(t *testing.T) {
	b, cli := builder(t)
	dir := demoProject(t)
	key, _, err := b.Build(context.Background(), specFile(dir), demoSpec(), []string{"arm64", "amd64"})
	if err != nil {
		t.Fatal(err)
	}
	for i, arch := range []string{"arm64", "amd64"} {
		t.Run(arch, func(t *testing.T) {
			user := image(t, pushedTag(cli.calls[i]))
			sandbox := image(t, b.Repo+":"+string(key)+"-"+arch)
			userLayers, sandboxLayers := layerDigests(t, user), layerDigests(t, sandbox)
			if len(sandboxLayers) != len(userLayers)+1 || !slices.Equal(sandboxLayers[:len(userLayers)], userLayers) {
				t.Fatalf("sandbox layers %v; want the user image's %v and one more", sandboxLayers, userLayers)
			}
			layers, err := sandbox.Layers()
			if err != nil {
				t.Fatal(err)
			}
			want := map[string]layerFile{
				"usr/local/bin/sbx-agent": {Mode: 0o755, Body: "agent for " + arch + "\n"},
				"sbx/sbx.toml":            {Mode: 0o644, Body: "name = \"demo\"\n"},
			}
			if got := layerFiles(t, layers[len(layers)-1]); !maps.Equal(got, want) {
				t.Errorf("appended layer = %+v; want %+v", got, want)
			}
			config, err := sandbox.ConfigFile()
			if err != nil {
				t.Fatal(err)
			}
			if entry := []string{"/usr/local/bin/sbx-agent", "/sbx/sbx.toml"}; !slices.Equal(config.Config.Entrypoint, entry) || config.Config.Cmd != nil {
				t.Errorf("entrypoint %q, cmd %q; want %q and no cmd", config.Config.Entrypoint, config.Config.Cmd, entry)
			}
			if !slices.Equal(config.Config.Env, []string{"APP=1"}) {
				t.Errorf("env = %q; want the user image's APP=1 kept", config.Config.Env)
			}
			if config.Config.User != "" {
				t.Errorf("user = %q; want root, so the agent can write /sbx and reach the Docker socket", config.Config.User)
			}
		})
	}
}

func TestBuildComposesTheArchitecturesImageFromABuildxIndex(t *testing.T) {
	b, cli := builder(t)
	cli.index = true
	key, _, err := b.Build(context.Background(), specFile(demoProject(t)), demoSpec(), []string{"arm64"})
	if err != nil {
		t.Fatal(err)
	}
	user := image(t, pushedTag(cli.calls[0]))
	sandbox := image(t, b.Repo+":"+string(key)+"-arm64")
	userLayers, sandboxLayers := layerDigests(t, user), layerDigests(t, sandbox)
	if !slices.Equal(sandboxLayers[:len(sandboxLayers)-1], userLayers) {
		t.Errorf("sandbox layers %v; want the linux/arm64 image's %v and one more", sandboxLayers, userLayers)
	}
	manifest, err := sandbox.Manifest()
	if err != nil {
		t.Fatal(err)
	}
	if layer := manifest.Layers[len(manifest.Layers)-1]; manifest.MediaType != types.OCIManifestSchema1 || layer.MediaType != types.OCILayer {
		t.Errorf("manifest %s with an appended %s layer; want an OCI manifest with an OCI layer", manifest.MediaType, layer.MediaType)
	}
}

func TestBuildAgentOrSpecChangeRecomposesWithoutRebuilding(t *testing.T) {
	cases := map[string]struct {
		path, body string
		file       func(b build.Builder, dir string) string
	}{
		"agent binary":                        {"usr/local/bin/sbx-agent", "agent v2\n", func(b build.Builder, _ string) string { return b.Agent["arm64"] }},
		"spec file the build context ignores": {"sbx/sbx.toml", "name = \"demo\"\nready = [\"true\"]\n", func(_ build.Builder, dir string) string { return specFile(dir) }},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			b, cli := builder(t)
			dir := demoProject(t)
			writeFile(t, filepath.Join(dir, ".dockerignore"), "sbx.toml\n")
			first, _, err := b.Build(context.Background(), specFile(dir), demoSpec(), []string{"arm64"})
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, change.file(b, dir), change.body)
			second, _, err := b.Build(context.Background(), specFile(dir), demoSpec(), []string{"arm64"})
			if err != nil {
				t.Fatal(err)
			}
			if second == first || len(cli.calls) != 1 {
				t.Fatalf("keys %s, %s after %d builds; want a new key and the user image reused", first, second, len(cli.calls))
			}
			layers, err := image(t, b.Repo+":"+string(second)+"-arm64").Layers()
			if err != nil {
				t.Fatal(err)
			}
			if got := layerFiles(t, layers[len(layers)-1])[change.path].Body; got != change.body {
				t.Errorf("%s in the new image = %q; want %q", change.path, got, change.body)
			}
		})
	}
}

// pushPullable pushes an index of a linux/arm64 and a linux/amd64 image to repo in the registry of b and returns its pinned ref.
func pushPullable(t *testing.T, b build.Builder, repo string) string {
	t.Helper()
	var index v1.ImageIndex = empty.Index
	for _, arch := range []string{"arm64", "amd64"} {
		img, err := random.Image(64, 1)
		if err != nil {
			t.Fatal(err)
		}
		config, err := img.ConfigFile()
		if err != nil {
			t.Fatal(err)
		}
		config.OS, config.Architecture = "linux", arch
		if img, err = mutate.ConfigFile(img, config); err != nil {
			t.Fatal(err)
		}
		index = mutate.AppendManifests(index, mutate.IndexAddendum{Add: img, Descriptor: v1.Descriptor{Platform: &v1.Platform{OS: "linux", Architecture: arch}}})
	}
	tag, err := name.ParseReference(strings.Split(b.Repo, "/")[0] + "/" + repo + ":latest")
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.WriteIndex(tag, index); err != nil {
		t.Fatal(err)
	}
	digest, err := index.Digest()
	if err != nil {
		t.Fatal(err)
	}
	return tag.Context().Digest(digest.String()).String()
}

// tarEntries reads a tar held in a string, keyed by entry name.
func tarEntries(t *testing.T, body string) map[string]string {
	t.Helper()
	entries := map[string]string{}
	tr := tar.NewReader(strings.NewReader(body))
	for {
		header, err := tr.Next()
		if err == io.EOF {
			return entries
		}
		if err != nil {
			t.Fatal(err)
		}
		content, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		entries[header.Name] = string(content)
	}
}

func blob(entries map[string]string, digest v1.Hash) (string, bool) {
	body, ok := entries["blobs/"+digest.Algorithm+"/"+digest.Hex]
	return body, ok
}

func TestComposeAddsPulledImages(t *testing.T) {
	b, cli := builder(t)
	pgRef, lambdaRef := pushPullable(t, b, "library/postgres"), pushPullable(t, b, "lambda/python")
	pull := []string{pgRef, lambdaRef}
	key, _, err := b.Build(context.Background(), specFile(demoProject(t)), pullingSpec(pull...), []string{"arm64", "amd64"})
	if err != nil {
		t.Fatal(err)
	}
	for i, arch := range []string{"arm64", "amd64"} {
		t.Run(arch, func(t *testing.T) {
			userLayers, err := image(t, pushedTag(cli.calls[i])).Layers()
			if err != nil {
				t.Fatal(err)
			}
			layers, err := image(t, b.Repo+":"+string(key)+"-"+arch).Layers()
			if err != nil {
				t.Fatal(err)
			}
			stored := map[string]string{}
			for _, layer := range layers[len(userLayers):] {
				for path, file := range layerFiles(t, layer) {
					if strings.HasPrefix(path, "sbx/images/") {
						stored[path] = file.Body
					}
				}
			}
			if len(stored) != len(pull) {
				t.Fatalf("sbx/images/ holds %d files; want one per pulled ref, %d", len(stored), len(pull))
			}
			names := map[string]bool{}
			for path, archive := range stored {
				entries := tarEntries(t, archive)
				var index v1.IndexManifest
				if err := json.Unmarshal([]byte(entries["index.json"]), &index); err != nil || len(index.Manifests) != 1 {
					t.Fatalf("%s index.json = %q, %v; want one root descriptor", path, entries["index.json"], err)
				}
				root := index.Manifests[0]
				ref := root.Annotations["io.containerd.image.name"]
				names[ref] = true
				if !strings.HasSuffix(ref, "@"+root.Digest.String()) {
					t.Errorf("%s names %q with root %s; want the pinned ref and its digest", path, ref, root.Digest)
				}
				raw, ok := blob(entries, root.Digest)
				if !ok {
					t.Fatalf("%s lacks its root index blob", path)
				}
				children, err := v1.ParseIndexManifest(strings.NewReader(raw))
				if err != nil {
					t.Fatal(err)
				}
				var present []string
				for _, child := range children.Manifests {
					manifest, ok := blob(entries, child.Digest)
					if !ok {
						continue
					}
					present = append(present, child.Platform.String())
					m, err := v1.ParseManifest(strings.NewReader(manifest))
					if err != nil {
						t.Fatal(err)
					}
					config, ok := blob(entries, m.Config.Digest)
					if !ok {
						t.Fatalf("%s lacks the config of its %s manifest", path, child.Platform)
					}
					if c, err := v1.ParseConfigFile(strings.NewReader(config)); err != nil || c.Architecture != arch {
						t.Errorf("%s stored config for %v, %v; want %s", path, c, err, arch)
					}
					for _, layer := range m.Layers {
						if _, ok := blob(entries, layer.Digest); !ok {
							t.Errorf("%s lacks layer %s", path, layer.Digest)
						}
					}
				}
				if want := []string{"linux/" + arch}; !slices.Equal(present, want) {
					t.Errorf("%s stores the manifests for %v; want only %v", path, present, want)
				}
			}
			if !names[pgRef] || !names[lambdaRef] {
				t.Errorf("stored image names %v; want %s and %s", names, pgRef, lambdaRef)
			}
		})
	}

	plain, _, err := b.Build(context.Background(), specFile(demoProject(t)), demoSpec(), []string{"arm64"})
	if err != nil {
		t.Fatal(err)
	}
	layers, err := image(t, b.Repo+":"+string(plain)+"-arm64").Layers()
	if err != nil {
		t.Fatal(err)
	}
	for _, layer := range layers {
		for path := range layerFiles(t, layer) {
			if strings.HasPrefix(path, "sbx/images") {
				t.Errorf("an image built with no pull holds %s", path)
			}
		}
	}
}

func TestBuildKeyCoversEveryConfiguredAgent(t *testing.T) {
	dir := demoProject(t)
	b := build.Builder{Agent: agents(t)}
	key := func() build.ImageKey {
		t.Helper()
		key, _, err := b.Build(context.Background(), specFile(dir), demoSpec(), nil)
		if err != nil {
			t.Fatal(err)
		}
		return key
	}
	first := key()
	writeFile(t, b.Agent["amd64"], "agent v2\n")
	second := key()
	delete(b.Agent, "amd64")
	if third := key(); second == first || third == second || third == first {
		t.Errorf("keys %s, %s, %s; want a new key for a changed and for a removed agent", first, second, third)
	}
}

func TestBuildRefusesAnArchitectureWithoutAnAgentBeforeBuilding(t *testing.T) {
	cases := map[string]func(b *build.Builder){
		"no agent for the architecture": func(b *build.Builder) { delete(b.Agent, "amd64") },
		"agent file missing":            func(b *build.Builder) { b.Agent["amd64"] += ".missing" },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			b, cli := builder(t)
			change(&b)
			_, _, err := b.Build(context.Background(), specFile(demoProject(t)), demoSpec(), []string{"arm64", "amd64"})
			if err == nil || !strings.Contains(err.Error(), "amd64") {
				t.Fatalf("Build error = %v; want a refusal naming amd64", err)
			}
			if len(cli.calls) != 0 {
				t.Errorf("built %q before refusing", cli.calls)
			}
		})
	}
}

func TestBuildComposeFailureIsARegistryError(t *testing.T) {
	b, _ := builder(t)
	b.Repo = serveRegistry(t, func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/manifests/") && !strings.HasSuffix(r.URL.Path, "-base") {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			h.ServeHTTP(w, r)
		})
	})
	_, _, err := b.Build(context.Background(), specFile(demoProject(t)), demoSpec(), []string{"arm64"})
	var got *build.RegistryError
	if !errors.As(err, &got) || got.Err == nil || !strings.HasSuffix(got.Ref, "-arm64") {
		t.Fatalf("Build error = %v; want a *RegistryError naming the sandbox image's tag with its cause", err)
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
	_, _, err := b.Build(context.Background(), specFile(demoProject(t)), demoSpec(), []string{"amd64"})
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
			_, _, err := build.Builder{}.Build(context.Background(), specFile(dir), demoSpec(), nil)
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
			_, _, err := b.Build(context.Background(), specFile(demoProject(t)), demoSpec(), []string{"amd64"})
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
