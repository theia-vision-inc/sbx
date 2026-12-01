// Package spec loads and validates a project spec, the sbx.toml that says what goes into a sandbox and how it runs.
package spec

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"
)

// Port protocols a spec may declare.
const (
	ProtocolHTTPS = "https"
	ProtocolTLS   = "tls"
)

// Spec is a validated project spec.
type Spec struct {
	Name     string             `toml:"name"`
	Image    Image              `toml:"image"`
	Services map[string]Service `toml:"services"`
	Seed     []string           `toml:"seed"`
	Ready    []string           `toml:"ready"`
	Deploy   []string           `toml:"deploy"`
	Ports    map[string]Port    `toml:"ports"`
	Secrets  []string           `toml:"secrets"`
	Policy   Policy             `toml:"-"`
}

// Image is the base the sandbox image builds from, plus images pre-pulled into it.
type Image struct {
	Dockerfile   string   `toml:"dockerfile"`
	Devcontainer string   `toml:"devcontainer"`
	Pull         []string `toml:"pull"`
}

// Service runs either as a container from a pinned Image or as a Command built into the sandbox image.
type Service struct {
	Image   string            `toml:"image"`
	Command []string          `toml:"command"`
	Env     map[string]string `toml:"env"`
	Volumes []string          `toml:"volumes"`
}

// Port is a guest port published under the port's name; Public is set only for TLS passthrough.
type Port struct {
	Protocol string `toml:"protocol"`
	Guest    int    `toml:"guest"`
	Public   int    `toml:"public"`
}

// Policy is the sandbox lifecycle; a zero duration leaves the provider's own default.
type Policy struct {
	Idle         time.Duration
	SuspendedTTL time.Duration
	MaxLifetime  time.Duration
}

// Problem is one invalid field, named by its dotted path in the spec.
type Problem struct {
	Field   string
	Message string
}

// Error is the one error Load returns: a file that can't be read or parsed, or the problems that make it invalid.
type Error struct {
	File     string
	Problems []Problem
	Err      error
}

func (e *Error) Error() string {
	if len(e.Problems) == 0 {
		return fmt.Sprintf("%s: %v", e.File, e.Err)
	}
	lines := make([]string, 0, len(e.Problems))
	for _, p := range e.Problems {
		if p.Field == "" {
			lines = append(lines, fmt.Sprintf("%s: %s", e.File, p.Message))
		} else {
			lines = append(lines, fmt.Sprintf("%s: %s: %s", e.File, p.Field, p.Message))
		}
	}
	return strings.Join(lines, "\n")
}

func (e *Error) Unwrap() error { return e.Err }

type document struct {
	Spec
	Policy struct {
		Idle         string `toml:"idle"`
		SuspendedTTL string `toml:"suspended_ttl"`
		MaxLifetime  string `toml:"max_lifetime"`
	} `toml:"policy"`
}

var (
	dnsLabel = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	envName  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	pinned   = regexp.MustCompile(`^[^@\s]+@sha256:[a-f0-9]{64}$`)
)

// Load reads the spec at file and returns it validated, or an *Error naming every invalid field.
func Load(file string) (*Spec, error) {
	raw, err := os.ReadFile(file)
	if err != nil {
		return nil, &Error{File: file, Err: err}
	}
	var doc document
	err = toml.NewDecoder(bytes.NewReader(raw)).DisallowUnknownFields().Decode(&doc)
	var strict *toml.StrictMissingError
	var decode *toml.DecodeError
	switch {
	case errors.As(err, &strict):
		problems := make([]Problem, 0, len(strict.Errors))
		for _, unknown := range strict.Errors {
			problems = append(problems, decodeProblem(&unknown, "is not a spec field"))
		}
		return nil, &Error{File: file, Problems: problems, Err: err}
	case errors.As(err, &decode):
		message := strings.TrimPrefix(decode.Error(), "toml: ")
		if strings.HasPrefix(message, "cannot decode TOML") {
			message = "has the wrong type"
		}
		return nil, &Error{File: file, Problems: []Problem{decodeProblem(decode, message)}, Err: err}
	case err != nil:
		return nil, &Error{File: file, Err: err}
	}
	v := &validator{}
	spec := v.spec(&doc)
	if len(v.problems) > 0 {
		return nil, &Error{File: file, Problems: v.problems}
	}
	return spec, nil
}

func decodeProblem(err *toml.DecodeError, message string) Problem {
	line, _ := err.Position()
	return Problem{Field: strings.Join(err.Key(), "."), Message: fmt.Sprintf("line %d: %s", line, message)}
}

type validator struct {
	problems []Problem
}

func (v *validator) fail(field, format string, args ...any) {
	v.problems = append(v.problems, Problem{Field: field, Message: fmt.Sprintf(format, args...)})
}

func (v *validator) spec(doc *document) *Spec {
	spec := &doc.Spec
	if !dnsLabel.MatchString(spec.Name) {
		v.fail("name", "must be a DNS label: lowercase letters, digits and hyphens, at most 63")
	}
	v.image(spec.Image)
	v.services(spec.Services)
	if len(spec.Ready) == 0 {
		v.fail("ready", "must name the readiness check")
	}
	v.ports(spec.Ports)
	for i, name := range spec.Secrets {
		if !envName.MatchString(name) {
			v.fail(fmt.Sprintf("secrets[%d]", i), "must be an environment variable name")
		}
	}
	spec.Policy = Policy{
		Idle:         v.duration("policy.idle", doc.Policy.Idle),
		SuspendedTTL: v.duration("policy.suspended_ttl", doc.Policy.SuspendedTTL),
		MaxLifetime:  v.duration("policy.max_lifetime", doc.Policy.MaxLifetime),
	}
	return spec
}

func (v *validator) image(image Image) {
	switch {
	case image.Dockerfile == "" && image.Devcontainer == "":
		v.fail("image", "needs a dockerfile or a devcontainer")
	case image.Dockerfile != "" && image.Devcontainer != "":
		v.fail("image", "takes a dockerfile or a devcontainer, not both")
	case image.Devcontainer != "":
		v.projectPath("image.devcontainer", image.Devcontainer)
	default:
		v.projectPath("image.dockerfile", image.Dockerfile)
	}
	for i, ref := range image.Pull {
		v.pinned(fmt.Sprintf("image.pull[%d]", i), ref)
	}
}

func (v *validator) services(services map[string]Service) {
	if len(services) == 0 {
		v.fail("services", "needs at least one service")
	}
	for _, name := range sortedKeys(services) {
		field := "services." + name
		service := services[name]
		switch {
		case service.Image != "" && len(service.Command) > 0:
			v.fail(field, "takes an image or a command, not both")
		case service.Image != "":
			v.pinned(field+".image", service.Image)
		case len(service.Command) == 0:
			v.fail(field, "needs a container image or a command")
		case len(service.Volumes) > 0:
			v.fail(field+".volumes", "applies only to a container image")
		}
	}
}

func (v *validator) ports(ports map[string]Port) {
	for _, name := range sortedKeys(ports) {
		field := "ports." + name
		port := ports[name]
		if !dnsLabel.MatchString(name) {
			v.fail(field, "name must be a DNS label")
			continue
		}
		if port.Guest < 1 || port.Guest > 65535 {
			v.fail(field+".guest", "must be a port from 1 to 65535")
		}
		switch port.Protocol {
		case ProtocolHTTPS:
			if port.Public != 0 {
				v.fail(field+".public", "applies only to tls; https is always served on 443")
			}
		case ProtocolTLS:
			if port.Public < 1 || port.Public > 65535 {
				v.fail(field+".public", "must be a port from 1 to 65535")
			}
		default:
			v.fail(field+".protocol", "must be %q or %q", ProtocolHTTPS, ProtocolTLS)
		}
	}
}

func (v *validator) duration(field, value string) time.Duration {
	if value == "" {
		return 0
	}
	d, err := time.ParseDuration(value)
	if err != nil || d < 0 {
		v.fail(field, "must be a non-negative duration such as 15m or 8h")
	}
	return d
}

func (v *validator) pinned(field, ref string) {
	if !pinned.MatchString(ref) {
		v.fail(field, "must be pinned by digest, as <image>@sha256:<64 hex>")
	}
}

func (v *validator) projectPath(field, p string) {
	if !filepath.IsLocal(filepath.FromSlash(p)) {
		v.fail(field, "must be a relative path inside the project")
	}
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
