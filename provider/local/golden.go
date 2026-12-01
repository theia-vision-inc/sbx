package local

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"

	"github.com/google/go-containerregistry/pkg/authn"
	"github.com/google/go-containerregistry/pkg/name"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/theia-vision-inc/sbx/build"
	"github.com/theia-vision-inc/sbx/provider"
)

var goldenFiles = []string{"initrd", "kernel", "root.qcow2"}

// manifest names the image a golden was built from and the sha256 digest of each of its files.
type manifest struct {
	Key   build.ImageKey    `json:"key"`
	Arch  string            `json:"arch"`
	Files map[string]string `json:"files"`
}

func (p *Provider) goldenDir(key build.ImageKey, arch string) string {
	return filepath.Join(p.cfg.Dir, "images", string(key)+"-"+arch)
}

func fileDigest(file string) (string, error) {
	f, err := os.Open(file)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil)), nil
}

// golden returns the golden directory for key and arch once its manifest and every file digest check out.
func (p *Provider) golden(op string, key build.ImageKey, arch string) (string, error) {
	dir := p.goldenDir(key, arch)
	raw, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return "", refuse(op, "", "no golden for image %s-%s in %s; publish it first", key, arch, dir)
	}
	if err != nil {
		return "", fail(op, "", err)
	}
	var m manifest
	if err := json.Unmarshal(raw, &m); err != nil || m.Key != key || m.Arch != arch || !slices.Equal(slices.Sorted(maps.Keys(m.Files)), goldenFiles) {
		return "", &provider.Error{Provider: providerName, Op: op, Message: fmt.Sprintf("golden %s has an invalid manifest", dir), Err: err}
	}
	for _, file := range goldenFiles {
		got, err := fileDigest(filepath.Join(dir, file))
		if err != nil {
			return "", &provider.Error{Provider: providerName, Op: op, Message: fmt.Sprintf("golden file %s in %s is unreadable", file, dir), Err: err}
		}
		if got != m.Files[file] {
			return "", refuse(op, "", "golden file %s in %s failed its digest check", file, dir)
		}
	}
	return dir, nil
}

// Publish builds the golden for <Repo>:<key>-<arch>: an ext4 root disk as qcow2, the image's kernel and initrd, and their digests.
func (p *Provider) Publish(ctx context.Context, key build.ImageKey, arch string) error {
	if arch != p.host.arch {
		return refuse("publish", "", "runs %s on this machine, not %s", p.host.arch, arch)
	}
	if p.cfg.Repo == "" {
		return refuse("publish", "", "needs the image repository to pull from")
	}
	final := p.goldenDir(key, arch)
	if _, err := os.Stat(final); err == nil {
		_, err := p.golden("publish", key, arch)
		return err
	}
	images := filepath.Dir(final)
	if err := os.MkdirAll(images, 0o700); err != nil {
		return fail("publish", "", err)
	}
	tmp, err := os.MkdirTemp(images, ".publish-")
	if err != nil {
		return fail("publish", "", err)
	}
	defer os.RemoveAll(tmp)
	rootfs, raw := filepath.Join(tmp, "rootfs.tar"), filepath.Join(tmp, "root.ext4")
	if err := p.unpack(ctx, key, arch, tmp, rootfs); err != nil {
		return err
	}
	if err := sparse(raw, int64(p.cfg.DiskGiB)<<30); err != nil {
		return fail("publish", "", err)
	}
	if err := p.tool(ctx, "publish", "", "mke2fs", "-t", "ext4", "-q", "-F", "-m", "0", "-d", rootfs, raw); err != nil {
		return err
	}
	if err := p.tool(ctx, "publish", "", "qemu-img", "convert", "-c", "-f", "raw", "-O", "qcow2", raw, filepath.Join(tmp, "root.qcow2")); err != nil {
		return err
	}
	if err := errors.Join(os.Remove(raw), os.Remove(rootfs)); err != nil {
		return fail("publish", "", err)
	}
	m := manifest{Key: key, Arch: arch, Files: map[string]string{}}
	for _, file := range goldenFiles {
		if m.Files[file], err = fileDigest(filepath.Join(tmp, file)); err != nil {
			return fail("publish", "", err)
		}
	}
	body, err := json.Marshal(m)
	if err != nil {
		return fail("publish", "", err)
	}
	if err := os.WriteFile(filepath.Join(tmp, "manifest.json"), body, 0o644); err != nil {
		return fail("publish", "", err)
	}
	if err := os.Rename(tmp, final); err != nil {
		if _, statErr := os.Stat(final); statErr == nil {
			_, err := p.golden("publish", key, arch)
			return err
		}
		return fail("publish", "", err)
	}
	return nil
}

func sparse(file string, size int64) error {
	f, err := os.Create(file)
	if err != nil {
		return err
	}
	return errors.Join(f.Truncate(size), f.Close())
}

// unpack writes the image's flattened filesystem to rootfs as a tarball and copies out its kernel and initrd.
func (p *Provider) unpack(ctx context.Context, key build.ImageKey, arch, dir, rootfs string) error {
	ref, err := name.ParseReference(fmt.Sprintf("%s:%s-%s", p.cfg.Repo, key, arch))
	if err != nil {
		return fail("publish", "", err)
	}
	img, err := remote.Image(ref, remote.WithContext(ctx), remote.WithAuthFromKeychain(authn.DefaultKeychain), remote.WithPlatform(v1.Platform{OS: "linux", Architecture: arch}))
	if err != nil {
		return fail("publish", "", err)
	}
	flat := mutate.Extract(img)
	defer flat.Close()
	out, err := os.Create(rootfs)
	if err != nil {
		return fail("publish", "", err)
	}
	defer out.Close()
	stream := io.TeeReader(flat, out)
	entries := tar.NewReader(stream)
	found := map[string]int{}
	for {
		h, err := entries.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fail("publish", "", err)
		}
		file := bootFile(h)
		if file == "" {
			continue
		}
		found[file]++
		if err := copyTo(filepath.Join(dir, file), entries); err != nil {
			return fail("publish", "", err)
		}
	}
	if _, err := io.Copy(io.Discard, stream); err != nil {
		return fail("publish", "", err)
	}
	if found["kernel"] != 1 || found["initrd"] != 1 {
		return refuse("publish", "", "image %s needs exactly one boot/vmlinuz-* and one boot/initrd.img-* file to boot, found %d and %d", ref, found["kernel"], found["initrd"])
	}
	return nil
}

func bootFile(h *tar.Header) string {
	if h.Typeflag != tar.TypeReg {
		return ""
	}
	entry := path.Clean("/" + h.Name)
	if ok, _ := path.Match("/boot/vmlinuz-*", entry); ok {
		return "kernel"
	}
	if ok, _ := path.Match("/boot/initrd.img-*", entry); ok {
		return "initrd"
	}
	return ""
}

func copyTo(file string, r io.Reader) error {
	f, err := os.Create(file)
	if err != nil {
		return err
	}
	_, err = io.Copy(f, r)
	return errors.Join(err, f.Close())
}
