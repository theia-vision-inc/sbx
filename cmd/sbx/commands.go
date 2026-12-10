package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/theia-vision-inc/sbx/build"
	"github.com/theia-vision-inc/sbx/pin"
	"github.com/theia-vision-inc/sbx/provider"
	"github.com/theia-vision-inc/sbx/spec"
)

// sandboxJSON is how every command prints a sandbox; empty fields are left out.
type sandboxJSON struct {
	ID      string            `json:"id"`
	State   string            `json:"state,omitempty"`
	Image   build.ImageKey    `json:"image,omitempty"`
	Arch    string            `json:"arch,omitempty"`
	Expires time.Time         `json:"expires,omitzero"`
	URLs    map[string]string `json:"urls,omitempty"`
}

func sandboxOf(sb provider.Sandbox) sandboxJSON {
	return sandboxJSON{ID: sb.ID, State: sb.State, Image: sb.Image, Arch: sb.Arch, Expires: sb.Expires.UTC()}
}

type imageJSON struct {
	Image build.ImageKey `json:"image"`
	Archs []string       `json:"archs"`
	Built []string       `json:"built"`
	Pin   string         `json:"pin,omitempty"`
}

func (s *session) print(v any) error {
	return json.NewEncoder(s.sys.stdout).Encode(v)
}

func buildCommand(ctx context.Context, s *session, args []string) error {
	s.flagSet()
	if _, err := s.parse(args, 0, 0); err != nil {
		return err
	}
	c, _, p, err := s.load(ctx)
	if err != nil {
		return err
	}
	archs := p.Capabilities().Archs
	_, key, built, err := s.build(ctx, c, archs)
	if err != nil {
		return err
	}
	return s.print(imageJSON{Image: key, Archs: archs, Built: built})
}

// build builds the spec's image for archs and returns the spec with the key and the archs it built.
func (s *session) build(ctx context.Context, c *config, archs []string) (*spec.Spec, build.ImageKey, []string, error) {
	if err := c.need("build.repo", c.Build.Repo, "names the OCI repository images are pushed to"); err != nil {
		return nil, "", nil, err
	}
	agents := map[string]string{}
	for arch, path := range map[string]string{"arm64": c.Build.Agent.ARM64, "amd64": c.Build.Agent.AMD64} {
		if path != "" {
			agents[arch] = path
		}
	}
	for _, arch := range archs {
		if err := c.need("build.agent."+arch, agents[arch], "names the sbx-agent binary built for linux/"+arch); err != nil {
			return nil, "", nil, err
		}
	}
	sp, _, err := s.spec()
	if err != nil {
		return nil, "", nil, err
	}
	b := build.Builder{Repo: c.Build.Repo, CLI: s.sys.build, Agent: agents}
	if cache := c.Build.S3Cache; cache != nil {
		b.S3 = &build.S3Cache{Bucket: cache.Bucket, Region: cache.Region}
	}
	s.log.Info("Building the sandbox image", "spec", s.specFile, "archs", archs)
	key, built, err := b.Build(ctx, s.specFile, sp, archs)
	return sp, key, built, err
}

func publishCommand(ctx context.Context, s *session, args []string) error {
	pinName := s.flagSet().String("pin", "", "the pin to move (default the spec's name)")
	if _, err := s.parse(args, 0, 0); err != nil {
		return err
	}
	c, name, p, err := s.load(ctx)
	if err != nil {
		return err
	}
	store, err := openPins(ctx, c)
	if err != nil {
		return err
	}
	archs := p.Capabilities().Archs
	sp, key, built, err := s.build(ctx, c, archs)
	if err != nil {
		return err
	}
	for _, arch := range archs {
		s.log.Info("Publishing the image", "provider", name, "image", key, "arch", arch)
		if err := p.Publish(ctx, key, arch); err != nil {
			return err
		}
	}
	if *pinName == "" {
		*pinName = sp.Name
	}
	if err := store.Pin(ctx, *pinName, key); err != nil {
		return err
	}
	s.log.Info("Pin moved", "pin", *pinName, "image", key)
	return s.print(imageJSON{Image: key, Archs: archs, Built: built, Pin: *pinName})
}

func newCommand(ctx context.Context, s *session, args []string) error {
	pinName := s.flagSet().String("pin", "", "the pin to launch (default the spec's name)")
	if _, err := s.parse(args, 0, 0); err != nil {
		return err
	}
	sp, _, err := s.spec()
	if err != nil {
		return err
	}
	secrets, err := s.secrets(sp)
	if err != nil {
		return err
	}
	c, name, p, err := s.load(ctx)
	if err != nil {
		return err
	}
	if err := c.need("domain", c.Domain, "names the public domain sandboxes are named under"); err != nil {
		return err
	}
	env, err := c.launchEnv(name, sp.Secrets)
	if err != nil {
		return err
	}
	if *pinName == "" {
		*pinName = sp.Name
	}
	key, err := resolvePin(ctx, c, *pinName)
	if err != nil {
		return err
	}
	caps := p.Capabilities()
	if len(caps.Archs) == 0 {
		return fmt.Errorf("%s declares no architecture it runs", name)
	}
	if caps.MaxLifetime > 0 {
		s.log.Info("The provider ends every sandbox after its maximum lifetime", "provider", name, "max_lifetime", caps.MaxLifetime)
	}
	arch := caps.Archs[0]
	if err := c.need("build.repo", c.Build.Repo, "names the OCI repository images are pushed to"); err != nil {
		return err
	}
	built, err := build.Builder{Repo: c.Build.Repo}.Built(ctx, key, arch)
	if err != nil {
		return err
	}
	if !built {
		return fmt.Errorf("pin %s's image %s was never built for %s, the architecture %s runs; run sbx publish --provider %s", *pinName, key, arch, name, name)
	}
	if err := p.Publish(ctx, key, arch); err != nil {
		return err
	}
	s.log.Info("Launching a sandbox", "provider", name, "image", key, "arch", arch)
	sb, err := p.Launch(ctx, provider.LaunchOptions{Image: key, Arch: arch, Spec: sp, Secrets: secrets, Env: env})
	if err != nil {
		return err
	}
	out := sandboxOf(*sb)
	out.URLs = urls(sp, c.Domain, sb.ID)
	return s.print(out)
}

func recreateCommand(ctx context.Context, s *session, args []string) error {
	s.flagSet()
	rest, err := s.parse(args, 1, 1)
	if err != nil {
		return err
	}
	sp, _, err := s.spec()
	if err != nil {
		return err
	}
	secrets, err := s.secrets(sp)
	if err != nil {
		return err
	}
	c, name, p, err := s.load(ctx)
	if err != nil {
		return err
	}
	if err := c.need("domain", c.Domain, "names the public domain sandboxes are named under"); err != nil {
		return err
	}
	env, err := c.launchEnv(name, sp.Secrets)
	if err != nil {
		return err
	}
	id, err := resolveID(ctx, p, rest[0])
	if errors.As(err, new(*provider.NotFoundError)) {
		id, err = rest[0], nil
	}
	if err != nil {
		return err
	}
	old, err := p.Get(ctx, id)
	if err != nil {
		return err
	}
	s.log.Info("Recreating a sandbox on its image", "id", old.ID, "state", old.State, "image", old.Image, "arch", old.Arch)
	sb, err := provider.Recreate(ctx, p, *old, provider.LaunchOptions{Spec: sp, Secrets: secrets, Env: env})
	if err != nil {
		if sb != nil {
			s.log.Error("The new sandbox runs, but the old one was not terminated", "id", sb.ID, "old_id", old.ID)
		}
		return err
	}
	out := sandboxOf(*sb)
	out.URLs = urls(sp, c.Domain, sb.ID)
	return s.print(out)
}

func (s *session) secrets(sp *spec.Spec) (map[string]string, error) {
	values := map[string]string{}
	var missing []string
	for _, name := range sp.Secrets {
		value, ok := s.sys.lookupEnv(name)
		if !ok {
			missing = append(missing, name)
		}
		values[name] = value
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("the spec's secrets come from the environment, which lacks %s", strings.Join(missing, ", "))
	}
	return values, nil
}

func openPins(ctx context.Context, c *config) (*pin.Store, error) {
	if err := c.need("pins", c.Pins, "names the pin store"); err != nil {
		return nil, err
	}
	return pin.Open(ctx, c.Pins)
}

func resolvePin(ctx context.Context, c *config, name string) (build.ImageKey, error) {
	store, err := openPins(ctx, c)
	if err != nil {
		return "", err
	}
	key, err := store.Resolve(ctx, name)
	if errors.Is(err, pin.ErrNotFound) {
		return "", fmt.Errorf("%w; run sbx publish --pin %s", err, name)
	}
	return key, err
}

func urls(sp *spec.Spec, domain, id string) map[string]string {
	out := map[string]string{}
	for name, port := range sp.Ports {
		host := name + "-" + id + "." + domain
		if port.Protocol == spec.ProtocolHTTPS {
			out[name] = "https://" + host
		} else {
			out[name] = fmt.Sprintf("tls://%s:%d", host, port.Public)
		}
	}
	return out
}

// resolveID finds the one live sandbox whose id is, or starts with, prefix.
func resolveID(ctx context.Context, p provider.Provider, prefix string) (string, error) {
	sandboxes, err := p.List(ctx)
	if err != nil {
		return "", err
	}
	var matches []string
	for _, sb := range sandboxes {
		if sb.ID == prefix {
			return sb.ID, nil
		}
		if strings.HasPrefix(sb.ID, prefix) {
			matches = append(matches, sb.ID)
		}
	}
	switch len(matches) {
	case 0:
		return "", &provider.NotFoundError{ID: prefix}
	case 1:
		return matches[0], nil
	}
	slices.Sort(matches)
	return "", fmt.Errorf("id prefix %s is ambiguous: it matches %s", prefix, strings.Join(matches, ", "))
}

func lsCommand(ctx context.Context, s *session, args []string) error {
	s.flagSet()
	if _, err := s.parse(args, 0, 0); err != nil {
		return err
	}
	_, _, p, err := s.load(ctx)
	if err != nil {
		return err
	}
	sandboxes, err := p.List(ctx)
	if err != nil {
		return err
	}
	out := make([]sandboxJSON, 0, len(sandboxes))
	for _, sb := range sandboxes {
		out = append(out, sandboxOf(sb))
	}
	return s.print(out)
}

func urlCommand(ctx context.Context, s *session, args []string) error {
	s.flagSet()
	rest, err := s.parse(args, 1, 1)
	if err != nil {
		return err
	}
	sp, _, err := s.spec()
	if err != nil {
		return err
	}
	c, _, p, err := s.load(ctx)
	if err != nil {
		return err
	}
	if err := c.need("domain", c.Domain, "names the public domain sandboxes are named under"); err != nil {
		return err
	}
	id, err := resolveID(ctx, p, rest[0])
	if err != nil {
		return err
	}
	return s.print(sandboxJSON{ID: id, URLs: urls(sp, c.Domain, id)})
}

func execCommand(ctx context.Context, s *session, args []string) error {
	s.flagSet()
	rest, err := s.parse(args, 2, -1)
	if err != nil {
		return err
	}
	command := rest[1:]
	if command[0] == "--" {
		command = command[1:]
	}
	if len(command) == 0 {
		s.flags.Usage()
		return usageError{}
	}
	_, _, p, err := s.load(ctx)
	if err != nil {
		return err
	}
	id, err := resolveID(ctx, p, rest[0])
	if err != nil {
		return err
	}
	code, err := p.Exec(ctx, id, command, nil, s.sys.stdout, s.sys.stderr)
	if err != nil {
		return err
	}
	if code != 0 {
		return exitCode(code)
	}
	return nil
}

func resumeCommand(ctx context.Context, s *session, args []string) error {
	s.flagSet()
	rest, err := s.parse(args, 1, 1)
	if err != nil {
		return err
	}
	_, _, p, err := s.load(ctx)
	if err != nil {
		return err
	}
	id, err := resolveID(ctx, p, rest[0])
	if err != nil {
		return err
	}
	if err := p.Resume(ctx, id); err != nil {
		return err
	}
	sb, err := p.Get(ctx, id)
	if err != nil {
		return err
	}
	return s.print(sandboxOf(*sb))
}

func rmCommand(ctx context.Context, s *session, args []string) error {
	s.flagSet()
	rest, err := s.parse(args, 1, 1)
	if err != nil {
		return err
	}
	_, _, p, err := s.load(ctx)
	if err != nil {
		return err
	}
	id, err := resolveID(ctx, p, rest[0])
	if errors.As(err, new(*provider.NotFoundError)) {
		id, err = rest[0], nil
	}
	if err != nil {
		return err
	}
	if err := p.Terminate(ctx, id); err != nil {
		return err
	}
	return s.print(sandboxJSON{ID: id})
}

// capabilitiesJSON is how capabilities prints a provider's Capabilities; max_lifetime is a Go duration, left out when there is no cap.
type capabilitiesJSON struct {
	Isolation      string   `json:"isolation"`
	Hosting        string   `json:"hosting"`
	MemorySnapshot bool     `json:"memory_snapshot"`
	AutoResume     bool     `json:"auto_resume"`
	MaxLifetime    string   `json:"max_lifetime,omitempty"`
	RawTCP         bool     `json:"raw_tcp"`
	Archs          []string `json:"archs"`
	MemoryQuota    string   `json:"memory_quota,omitempty"`
}

func versionCommand(ctx context.Context, s *session, args []string) error {
	s.flagSet()
	if _, err := s.parse(args, 0, 0); err != nil {
		return err
	}
	return s.print(struct {
		Version string `json:"version"`
	}{s.sys.version})
}

func capabilitiesCommand(ctx context.Context, s *session, args []string) error {
	s.flagSet()
	if _, err := s.parse(args, 0, 0); err != nil {
		return err
	}
	_, _, p, err := s.load(ctx)
	if err != nil {
		return err
	}
	caps := p.Capabilities()
	out := capabilitiesJSON{
		Isolation:      caps.Isolation,
		Hosting:        caps.Hosting,
		MemorySnapshot: caps.MemorySnapshot,
		AutoResume:     caps.AutoResume,
		RawTCP:         caps.RawTCP,
		Archs:          caps.Archs,
		MemoryQuota:    caps.MemoryQuota,
	}
	if caps.MaxLifetime > 0 {
		out.MaxLifetime = caps.MaxLifetime.String()
	}
	return s.print(out)
}
