package spec_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/theia-vision-inc/sbx/spec"
)

const minimal = `
ready = ["true"]
name = "demo"

[image]
dockerfile = "Dockerfile"

[services.web]
command = ["./web"]
`

func write(t *testing.T, body string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "sbx.toml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func loadError(t *testing.T, body string) *spec.Error {
	t.Helper()
	_, err := spec.Load(write(t, body))
	var specErr *spec.Error
	if !errors.As(err, &specErr) {
		t.Fatalf("Load error = %v, want *spec.Error", err)
	}
	return specErr
}

func fields(err *spec.Error) []string {
	out := make([]string, 0, len(err.Problems))
	for _, p := range err.Problems {
		out = append(out, p.Field)
	}
	return out
}

//----//
// TESTS FOR Load (valid specs)
//----//

func TestLoadTheiaStack(t *testing.T) {
	got, err := spec.Load("testdata/theia.toml")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.Name != "theia" {
		t.Errorf("Name = %q", got.Name)
	}
	if got.Image.Dockerfile != "infra/sandbox/Dockerfile" || len(got.Image.Pull) != 2 {
		t.Errorf("Image = %+v", got.Image)
	}
	floci := got.Services["floci"]
	if !strings.HasPrefix(floci.Image, "ghcr.io/floci/floci@sha256:") || len(floci.Volumes) != 2 || floci.Env["FLOCI_STORAGE_MODE"] != "persistent" {
		t.Errorf("floci = %+v", floci)
	}
	if chrome := got.Services["chrome"]; chrome.Image != "" || chrome.Command[0] != "google-chrome" {
		t.Errorf("chrome = %+v", chrome)
	}
	if got.Ready[0] != "curl" || got.Deploy[0] != "/opt/theia/.venv/bin/python" {
		t.Errorf("Ready = %v, Deploy = %v", got.Ready, got.Deploy)
	}
	wantPorts := map[string]spec.Port{
		"core":   {Protocol: spec.ProtocolHTTPS, Guest: 4443},
		"config": {Protocol: spec.ProtocolHTTPS, Guest: 4444},
		"media":  {Protocol: spec.ProtocolHTTPS, Guest: 4446},
		"device": {Protocol: spec.ProtocolTLS, Guest: 4443, Public: 8443},
		"iot":    {Protocol: spec.ProtocolTLS, Guest: 8883, Public: 8883},
	}
	if !reflect.DeepEqual(got.Ports, wantPorts) {
		t.Errorf("Ports = %+v", got.Ports)
	}
	if len(got.Secrets) != 3 || len(got.Seed) != 3 {
		t.Errorf("Secrets = %v, Seed = %v", got.Secrets, got.Seed)
	}
	wantPolicy := spec.Policy{Idle: 15 * time.Minute, SuspendedTTL: 3*time.Hour + 45*time.Minute, MaxLifetime: 8 * time.Hour}
	if got.Policy != wantPolicy {
		t.Errorf("Policy = %+v", got.Policy)
	}
}

func TestLoadAcceptsDevcontainer(t *testing.T) {
	body := strings.Replace(minimal, `dockerfile = "Dockerfile"`, `devcontainer = ".devcontainer/devcontainer.json"`, 1)
	got, err := spec.Load(write(t, body))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got.Image.Devcontainer != ".devcontainer/devcontainer.json" {
		t.Errorf("Image = %+v", got.Image)
	}
}

//----//
// TESTS FOR Load (invalid specs name the field)
//----//

func TestLoadNamesTheInvalidField(t *testing.T) {
	cases := []struct {
		name, from, to, field string
	}{
		{"missing name", `name = "demo"`, ``, "name"},
		{"name not a DNS label", `name = "demo"`, `name = "Demo_App"`, "name"},
		{"no image source", `dockerfile = "Dockerfile"`, ``, "image"},
		{"two image sources", `dockerfile = "Dockerfile"`, "dockerfile = \"Dockerfile\"\ndevcontainer = \"d.json\"", "image"},
		{"dockerfile outside the project", `dockerfile = "Dockerfile"`, `dockerfile = "../Dockerfile"`, "image.dockerfile"},
		{"unpinned pull", `dockerfile = "Dockerfile"`, "dockerfile = \"Dockerfile\"\npull = [\"postgres:18\"]", "image.pull[0]"},
		{"no services", "[services.web]\ncommand = [\"./web\"]", ``, "services"},
		{"service with image and command", `command = ["./web"]`, "command = [\"./web\"]\nimage = \"a@sha256:" + strings.Repeat("a", 64) + "\"", "services.web"},
		{"service with neither", `command = ["./web"]`, `env = { A = "b" }`, "services.web"},
		{"unpinned container", `command = ["./web"]`, `image = "nginx:latest"`, "services.web.image"},
		{"volumes on a process", `command = ["./web"]`, "command = [\"./web\"]\nvolumes = [\"/a:/b\"]", "services.web.volumes"},
		{"empty command", `command = ["./web"]`, `command = []`, "services.web"},
		{"missing ready", `ready = ["true"]`, ``, "ready"},
		{"unknown protocol", `name = "demo"`, "name = \"demo\"\n[ports.web]\nprotocol = \"udp\"\nguest = 80", "ports.web.protocol"},
		{"guest port out of range", `name = "demo"`, "name = \"demo\"\n[ports.web]\nprotocol = \"https\"\nguest = 70000", "ports.web.guest"},
		{"public on https", `name = "demo"`, "name = \"demo\"\n[ports.web]\nprotocol = \"https\"\nguest = 80\npublic = 443", "ports.web.public"},
		{"tls without public", `name = "demo"`, "name = \"demo\"\n[ports.mqtt]\nprotocol = \"tls\"\nguest = 8883", "ports.mqtt.public"},
		{"port name not a DNS label", `name = "demo"`, "name = \"demo\"\n[ports.Web]\nprotocol = \"https\"\nguest = 80", "ports.Web"},
		{"bad secret name", `name = "demo"`, "name = \"demo\"\nsecrets = [\"api-key\"]", "secrets[0]"},
		{"bad policy duration", `name = "demo"`, "name = \"demo\"\n[policy]\nidle = \"15 minutes\"", "policy.idle"},
		{"negative max lifetime", `name = "demo"`, "name = \"demo\"\n[policy]\nmax_lifetime = \"-8h\"", "policy.max_lifetime"},
		{"unknown key", `name = "demo"`, "name = \"demo\"\nservics = 1", "servics"},
		{"wrong type", `ready = ["true"]`, `ready = "true"`, "ready"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if !strings.Contains(minimal, tc.from) {
				t.Fatalf("fixture lacks %q", tc.from)
			}
			err := loadError(t, strings.Replace(minimal, tc.from, tc.to, 1))
			if got := fields(err); !reflect.DeepEqual(got, []string{tc.field}) {
				t.Fatalf("fields = %v, want [%s]; error: %v", got, tc.field, err)
			}
			if !strings.Contains(err.Error(), tc.field+": ") {
				t.Errorf("Error() = %q, want it to name %s", err.Error(), tc.field)
			}
		})
	}
}

func TestLoadReportsEveryProblem(t *testing.T) {
	body := strings.Replace(minimal, `name = "demo"`, "name = \"Demo\"\nsecrets = [\"bad-name\"]", 1)
	err := loadError(t, body)
	if got := fields(err); !reflect.DeepEqual(got, []string{"name", "secrets[0]"}) {
		t.Fatalf("fields = %v", got)
	}
}

func TestLoadNamesTheFileAndLineOfASyntaxError(t *testing.T) {
	path := write(t, minimal+"\n[ready\n")
	_, err := spec.Load(path)
	var specErr *spec.Error
	if !errors.As(err, &specErr) || specErr.File != path || errors.Unwrap(err) == nil {
		t.Fatalf("Load error = %#v", err)
	}
	if !strings.Contains(err.Error(), path+":") || !strings.Contains(err.Error(), "line 11") {
		t.Errorf("Error() = %q", err.Error())
	}
}

func TestLoadKeepsTheCauseOfAMissingFile(t *testing.T) {
	_, err := spec.Load(filepath.Join(t.TempDir(), "sbx.toml"))
	var specErr *spec.Error
	if !errors.As(err, &specErr) || !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("Load error = %#v, want *spec.Error wrapping fs.ErrNotExist", err)
	}
}

func TestLoadReportsADuplicateKeyAsDuplicate(t *testing.T) {
	err := loadError(t, strings.Replace(minimal, `name = "demo"`, "name = \"demo\"\nname = \"again\"", 1))
	if got := fields(err); !reflect.DeepEqual(got, []string{"name"}) {
		t.Fatalf("fields = %v", got)
	}
	if !strings.Contains(err.Error(), "already defined") {
		t.Errorf("Error() = %q, want it to say the key is already defined", err.Error())
	}
}
