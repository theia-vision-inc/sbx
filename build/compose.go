package build

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/google/go-containerregistry/pkg/v1/types"
)

// AgentPath and SpecPath are where the sandbox image holds the guest agent and the spec.
const (
	AgentPath = "/usr/local/bin/sbx-agent"
	SpecPath  = "/sbx/sbx.toml"
)

// compose pushes to tag the image at baseTag plus one layer holding the agent and the spec, with the agent as its entrypoint, run as root.
func compose(ctx context.Context, baseTag, tag, arch string, agent, specFile []byte) error {
	options := []remote.Option{remote.WithContext(ctx), remote.WithAuthFromKeychain(authn.DefaultKeychain)}
	baseRef, err := name.NewTag(baseTag)
	if err != nil {
		return &RegistryError{Ref: baseTag, Err: err}
	}
	base, err := remote.Image(baseRef, append(options, remote.WithPlatform(v1.Platform{OS: "linux", Architecture: arch}))...)
	if err != nil {
		return &RegistryError{Ref: baseTag, Err: err}
	}
	manifestType, err := base.MediaType()
	if err != nil {
		return &RegistryError{Ref: baseTag, Err: err}
	}
	layerType := types.DockerLayer
	if manifestType == types.OCIManifestSchema1 {
		layerType = types.OCILayer
	}
	layerTar, err := guestLayer(agent, specFile)
	if err != nil {
		return err
	}
	layer, err := tarball.LayerFromOpener(func() (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(layerTar)), nil
	}, tarball.WithMediaType(layerType))
	if err != nil {
		return err
	}
	img, err := mutate.Append(base, mutate.Addendum{Layer: layer})
	if err != nil {
		return err
	}
	config, err := img.ConfigFile()
	if err != nil {
		return &RegistryError{Ref: baseTag, Err: err}
	}
	guest := config.Config
	guest.Entrypoint = []string{AgentPath, SpecPath}
	guest.Cmd = nil
	guest.User = ""
	if img, err = mutate.Config(img, guest); err != nil {
		return &RegistryError{Ref: baseTag, Err: err}
	}
	ref, err := name.NewTag(tag)
	if err != nil {
		return &RegistryError{Ref: tag, Err: err}
	}
	if err := remote.Write(ref, img, options...); err != nil {
		return &RegistryError{Ref: tag, Err: err}
	}
	return nil
}

// guestLayer is a tar of the agent and the spec at their in-guest paths, owned by root with a fixed time so it is reproducible.
func guestLayer(agent, specFile []byte) ([]byte, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, file := range []struct {
		path string
		mode int64
		body []byte
	}{{AgentPath, 0o755, agent}, {SpecPath, 0o644, specFile}} {
		header := &tar.Header{Typeflag: tar.TypeReg, Name: file.path[1:], Mode: file.mode, Size: int64(len(file.body)), ModTime: time.Unix(0, 0)}
		if err := tw.WriteHeader(header); err != nil {
			return nil, err
		}
		if _, err := tw.Write(file.body); err != nil {
			return nil, err
		}
	}
	err := tw.Close()
	return buf.Bytes(), err
}
