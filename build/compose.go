package build

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"github.com/google/go-containerregistry/pkg/v1/types"
)

// AgentPath, SpecPath and ImagesPath are where the sandbox image holds the guest agent, the spec and the pulled images.
const (
	AgentPath  = "/usr/local/bin/sbx-agent"
	SpecPath   = "/sbx/sbx.toml"
	ImagesPath = "/sbx/images"
)

// compose pushes to tag the image at baseTag plus the pulled images' layer, when pull names any, and the guest layer, run as root.
func compose(ctx context.Context, baseTag, tag, arch string, agent, specFile []byte, pull []string) error {
	options := []remote.Option{remote.WithContext(ctx), remote.WithAuthFromKeychain(authn.DefaultKeychain)}
	platform := remote.WithPlatform(v1.Platform{OS: "linux", Architecture: arch})
	baseRef, err := name.NewTag(baseTag)
	if err != nil {
		return &RegistryError{Ref: baseTag, Err: err}
	}
	base, err := remote.Image(baseRef, append(options, platform)...)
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
	var layers []mutate.Addendum
	if len(pull) > 0 {
		scratch, err := os.MkdirTemp("", "sbx-images-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(scratch)
		file, err := imagesLayer(scratch, pull, append(options, platform))
		if err != nil {
			return err
		}
		layer, err := tarball.LayerFromFile(file, tarball.WithMediaType(layerType))
		if err != nil {
			return err
		}
		layers = append(layers, mutate.Addendum{Layer: layer})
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
	img, err := mutate.Append(base, append(layers, mutate.Addendum{Layer: layer})...)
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
		if err := writeEntry(tw, file.path[1:], file.mode, int64(len(file.body)), bytes.NewReader(file.body)); err != nil {
			return nil, err
		}
	}
	err := tw.Close()
	return buf.Bytes(), err
}

// imagesLayer writes under scratch, and returns the path of, a layer tar holding an OCI layout archive of each ref at <ImagesPath>/<i>.tar.
func imagesLayer(scratch string, pull []string, options []remote.Option) (string, error) {
	path := filepath.Join(scratch, "layer.tar")
	out, err := os.Create(path)
	if err != nil {
		return "", err
	}
	defer out.Close()
	tw := tar.NewWriter(out)
	for i, ref := range pull {
		archive := filepath.Join(scratch, strconv.Itoa(i)+".tar")
		if err := writeArchive(archive, ref, options); err != nil {
			return "", err
		}
		f, err := os.Open(archive)
		if err != nil {
			return "", err
		}
		info, err := f.Stat()
		if err == nil {
			err = writeEntry(tw, fmt.Sprintf("%s/%d.tar", ImagesPath[1:], i), 0o644, info.Size(), f)
		}
		f.Close()
		if err == nil {
			err = os.Remove(archive)
		}
		if err != nil {
			return "", err
		}
	}
	if err := tw.Close(); err != nil {
		return "", err
	}
	return path, out.Close()
}

// writeArchive writes to path an OCI layout tar of ref's root descriptor, named by ref, and of the one image the platform option picks.
func writeArchive(path, ref string, options []remote.Option) error {
	parsed, err := name.ParseReference(ref)
	if err != nil {
		return &RegistryError{Ref: ref, Err: err}
	}
	root, err := remote.Get(parsed, options...)
	if err != nil {
		return &RegistryError{Ref: ref, Err: err}
	}
	img, err := root.Image()
	if err != nil {
		return &RegistryError{Ref: ref, Err: err}
	}
	manifest, err := img.RawManifest()
	if err != nil {
		return &RegistryError{Ref: ref, Err: err}
	}
	config, err := img.RawConfigFile()
	if err != nil {
		return &RegistryError{Ref: ref, Err: err}
	}
	layers, err := img.Layers()
	if err != nil {
		return &RegistryError{Ref: ref, Err: err}
	}
	descriptor := root.Descriptor
	descriptor.Annotations = map[string]string{"io.containerd.image.name": ref}
	index, err := json.Marshal(v1.IndexManifest{SchemaVersion: 2, MediaType: types.OCIImageIndex, Manifests: []v1.Descriptor{descriptor}})
	if err != nil {
		return err
	}
	out, err := os.Create(path)
	if err != nil {
		return err
	}
	defer out.Close()
	tw := tar.NewWriter(out)
	blob := func(digest v1.Hash, body []byte) error {
		return writeEntry(tw, blobPath(digest), 0o644, int64(len(body)), bytes.NewReader(body))
	}
	if err := writeEntry(tw, "oci-layout", 0o644, int64(len(ociLayout)), strings.NewReader(ociLayout)); err != nil {
		return err
	}
	if err := writeEntry(tw, "index.json", 0o644, int64(len(index)), bytes.NewReader(index)); err != nil {
		return err
	}
	if root.MediaType.IsIndex() {
		if err := blob(root.Digest, root.Manifest); err != nil {
			return err
		}
	}
	digest, err := img.Digest()
	if err != nil {
		return &RegistryError{Ref: ref, Err: err}
	}
	if err := blob(digest, manifest); err != nil {
		return err
	}
	configDigest, err := img.ConfigName()
	if err != nil {
		return &RegistryError{Ref: ref, Err: err}
	}
	if err := blob(configDigest, config); err != nil {
		return err
	}
	for _, layer := range layers {
		if err := writeLayer(tw, layer); err != nil {
			return &RegistryError{Ref: ref, Err: err}
		}
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return out.Close()
}

func writeLayer(tw *tar.Writer, layer v1.Layer) error {
	digest, err := layer.Digest()
	if err != nil {
		return err
	}
	size, err := layer.Size()
	if err != nil {
		return err
	}
	body, err := layer.Compressed()
	if err != nil {
		return err
	}
	defer body.Close()
	return writeEntry(tw, blobPath(digest), 0o644, size, body)
}

func blobPath(digest v1.Hash) string {
	return "blobs/" + digest.Algorithm + "/" + digest.Hex
}

// writeEntry writes a regular file owned by root with a fixed time, so the tar is reproducible.
func writeEntry(tw *tar.Writer, name string, mode, size int64, body io.Reader) error {
	if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: name, Mode: mode, Size: size, ModTime: time.Unix(0, 0)}); err != nil {
		return err
	}
	_, err := io.Copy(tw, body)
	return err
}

const ociLayout = `{"imageLayoutVersion":"1.0.0"}`
