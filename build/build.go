// Package build turns a project spec into content-addressed sandbox images, one per architecture, in an OCI registry.
package build

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/theia-vision-inc/sbx/spec"
)

// ImageKey is the hex sha256 of everything that goes into a sandbox image; it is the same on every architecture.
type ImageKey string

// Builder builds sandbox images into one OCI repository, tagged <Repo>:<key>-<arch>.
type Builder struct {
	Repo string
	S3   *S3Cache
	CLI  CLI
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

func (e *RegistryError) Error() string { return fmt.Sprintf("registry %s: %v", e.Ref, e.Err) }

func (e *RegistryError) Unwrap() error { return e.Err }

// Build returns the spec's image key, first building and pushing each of archs whose image the registry lacks.
func (b Builder) Build(ctx context.Context, dir string, s *spec.Spec, archs []string) (ImageKey, error) {
	key, err := imageKey(dir, s)
	if err != nil {
		return "", err
	}
	for _, arch := range archs {
		tag := b.tag(key, arch)
		built, err := exists(ctx, tag)
		if err != nil {
			return "", err
		}
		if built {
			continue
		}
		args := b.command(dir, s, arch, tag)
		if err := b.CLI(ctx, args); err != nil {
			return "", err
		}
		if built, err = exists(ctx, tag); err != nil {
			return "", err
		}
		if !built {
			return "", &CLIError{Args: args, Err: errors.New("exited 0 without pushing the image")}
		}
	}
	return key, nil
}

// Built reports whether the repository holds key's image for arch.
func (b Builder) Built(ctx context.Context, key ImageKey, arch string) (bool, error) {
	return exists(ctx, b.tag(key, arch))
}

func (b Builder) tag(key ImageKey, arch string) string {
	return fmt.Sprintf("%s:%s-%s", b.Repo, key, arch)
}

func exists(ctx context.Context, tag string) (bool, error) {
	ref, err := name.NewTag(tag)
	if err != nil {
		return false, &RegistryError{Ref: tag, Err: err}
	}
	_, err = remote.Head(ref, remote.WithContext(ctx), remote.WithAuthFromKeychain(authn.DefaultKeychain))
	var status *transport.Error
	switch {
	case err == nil:
		return true, nil
	case errors.As(err, &status) && (status.StatusCode == http.StatusNotFound || status.StatusCode == http.StatusUnauthorized || status.StatusCode == http.StatusForbidden):
		return false, nil
	default:
		return false, &RegistryError{Ref: tag, Err: err}
	}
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
