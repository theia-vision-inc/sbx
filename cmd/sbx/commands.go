package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/theia-vision-inc/sbx/build"
	"github.com/theia-vision-inc/sbx/pin"
	"github.com/theia-vision-inc/sbx/provider"
	"github.com/theia-vision-inc/sbx/spec"
)

var imageKey = regexp.MustCompile(`^[0-9a-f]{64}$`)

// sandboxJSON is how every command prints a sandbox; empty fields are left out.
type sandboxJSON struct {
	ID      string            `json:"id"`
	State   string            `json:"state,omitempty"`
	Image   build.ImageKey    `json:"image,omitempty"`
	Arch    string            `json:"arch,omitempty"`
	Expires *time.Time        `json:"expires,omitempty"`
	URLs    map[string]string `json:"urls,omitempty"`
}

func sandboxOf(sb provider.Sandbox) sandboxJSON {
	out := sandboxJSON{ID: sb.ID, State: sb.State, Image: sb.Image, Arch: sb.Arch}
	if !sb.Expires.IsZero() {
		expires := sb.Expires.UTC()
		out.Expires = &expires
	}
	return out
}

type imageJSON struct {
	Image build.ImageKey `json:"image"`
	Archs []string       `json:"archs"`
	Pin   string         `json:"pin,omitempty"`
}

func (s *session) print(v any) error {
	return json.NewEncoder(s.sys.stdout).Encode(v)
}

func buildCommand(ctx context.Context, s *session, args []string) error {
	var asked []string
	s.flagSet().Func("arch", "an architecture to build, one of the provider's (repeatable; default all of them)", func(arch string) error {
		asked = append(asked, arch)
		return nil
	})
	if _, err := s.parse(args, 0, 0); err != nil {
		return err
	}
	c, name, p, err := s.load(ctx)
	if err != nil {
		return err
	}
	archs := p.Capabilities().Archs
	for _, arch := range asked {
		if !slices.Contains(archs, arch) {
			return fmt.Errorf("%s runs %s, not %s", name, strings.Join(archs, " and "), arch)
		}
	}
	if len(asked) > 0 {
		archs = asked
	}
	key, err := s.build(ctx, c, archs)
	if err != nil {
		return err
	}
	return s.print(imageJSON{Image: key, Archs: archs})
}

func (s *session) build(ctx context.Context, c *config, archs []string) (build.ImageKey, error) {
	if err := c.need("build.repo", c.Build.Repo, "names the OCI repository images are pushed to"); err != nil {
		return "", err
	}
	sp, dir, err := s.spec()
	if err != nil {
		return "", err
	}
	b := build.Builder{Repo: c.Build.Repo, CLI: s.sys.build}
	if cache := c.Build.S3Cache; cache != nil {
		b.S3 = &build.S3Cache{Bucket: cache.Bucket, Region: cache.Region}
	}
	s.log.Info("Building the sandbox image", "spec", s.specFile, "archs", archs)
	return b.Build(ctx, dir, sp, archs)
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
	if err := c.need("pins", c.Pins, "names the pin store"); err != nil {
		return err
	}
	archs := p.Capabilities().Archs
	key, err := s.build(ctx, c, archs)
	if err != nil {
		return err
	}
	for _, arch := range archs {
		s.log.Info("Publishing the image", "provider", name, "image", key, "arch", arch)
		if err := p.Publish(ctx, key, arch); err != nil {
			return err
		}
	}
	sp, _, err := s.spec()
	if err != nil {
		return err
	}
	if *pinName == "" {
		*pinName = sp.Name
	}
	store, err := pin.Open(ctx, c.Pins)
	if err != nil {
		return err
	}
	if err := store.Pin(ctx, *pinName, key); err != nil {
		return err
	}
	s.log.Info("Pin moved", "pin", *pinName, "image", key)
	return s.print(imageJSON{Image: key, Archs: archs, Pin: *pinName})
}

func newCommand(ctx context.Context, s *session, args []string) error {
	flags := s.flagSet()
	pinName := flags.String("pin", "", "the pin to launch (default the spec's name)")
	image := flags.String("image", "", "an image key to launch instead of a pin")
	if _, err := s.parse(args, 0, 0); err != nil {
		return err
	}
	switch {
	case *pinName != "" && *image != "":
		return s.refuse("new takes --pin or --image, not both")
	case *image != "" && !imageKey.MatchString(*image):
		return s.refuse("--image takes an image key: 64 lowercase hex digits")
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
	key := build.ImageKey(*image)
	if key == "" {
		if *pinName == "" {
			*pinName = sp.Name
		}
		if key, err = s.resolvePin(ctx, c, *pinName); err != nil {
			return err
		}
	}
	caps := p.Capabilities()
	if len(caps.Archs) == 0 {
		return fmt.Errorf("%s declares no architecture it runs", name)
	}
	if caps.MaxLifetime > 0 {
		s.log.Info("The provider ends every sandbox after its maximum lifetime", "provider", name, "max_lifetime", caps.MaxLifetime)
	}
	arch := caps.Archs[0]
	if err := p.Publish(ctx, key, arch); err != nil {
		return err
	}
	s.log.Info("Launching a sandbox", "provider", name, "image", key, "arch", arch)
	sb, err := p.Launch(ctx, provider.LaunchOptions{Image: key, Arch: arch, Spec: sp, Secrets: secrets})
	if err != nil {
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

func (s *session) resolvePin(ctx context.Context, c *config, name string) (build.ImageKey, error) {
	if err := c.need("pins", c.Pins, "names the pin store"); err != nil {
		return "", err
	}
	store, err := pin.Open(ctx, c.Pins)
	if err != nil {
		return "", err
	}
	key, err := store.Resolve(ctx, name)
	if errors.Is(err, pin.ErrNotFound) {
		return "", fmt.Errorf("%w; run sbx publish --pin %s, or pass --image", err, name)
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
	rest, err := s.parse(args, 1, 2)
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
	all := urls(sp, c.Domain, id)
	if len(rest) == 2 {
		u, ok := all[rest[1]]
		if !ok {
			return fmt.Errorf("the spec has no port %s; it has %s", rest[1], strings.Join(slices.Sorted(maps.Keys(all)), ", "))
		}
		all = map[string]string{rest[1]: u}
	}
	return s.print(sandboxJSON{ID: id, URLs: all})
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
