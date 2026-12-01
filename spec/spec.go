// Package spec loads and validates a project spec, the sbx.toml that says what goes into a sandbox and how it runs.
package spec

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path"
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

// DefaultReadyTimeout bounds the readiness check when the spec sets no timeout.
const DefaultReadyTimeout = 60 * time.Second

// Spec is a validated project spec.
type Spec struct {
	Name     string
	Image    Image
	Services map[string]Service
	Seed     []string
	Ready    Ready
	Deploy   *Deploy
	Ports    map[string]Port
	Secrets  []string
	Policy   Policy
}

// Image is the base the sandbox image builds from: a Dockerfile with its context, or a devcontainer.
type Image struct {
	Dockerfile   string
	Devcontainer string
	Context      string
	Pull         []string
}

// Service runs either as a container from a pinned Image or as a Command built into the sandbox image.
type Service struct {
	Image   string
	Args    []string
	Command []string
	Env     map[string]string
	Volumes []string
}

// Ready is the project's readiness check: the sandbox is ready once Command exits 0 within Timeout.
type Ready struct {
	Command []string
	Timeout time.Duration
}

// Deploy is the hook that puts new project files, taken from Paths, live in a running sandbox.
type Deploy struct {
	Command []string
	Paths   []string
}

// Port is a guest port published under the port's name; Public is set only for TLS passthrough.
type Port struct {
	Protocol string
	Guest    int
	Public   int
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
	Name     string                     `toml:"name"`
	Image    imageDocument              `toml:"image"`
	Services map[string]serviceDocument `toml:"services"`
	Seed     *[]string                  `toml:"seed"`
	Ready    struct {
		Command []string `toml:"command"`
		Timeout *string  `toml:"timeout"`
	} `toml:"ready"`
	Deploy *struct {
		Command []string `toml:"command"`
		Paths   []string `toml:"paths"`
	} `toml:"deploy"`
	Ports map[string]struct {
		Protocol string `toml:"protocol"`
		Guest    int    `toml:"guest"`
		Public   int    `toml:"public"`
	} `toml:"ports"`
	Secrets []string `toml:"secrets"`
	Policy  struct {
		Idle         string `toml:"idle"`
		SuspendedTTL string `toml:"suspended_ttl"`
		MaxLifetime  string `toml:"max_lifetime"`
	} `toml:"policy"`
}

type imageDocument struct {
	Dockerfile   string   `toml:"dockerfile"`
	Devcontainer string   `toml:"devcontainer"`
	Context      *string  `toml:"context"`
	Pull         []string `toml:"pull"`
}

type serviceDocument struct {
	Image   string            `toml:"image"`
	Args    []string          `toml:"args"`
	Command []string          `toml:"command"`
	Env     map[string]string `toml:"env"`
	Volumes []string          `toml:"volumes"`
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
	if !dnsLabel.MatchString(doc.Name) {
		v.fail("name", "must be a DNS label: lowercase letters, digits and hyphens, at most 63")
	}
	spec := &Spec{
		Name:     doc.Name,
		Image:    v.image(doc.Image),
		Services: v.services(doc.Services),
	}
	if doc.Seed != nil {
		if len(*doc.Seed) == 0 {
			v.fail("seed", "must name a command when set")
		}
		spec.Seed = *doc.Seed
	}
	spec.Ready = v.ready(doc)
	spec.Deploy = v.deploy(doc)
	spec.Ports = v.ports(doc)
	spec.Secrets = v.secrets(doc.Secrets)
	spec.Policy = Policy{
		Idle:         v.duration("policy.idle", doc.Policy.Idle),
		SuspendedTTL: v.duration("policy.suspended_ttl", doc.Policy.SuspendedTTL),
		MaxLifetime:  v.duration("policy.max_lifetime", doc.Policy.MaxLifetime),
	}
	return spec
}

func (v *validator) image(doc imageDocument) Image {
	image := Image{Dockerfile: doc.Dockerfile, Devcontainer: doc.Devcontainer, Pull: doc.Pull}
	switch {
	case doc.Dockerfile == "" && doc.Devcontainer == "":
		v.fail("image", "needs a dockerfile or a devcontainer")
	case doc.Dockerfile != "" && doc.Devcontainer != "":
		v.fail("image", "takes a dockerfile or a devcontainer, not both")
	case doc.Devcontainer != "":
		v.projectPath("image.devcontainer", doc.Devcontainer)
		if doc.Context != nil {
			v.fail("image.context", "applies only to a dockerfile")
		}
	default:
		v.projectPath("image.dockerfile", doc.Dockerfile)
		image.Context = "."
		if doc.Context != nil {
			image.Context = *doc.Context
		}
		v.projectPath("image.context", image.Context)
	}
	for i, ref := range doc.Pull {
		v.pinned(fmt.Sprintf("image.pull[%d]", i), ref)
	}
	return image
}

func (v *validator) services(docs map[string]serviceDocument) map[string]Service {
	if len(docs) == 0 {
		v.fail("services", "needs at least one service")
	}
	services := make(map[string]Service, len(docs))
	for _, name := range sortedKeys(docs) {
		field := "services." + name
		doc := docs[name]
		if !dnsLabel.MatchString(name) {
			v.fail(field, "name must be a DNS label")
		}
		switch {
		case doc.Image != "" && len(doc.Command) > 0:
			v.fail(field, "takes an image or a command, not both")
		case doc.Image != "":
			v.pinned(field+".image", doc.Image)
			for i, volume := range doc.Volumes {
				host, guest, ok := strings.Cut(volume, ":")
				if !ok || !path.IsAbs(host) || !path.IsAbs(guest) {
					v.fail(fmt.Sprintf("%s.volumes[%d]", field, i), "must be <absolute guest path>:<absolute container path>")
				}
			}
		case len(doc.Command) > 0:
			if len(doc.Args) > 0 {
				v.fail(field+".args", "applies only to a container image")
			}
			if len(doc.Volumes) > 0 {
				v.fail(field+".volumes", "applies only to a container image")
			}
		default:
			v.fail(field, "needs a container image or a command")
		}
		for _, key := range sortedKeys(doc.Env) {
			if !envName.MatchString(key) {
				v.fail(field+".env."+key, "must be an environment variable name")
			}
		}
		services[name] = Service(doc)
	}
	return services
}

func (v *validator) ready(doc *document) Ready {
	ready := Ready{Command: doc.Ready.Command, Timeout: DefaultReadyTimeout}
	if len(ready.Command) == 0 {
		v.fail("ready.command", "must name the readiness check")
	}
	if doc.Ready.Timeout != nil {
		timeout, err := time.ParseDuration(*doc.Ready.Timeout)
		if err != nil || timeout <= 0 {
			v.fail("ready.timeout", "must be a positive duration such as 25s")
		}
		ready.Timeout = timeout
	}
	return ready
}

func (v *validator) deploy(doc *document) *Deploy {
	if doc.Deploy == nil {
		return nil
	}
	if len(doc.Deploy.Command) == 0 {
		v.fail("deploy.command", "must name the deploy hook")
	}
	for i, p := range doc.Deploy.Paths {
		v.projectPath(fmt.Sprintf("deploy.paths[%d]", i), p)
	}
	return &Deploy{Command: doc.Deploy.Command, Paths: doc.Deploy.Paths}
}

func (v *validator) ports(doc *document) map[string]Port {
	ports := make(map[string]Port, len(doc.Ports))
	for _, name := range sortedKeys(doc.Ports) {
		field := "ports." + name
		port := Port(doc.Ports[name])
		ports[name] = port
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
	return ports
}

func (v *validator) secrets(secrets []string) []string {
	seen := map[string]bool{}
	for i, name := range secrets {
		field := fmt.Sprintf("secrets[%d]", i)
		switch {
		case !envName.MatchString(name):
			v.fail(field, "must be an environment variable name")
		case seen[name]:
			v.fail(field, "repeats %s", name)
		}
		seen[name] = true
	}
	return secrets
}

func (v *validator) duration(field, value string) time.Duration {
	if value == "" {
		return 0
	}
	d, err := time.ParseDuration(value)
	switch {
	case err != nil:
		v.fail(field, "must be a duration such as 15m or 8h")
	case d < 0:
		v.fail(field, "must not be negative")
	default:
		return d
	}
	return 0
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
