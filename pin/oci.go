package pin

import (
	"context"
	"errors"
	"net/http"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/google/go-containerregistry/pkg/v1/static"
	"github.com/google/go-containerregistry/pkg/v1/types"
)

const annotation = "com.github.theia-vision-inc.sbx.image-key"

type ociBackend struct{ repo name.Repository }

func openOCI(repo string) (*ociBackend, error) {
	ref, err := name.NewRepository(repo, name.StrictValidation)
	if err != nil {
		return nil, err
	}
	return &ociBackend{repo: ref}, nil
}

func (o *ociBackend) put(ctx context.Context, pinName, value string) error {
	artifact := mutate.MediaType(empty.Image, types.OCIManifestSchema1)
	artifact = mutate.ConfigMediaType(artifact, types.OCIConfigJSON)
	artifact, err := mutate.AppendLayers(artifact, static.NewLayer([]byte("{}"), "application/vnd.oci.empty.v1+json"))
	if err != nil {
		return err
	}
	artifact = mutate.Annotations(artifact, map[string]string{annotation: value}).(v1.Image)
	return remote.Write(o.tag(pinName), artifact, remote.WithContext(ctx), remote.WithAuthFromKeychain(authn.DefaultKeychain))
}

func (o *ociBackend) get(ctx context.Context, pinName string) (string, error) {
	img, err := remote.Image(o.tag(pinName), remote.WithContext(ctx), remote.WithAuthFromKeychain(authn.DefaultKeychain))
	var status *transport.Error
	if errors.As(err, &status) && status.StatusCode == http.StatusNotFound {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	manifest, err := img.Manifest()
	if err != nil {
		return "", err
	}
	return manifest.Annotations[annotation], nil
}

func (o *ociBackend) tag(pinName string) name.Tag { return o.repo.Tag("pin-" + flat(pinName)) }
