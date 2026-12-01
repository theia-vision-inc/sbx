package pin

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
	"github.com/aws/aws-sdk-go-v2/service/ssm/types"
	"github.com/aws/smithy-go"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/registry"
	"github.com/google/go-containerregistry/pkg/v1/random"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/theia-vision-inc/sbx/build"
)

const (
	keyA build.ImageKey = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	keyB build.ImageKey = "fedcba9876543210fedcba9876543210fedcba9876543210fedcba9876543210"
)

// fakeSSM answers SSM's JSON protocol from params, and fails every call with code when it is set.
type fakeSSM struct {
	params map[string]string
	puts   []ssm.PutParameterInput
	code   string
}

func (f *fakeSSM) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var in ssm.PutParameterInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	value, ok := f.params[aws.ToString(in.Name)]
	switch {
	case f.code != "":
		ssmFail(w, f.code)
	case r.Header.Get("X-Amz-Target") == "AmazonSSM.PutParameter":
		f.puts = append(f.puts, in)
		f.params[aws.ToString(in.Name)] = aws.ToString(in.Value)
		_, _ = w.Write([]byte(`{"Version":1}`))
	case !ok:
		ssmFail(w, "ParameterNotFound")
	default:
		_ = json.NewEncoder(w).Encode(map[string]any{"Parameter": map[string]string{"Name": aws.ToString(in.Name), "Value": value, "Type": "String"}})
	}
}

func ssmFail(w http.ResponseWriter, code string) {
	w.WriteHeader(http.StatusBadRequest)
	_, _ = w.Write([]byte(`{"__type":"` + code + `","message":"refused"}`))
}

// offlineAWS gives the SDK's default chain fixed credentials and region and no shared config files.
func offlineAWS(t *testing.T) {
	t.Helper()
	none := filepath.Join(t.TempDir(), "none")
	for key, value := range map[string]string{
		"AWS_CONFIG_FILE": none, "AWS_SHARED_CREDENTIALS_FILE": none, "AWS_PROFILE": "", "AWS_DEFAULT_PROFILE": "",
		"AWS_REGION": "us-east-1", "AWS_ACCESS_KEY_ID": "test", "AWS_SECRET_ACCESS_KEY": "test", "AWS_SESSION_TOKEN": "", "AWS_ENDPOINT_URL": "",
	} {
		t.Setenv(key, value)
	}
}

// ssmStore opens ssm:/sbx/pins with the real SDK client pointed at fake.
func ssmStore(t *testing.T, fake *fakeSSM) *Store {
	t.Helper()
	offlineAWS(t)
	server := httptest.NewServer(fake)
	t.Cleanup(server.Close)
	t.Setenv("AWS_ENDPOINT_URL_SSM", server.URL)
	return open(t, "ssm:/sbx/pins")
}

func open(t *testing.T, location string) *Store {
	t.Helper()
	store, err := Open(context.Background(), location)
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

// stores opens one empty store per backend, SSM over an in-process endpoint.
func stores(t *testing.T) map[string]*Store {
	t.Helper()
	dir := t.TempDir()
	return map[string]*Store{
		"file":     open(t, "file://"+dir),
		"bare dir": open(t, filepath.Join(dir, "bare")),
		"oci":      open(t, "oci://"+newRepo(t)),
		"ssm":      ssmStore(t, &fakeSSM{params: map[string]string{}}),
	}
}

func wantError(t *testing.T, err error) *Error {
	t.Helper()
	var got *Error
	if !errors.As(err, &got) || got.Err == nil {
		t.Fatalf("error = %v, want a *pin.Error with its cause", err)
	}
	return got
}

//----//
// TESTS FOR Store.Pin and Store.Resolve (every backend)
//----//

func TestPinRoundTripAndOverwrite(t *testing.T) {
	for backend, store := range stores(t) {
		t.Run(backend, func(t *testing.T) {
			ctx := context.Background()
			for _, step := range []struct {
				name string
				key  build.ImageKey
			}{{"theia/main", keyA}, {"theia/pr-7", keyA}, {"theia/main", keyB}} {
				if err := store.Pin(ctx, step.name, step.key); err != nil {
					t.Fatalf("Pin(%s): %v", step.name, err)
				}
			}
			for pinName, want := range map[string]build.ImageKey{"theia/main": keyB, "theia/pr-7": keyA} {
				if got, err := store.Resolve(ctx, pinName); err != nil || got != want {
					t.Errorf("Resolve(%s) = %q, %v; want %q", pinName, got, err, want)
				}
			}
		})
	}
}

func TestResolveMissingPinIsNotFound(t *testing.T) {
	for backend, store := range stores(t) {
		t.Run(backend, func(t *testing.T) {
			_, err := store.Resolve(context.Background(), "theia/main")
			if want := "no pin named theia/main in " + store.location; !errors.Is(err, ErrNotFound) || err.Error() != want {
				t.Errorf("error = %v, want ErrNotFound reading %q", err, want)
			}
		})
	}
}

//----//
// TESTS FOR Store.Pin and Store.Resolve (pin names)
//----//

func TestInvalidNameIsRefused(t *testing.T) {
	store := open(t, t.TempDir())
	for _, pinName := range []string{"theia//main", "../main", "Theia/main", "theia_main", strings.Repeat("a", 125)} {
		t.Run(pinName, func(t *testing.T) {
			wantError(t, store.Pin(context.Background(), pinName, keyA))
			_, err := store.Resolve(context.Background(), pinName)
			wantError(t, err)
		})
	}
}

//----//
// TESTS FOR Store.Resolve (malformed stored values)
//----//

func TestResolveRefusesAMalformedFile(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "theia_main"), []byte("latest\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := open(t, dir).Resolve(context.Background(), "theia/main")
	wantError(t, err)
}

func TestResolveReadsAFileWithoutItsNewline(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "main"), []byte(keyA), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := open(t, dir).Resolve(context.Background(), "main"); err != nil || got != keyA {
		t.Errorf("Resolve = %q, %v; want %q", got, err, keyA)
	}
}

func TestResolveRefusesATagWithNoKey(t *testing.T) {
	repo := newRepo(t)
	tag, err := name.NewTag(repo + ":pin-theia_main")
	if err != nil {
		t.Fatal(err)
	}
	img, err := random.Image(16, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := remote.Write(tag, img); err != nil {
		t.Fatal(err)
	}
	_, err = open(t, "oci://"+repo).Resolve(context.Background(), "theia/main")
	wantError(t, err)
}

func TestResolveRefusesAMalformedParameter(t *testing.T) {
	_, err := ssmStore(t, &fakeSSM{params: map[string]string{"/sbx/pins/theia/main": "latest"}}).Resolve(context.Background(), "theia/main")
	wantError(t, err)
}

//----//
// TESTS FOR Store.Pin (the OCI artifact)
//----//

func TestOCIPinIsAnArtifactWithTheEmptyLayer(t *testing.T) {
	repo := newRepo(t)
	if err := open(t, "oci://"+repo).Pin(context.Background(), "theia/main", keyA); err != nil {
		t.Fatal(err)
	}
	tag, err := name.NewTag(repo + ":pin-theia_main")
	if err != nil {
		t.Fatal(err)
	}
	img, err := remote.Image(tag)
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := img.Manifest()
	if err != nil {
		t.Fatal(err)
	}
	if len(manifest.Layers) != 1 || manifest.Layers[0].MediaType != "application/vnd.oci.empty.v1+json" || manifest.Layers[0].Digest.String() != "sha256:44136fa355b3678a1146ad16f7e8649e94fb4fc21fe77e8310c060f61caaff8a" {
		t.Errorf("layers = %+v, want the one empty descriptor", manifest.Layers)
	}
}

//----//
// TESTS FOR Store.Pin and Store.Resolve (backend failures keep the vendor's code)
//----//

func TestSSMFailureKeepsTheCauseAndAWSCode(t *testing.T) {
	store := ssmStore(t, &fakeSSM{params: map[string]string{}, code: "AccessDeniedException"})
	_, resolveErr := store.Resolve(context.Background(), "theia/main")
	for _, err := range []error{store.Pin(context.Background(), "theia/main", keyA), resolveErr} {
		var operation *smithy.OperationError
		if got := wantError(t, err); got.Code != "AccessDeniedException" || !errors.As(err, &operation) {
			t.Errorf("error = %#v, want code AccessDeniedException wrapping the SDK's operation error", err)
		}
	}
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

func TestSSMWritesAnOverwritingStringParameter(t *testing.T) {
	fake := &fakeSSM{params: map[string]string{}}
	if err := ssmStore(t, fake).Pin(context.Background(), "theia/main", keyA); err != nil {
		t.Fatal(err)
	}
	put := fake.puts[0]
	if aws.ToString(put.Name) != "/sbx/pins/theia/main" || put.Type != types.ParameterTypeString || !aws.ToBool(put.Overwrite) {
		t.Errorf("PutParameter input = %+v, want an overwriting String parameter /sbx/pins/theia/main", put)
	}
}

//----//
// TESTS FOR Open (the location)
//----//

func TestOpenAcceptsEachScheme(t *testing.T) {
	offlineAWS(t)
	for _, location := range []string{"file:///var/lib/sbx/pins", "pins", "oci://localhost:5000/sbx", "ssm:/sbx/pins"} {
		t.Run(location, func(t *testing.T) {
			open(t, location)
		})
	}
}

func TestOpenRefusesAnInvalidLocation(t *testing.T) {
	for _, location := range []string{"", "s3://bucket/pins", "file://relative/pins", "ssm:sbx/pins", "oci://ghcr.io/Not A Repo"} {
		t.Run(location, func(t *testing.T) {
			_, err := Open(context.Background(), location)
			if got := wantError(t, err); got.Location != location {
				t.Errorf("error location = %q, want %q", got.Location, location)
			}
		})
	}
}
