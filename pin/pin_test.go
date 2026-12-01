package pin_test

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/theia-vision-inc/sbx/build"
	"github.com/theia-vision-inc/sbx/pin"
)

const imageKeyAnnotation = "com.github.theia-vision-inc.sbx.image-key"

const (
	keyA build.ImageKey = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	keyB build.ImageKey = "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
)

func open(t *testing.T, location string) *pin.Store {
	t.Helper()
	store, err := pin.Open(context.Background(), location)
	if err != nil {
		t.Fatalf("Open(%q): %v", location, err)
	}
	return store
}

func newRepo(t *testing.T) string {
	t.Helper()
	server := httptest.NewServer(registry.New(registry.Logger(log.New(io.Discard, "", 0))))
	t.Cleanup(server.Close)
	return strings.TrimPrefix(server.URL, "http://") + "/sbx/demo"
}

// stores opens one empty store per backend that runs without a cloud account.
func stores(t *testing.T) map[string]*pin.Store {
	t.Helper()
	dir := t.TempDir()
	return map[string]*pin.Store{
		"file":     open(t, "file://"+dir),
		"oci":      open(t, "oci://"+newRepo(t)),
		"bare dir": open(t, filepath.Join(dir, "bare")),
	}
}

func wantNotFound(t *testing.T, err error, location, pinName string) {
	t.Helper()
	var got *pin.NotFoundError
	if !errors.As(err, &got) || got.Name != pinName || got.Location != location {
		t.Fatalf("error = %v, want a *NotFoundError for %s in %s", err, pinName, location)
	}
	if want := "no pin named " + pinName + " in " + location; err.Error() != want {
		t.Errorf("message = %q, want %q", err.Error(), want)
	}
}

func wantError(t *testing.T, err error) *pin.Error {
	t.Helper()
	var got *pin.Error
	if !errors.As(err, &got) || got.Err == nil {
		t.Fatalf("error = %v, want a *pin.Error with its cause", err)
	}
	return got
}

func pushTo(t *testing.T, ref string, annotations map[string]string) {
	t.Helper()
	tag, err := name.NewTag(ref)
	if err != nil {
		t.Fatal(err)
	}
	img, err := random.Image(16, 1)
	if err != nil {
		t.Fatal(err)
	}
	if annotations != nil {
		img = mutate.Annotations(empty.Image, annotations).(v1.Image)
	}
	if err := remote.Write(tag, img); err != nil {
		t.Fatal(err)
	}
}

//----//
// TESTS FOR Store.Pin and Store.Resolve (every backend)
//----//

func TestPinRoundTrip(t *testing.T) {
	for backend, store := range stores(t) {
		t.Run(backend, func(t *testing.T) {
			ctx := context.Background()
			for _, pinName := range []string{"theia/main", "main", "a.b-c/d1/e"} {
				if err := store.Pin(ctx, pinName, keyA); err != nil {
					t.Fatalf("Pin(%s): %v", pinName, err)
				}
				got, err := store.Resolve(ctx, pinName)
				if err != nil || got != keyA {
					t.Fatalf("Resolve(%s) = %q, %v; want %q", pinName, got, err, keyA)
				}
			}
		})
	}
}

func TestPinOverwriteMovesThePin(t *testing.T) {
	for backend, store := range stores(t) {
		t.Run(backend, func(t *testing.T) {
			ctx := context.Background()
			if err := store.Pin(ctx, "theia/main", keyA); err != nil {
				t.Fatal(err)
			}
			if err := store.Pin(ctx, "theia/pr-7", keyA); err != nil {
				t.Fatal(err)
			}
			if err := store.Pin(ctx, "theia/main", keyB); err != nil {
				t.Fatalf("Pin over an existing pin: %v", err)
			}
			if got, err := store.Resolve(ctx, "theia/main"); err != nil || got != keyB {
				t.Errorf("Resolve(theia/main) = %q, %v; want the moved %q", got, err, keyB)
			}
			if got, err := store.Resolve(ctx, "theia/pr-7"); err != nil || got != keyA {
				t.Errorf("Resolve(theia/pr-7) = %q, %v; want the untouched %q", got, err, keyA)
			}
		})
	}
}

func TestResolveMissingPinIsNotFound(t *testing.T) {
	dir := t.TempDir()
	locations := []string{
		"file://" + dir,
		"file://" + filepath.Join(dir, "never-created"),
		"oci://" + newRepo(t),
	}
	for _, location := range locations {
		t.Run(location, func(t *testing.T) {
			_, err := open(t, location).Resolve(context.Background(), "theia/main")
			wantNotFound(t, err, location, "theia/main")
		})
	}
}

func TestInvalidNameIsRefused(t *testing.T) {
	names := []string{
		"", "Theia/main", "theia//main", "/main", "main/", "../main", "theia/..", ".hidden", "-main",
		"theia_main", "theia main", "theia:main", strings.Repeat("a", 125),
	}
	for backend, store := range stores(t) {
		for _, pinName := range names {
			t.Run(backend+"/"+pinName, func(t *testing.T) {
				got := wantError(t, store.Pin(context.Background(), pinName, keyA))
				if got.Name != pinName {
					t.Errorf("Pin error names %q, want %q", got.Name, pinName)
				}
				_, err := store.Resolve(context.Background(), pinName)
				wantError(t, err)
			})
		}
	}
	if err := open(t, "file://"+t.TempDir()).Pin(context.Background(), strings.Repeat("a", 124), keyA); err != nil {
		t.Errorf("Pin of a 124-character name: %v", err)
	}
}

func TestPinRefusesAnInvalidKey(t *testing.T) {
	for backend, store := range stores(t) {
		t.Run(backend, func(t *testing.T) {
			for _, key := range []build.ImageKey{"", "latest", build.ImageKey(strings.ToUpper(string(keyA))), keyA + "0"} {
				wantError(t, store.Pin(context.Background(), "theia/main", key))
			}
		})
	}
}

//----//
// TESTS FOR Store.Resolve (malformed stored values)
//----//

func TestResolveRefusesAMalformedFile(t *testing.T) {
	for _, body := range []string{"", "latest\n", strings.ToUpper(string(keyA)) + "\n", string(keyA) + "0\n"} {
		t.Run(body, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "theia_main"), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
			_, err := open(t, dir).Resolve(context.Background(), "theia/main")
			wantError(t, err)
		})
	}
}

func TestResolveReadsAFileWithOrWithoutItsNewline(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "main"), []byte(keyA), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := open(t, dir).Resolve(context.Background(), "main"); err != nil || got != keyA {
		t.Errorf("Resolve = %q, %v; want %q", got, err, keyA)
	}
}

func TestResolveRefusesAMalformedTag(t *testing.T) {
	cases := map[string]map[string]string{
		"an image with no key":      nil,
		"an artifact with junk":     {imageKeyAnnotation: "latest"},
		"an artifact with a digest": {imageKeyAnnotation: "sha256:" + string(keyA)},
	}
	for label, annotations := range cases {
		t.Run(label, func(t *testing.T) {
			repo := newRepo(t)
			pushTo(t, repo+":pin-theia_main", annotations)
			_, err := open(t, "oci://"+repo).Resolve(context.Background(), "theia/main")
			wantError(t, err)
		})
	}
}

//----//
// TESTS FOR Store.Pin and Store.Resolve (backend failures)
//----//

func TestFileFailureIsAPinError(t *testing.T) {
	dir := t.TempDir()
	blocker := filepath.Join(dir, "blocker")
	if err := os.WriteFile(blocker, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	store := open(t, blocker)
	got := wantError(t, store.Pin(context.Background(), "main", keyA))
	if got.Location != blocker || got.Name != "main" {
		t.Errorf("error = %+v, want it to name %s and main", got, blocker)
	}
	_, err := store.Resolve(context.Background(), "main")
	wantError(t, err)
}

func TestRegistryFailureIsAPinError(t *testing.T) {
	closed := httptest.NewServer(registry.New())
	closed.Close()
	location := "oci://" + strings.TrimPrefix(closed.URL, "http://") + "/sbx/demo"
	store := open(t, location)
	got := wantError(t, store.Pin(context.Background(), "main", keyA))
	if got.Location != location {
		t.Errorf("error location = %q, want %q", got.Location, location)
	}
	_, err := store.Resolve(context.Background(), "main")
	wantError(t, err)
}

func TestRegistryRefusalKeepsItsCode(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"errors":[{"code":"DENIED","message":"requested access to the resource is denied"}]}`))
	}))
	t.Cleanup(server.Close)
	store := open(t, "oci://"+strings.TrimPrefix(server.URL, "http://")+"/sbx/demo")
	_, resolveErr := store.Resolve(context.Background(), "main")
	for _, err := range []error{store.Pin(context.Background(), "main", keyA), resolveErr} {
		if got := wantError(t, err); got.Code != "DENIED" {
			t.Errorf("error code = %q, want the registry's DENIED", got.Code)
		}
	}
}

//----//
// TESTS FOR Open (the location)
//----//

func TestOpenAcceptsEachScheme(t *testing.T) {
	for _, location := range []string{
		"file:///var/lib/sbx/pins",
		"/var/lib/sbx/pins",
		"pins",
		"./pins",
		"ssm:/sbx/pins",
		"ssm:/sbx",
		"oci://ghcr.io/theia-vision-inc/sandbox",
		"oci://localhost:5000/sbx",
	} {
		t.Run(location, func(t *testing.T) {
			open(t, location)
		})
	}
}

func TestOpenRefusesAnInvalidLocation(t *testing.T) {
	for _, location := range []string{
		"",
		"s3://bucket/pins",
		"https://example.com/pins",
		"file://relative/pins",
		"file://",
		"ssm:sbx/pins",
		"ssm:/",
		"ssm:/sbx/",
		"ssm:/sbx//pins",
		"ssm:/sbx pins",
		"oci://",
		"oci://ghcr.io/Not A Repo",
		"oci://ghcr.io/sbx:tag",
	} {
		t.Run(location, func(t *testing.T) {
			_, err := pin.Open(context.Background(), location)
			got := wantError(t, err)
			if got.Location != location {
				t.Errorf("error location = %q, want %q", got.Location, location)
			}
		})
	}
}
