// Package build turns a project spec into content-addressed sandbox images, one per architecture, in an OCI registry.
package build

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/theia-vision-inc/sbx/spec"
)

// ImageKey is the hex sha256 of everything that goes into a sandbox image; it is the same on every architecture.
type ImageKey string

// Builder builds sandbox images into one OCI repository, tagged <Repo>:<key>-<arch>, from user images tagged <Repo>:<base key>-<arch>-base.
type Builder struct {
	Repo string
	S3   *S3Cache
	CLI  CLI
	// Agent maps each architecture to the path of its linux sbx-agent binary.
	Agent map[string]string
}

// S3Cache keeps the BuildKit layer cache in an S3 bucket instead of the repository's cache-<name>-<arch> tags.
type S3Cache struct {
	Bucket string
	Region string
}

// RegistryError is a registry failure, or a repository that isn't a valid reference, while checking for a built image.
type RegistryError struct {
	Ref string
	Err error
}

func accessDenied(status int) bool {
	return status == http.StatusUnauthorized || status == http.StatusForbidden
}

func (e *RegistryError) Error() string {
	var status *transport.Error
	if errors.As(e.Err, &status) && accessDenied(status.StatusCode) {
		if ref, err := name.NewTag(e.Ref); err == nil {
			return fmt.Sprintf("registry %s: access denied; log in to %s and check pull permissions for reads or push permissions for writes: %v", e.Ref, ref.RegistryStr(), e.Err)
		}
	}
	return fmt.Sprintf("registry %s: %v", e.Ref, e.Err)
}

func (e *RegistryError) Unwrap() error { return e.Err }

// Build returns the image key of the spec loaded from file and the archs it built, first building and pushing each of archs whose image the registry lacks.
func (b Builder) Build(ctx context.Context, file string, s *spec.Spec, archs []string) (ImageKey, []string, error) {
	for _, arch := range archs {
		if b.Agent[arch] == "" {
			return "", nil, fmt.Errorf("no sbx-agent binary for %s: Builder.Agent names none", arch)
		}
	}
	dir, err := filepath.Abs(filepath.Dir(file))
	if err != nil {
		return "", nil, err
	}
	specFile, err := os.ReadFile(file)
	if err != nil {
		return "", nil, err
	}
	agents := make(map[string][]byte, len(b.Agent))
	for arch, path := range b.Agent {
		if agents[arch], err = os.ReadFile(path); err != nil {
			return "", nil, fmt.Errorf("sbx-agent binary for %s: %w", arch, err)
		}
	}
	base, err := baseKey(dir, s)
	if err != nil {
		return "", nil, err
	}
	key, err := imageKey(base, specFile, agents)
	if err != nil {
		return "", nil, err
	}
	built := []string{}
	for _, arch := range archs {
		tag := b.tag(key, arch)
		ok, err := exists(ctx, tag, true)
		if err != nil {
			return "", nil, err
		}
		if ok {
			continue
		}
		baseTag := fmt.Sprintf("%s:%s-%s-base", b.Repo, base, arch)
		if err := b.buildBase(ctx, dir, s, arch, baseTag); err != nil {
			return "", nil, err
		}
		if err := compose(ctx, baseTag, tag, arch, agents[arch], specFile, s.Image.Pull); err != nil {
			return "", nil, err
		}
		built = append(built, arch)
	}
	return key, built, nil
}

// buildBase builds and pushes the user's image to baseTag unless the registry holds it already.
func (b Builder) buildBase(ctx context.Context, dir string, s *spec.Spec, arch, baseTag string) error {
	built, err := exists(ctx, baseTag, true)
	if err != nil || built {
		return err
	}
	args := b.command(dir, s, arch, baseTag)
	if err := b.CLI(ctx, args); err != nil {
		return err
	}
	if built, err = exists(ctx, baseTag, false); err != nil {
		return err
	}
	if !built {
		return &CLIError{Args: args, Err: errors.New("exited 0 without pushing the image")}
	}
	return nil
}

// Built reports whether the repository holds key's image for arch.
func (b Builder) Built(ctx context.Context, key ImageKey, arch string) (bool, error) {
	return exists(ctx, b.tag(key, arch), false)
}

func (b Builder) tag(key ImageKey, arch string) string {
	return fmt.Sprintf("%s:%s-%s", b.Repo, key, arch)
}

func exists(ctx context.Context, tag string, beforePush bool) (bool, error) {
	ref, err := name.NewTag(tag)
	if err != nil {
		return false, &RegistryError{Ref: tag, Err: err}
	}
	_, err = remote.Head(ref, remote.WithContext(ctx), remote.WithAuthFromKeychain(authn.DefaultKeychain))
	if err == nil {
		return true, nil
	}
	var status *transport.Error
	if errors.As(err, &status) && (status.StatusCode == http.StatusNotFound || beforePush && accessDenied(status.StatusCode)) {
		return false, nil
	}
	return false, &RegistryError{Ref: tag, Err: err}
}

func (b Builder) command(dir string, s *spec.Spec, arch, tag string) []string {
	platform := "linux/" + arch
	cacheFrom := fmt.Sprintf("type=registry,ref=%s:cache-%s-%s", b.Repo, s.Name, arch)
	if b.S3 != nil {
		cacheFrom = fmt.Sprintf("type=s3,region=%s,bucket=%s,name=%s-%s", b.S3.Region, b.S3.Bucket, s.Name, arch)
	}
	cacheTo := cacheFrom + ",mode=max"
	if s.Image.Devcontainer != "" {
		return []string{
			"devcontainer", "build",
			"--workspace-folder", dir,
			"--config", filepath.Join(dir, filepath.FromSlash(s.Image.Devcontainer)),
			"--image-name", tag,
			"--platform", platform,
			"--push",
			"--cache-from", cacheFrom,
			"--cache-to", cacheTo,
		}
	}
	return []string{
		"docker", "buildx", "build",
		"--platform", platform,
		"--file", filepath.Join(dir, filepath.FromSlash(s.Image.Dockerfile)),
		"--tag", tag,
		"--push",
		"--cache-from", cacheFrom,
		"--cache-to", cacheTo,
		dir,
	}
}
