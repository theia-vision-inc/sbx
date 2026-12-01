package agent

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

type deployLine struct {
	Progress string `json:"progress,omitempty"`
	Revision string `json:"revision,omitempty"`
	Error    string `json:"error,omitempty"`
}

func (a *agent) deploy(w http.ResponseWriter, r *http.Request) {
	select {
	case a.deploying <- struct{}{}:
		defer func() { <-a.deploying }()
	default:
		httpError(w, http.StatusConflict, "A deploy is already running.")
		return
	}
	revision := r.Header.Get(RevisionHeader)
	if revision == "" {
		httpError(w, http.StatusBadRequest, "The "+RevisionHeader+" header must name the revision.")
		return
	}
	s := &stream{w: w}
	progress := func(message string) { s.send(deployLine{Progress: message}) }
	a.cfg.Log.Info("Deploy started", "revision", revision)
	if err := a.apply(r.Context(), r.Body, progress); err != nil {
		a.cfg.Log.Warn("Deploy failed", "revision", revision, "error", err)
		s.send(deployLine{Error: sentence(err)})
		return
	}
	a.cfg.Log.Info("Deploy finished", "revision", revision)
	s.send(deployLine{Revision: revision})
}

func (a *agent) apply(ctx context.Context, body io.Reader, progress func(string)) error {
	// Go's HTTP/1 server closes the request body once the response starts, so it is spooled before any progress.
	spool, err := os.CreateTemp("", "sbx-deploy-*.tar.gz")
	if err != nil {
		return err
	}
	defer os.Remove(spool.Name())
	defer spool.Close()
	size, err := io.Copy(spool, body)
	if err != nil {
		return fmt.Errorf("receiving the project files failed: %v", err)
	}
	gen := a.unready()
	progress(fmt.Sprintf("Received %d bytes of project files; unpacking them", size))
	if err := a.unpack(spool); err != nil {
		return err
	}
	if len(a.cfg.Spec.Deploy) > 0 {
		progress("Running the deploy command")
		cmd := command(ctx, a.cfg.Dir, a.cfg.Spec.Deploy, a.commandEnv(nil))
		output := &lineWriter{emit: progress}
		cmd.Stdout, cmd.Stderr = output, output
		if err := cmd.Start(); err != nil {
			return fmt.Errorf("the deploy command could not start: %v", err)
		}
		err := wait(cmd)
		output.flush()
		if err != nil {
			return fmt.Errorf("the deploy command exited %d", exitCode(cmd))
		}
	}
	if len(a.processes) > 0 {
		progress("Restarting the process services")
		for _, name := range slices.Sorted(maps.Keys(a.processes)) {
			a.processes[name].restartNow(ctx)
		}
	}
	progress("Waiting for the ready check")
	return a.waitReady(ctx, gen)
}

func (a *agent) unpack(spool *os.File) error {
	if err := eachEntry(spool, func(h *tar.Header, _ io.Reader) error { _, err := entryPath(h); return err }); err != nil {
		return err
	}
	root, err := os.OpenRoot(a.cfg.Dir)
	if err != nil {
		return err
	}
	defer root.Close()
	dir, err := filepath.EvalSymlinks(a.cfg.Dir)
	if err != nil {
		return err
	}
	return eachEntry(spool, func(h *tar.Header, r io.Reader) error { return extract(root, dir, h, r) })
}

func eachEntry(spool *os.File, each func(*tar.Header, io.Reader) error) error {
	if _, err := spool.Seek(0, io.SeekStart); err != nil {
		return err
	}
	gz, err := gzip.NewReader(spool)
	if err != nil {
		return fmt.Errorf("the project files are not a gzip tar: %v", err)
	}
	archive := tar.NewReader(gz)
	for {
		h, err := archive.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("the project files are not a gzip tar: %v", err)
		}
		if h.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		if err := each(h, archive); err != nil {
			return err
		}
	}
}

func entryPath(h *tar.Header) (string, error) {
	name := filepath.FromSlash(path.Clean(h.Name))
	if strings.HasPrefix(h.Name, "/") || !filepath.IsLocal(name) && name != "." {
		return "", fmt.Errorf("the archive entry %q is outside the project directory", h.Name)
	}
	switch h.Typeflag {
	case tar.TypeReg, tar.TypeDir:
	case tar.TypeSymlink:
		if strings.HasPrefix(h.Linkname, "/") || !filepath.IsLocal(filepath.Join(filepath.Dir(name), filepath.FromSlash(h.Linkname))) {
			return "", fmt.Errorf("the archive symlink %q points outside the project directory", h.Name)
		}
	case tar.TypeLink:
		if strings.HasPrefix(h.Linkname, "/") || !filepath.IsLocal(filepath.FromSlash(path.Clean(h.Linkname))) {
			return "", fmt.Errorf("the archive hard link %q points outside the project directory", h.Name)
		}
	default:
		return "", fmt.Errorf("the archive entry %q is not a file, directory or link", h.Name)
	}
	return name, nil
}

func extract(root *os.Root, dir string, h *tar.Header, r io.Reader) error {
	name, err := entryPath(h)
	if err != nil {
		return err
	}
	if h.Typeflag == tar.TypeDir {
		return mkdirAll(root, name)
	}
	if err := mkdirAll(root, filepath.Dir(name)); err != nil {
		return err
	}
	if err := root.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	switch h.Typeflag {
	case tar.TypeReg:
		f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return err
		}
		if _, err := io.Copy(f, r); err != nil {
			f.Close()
			return err
		}
		if err := f.Chmod(fs.FileMode(h.Mode)&0o755 | 0o600); err != nil {
			f.Close()
			return err
		}
		return f.Close()
	case tar.TypeSymlink:
		parent, err := inside(dir, filepath.Dir(name))
		if err != nil {
			return err
		}
		return os.Symlink(h.Linkname, filepath.Join(parent, filepath.Base(name)))
	default:
		parent, err := inside(dir, filepath.Dir(name))
		if err != nil {
			return err
		}
		target, err := inside(dir, filepath.FromSlash(path.Clean(h.Linkname)))
		if err != nil {
			return err
		}
		return os.Link(target, filepath.Join(parent, filepath.Base(name)))
	}
}

func mkdirAll(root *os.Root, name string) error {
	if name == "." {
		return nil
	}
	if err := mkdirAll(root, filepath.Dir(name)); err != nil {
		return err
	}
	err := root.Mkdir(name, 0o755)
	if !errors.Is(err, fs.ErrExist) {
		return err
	}
	info, err := root.Stat(name)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("the archive needs %q to be a directory, but the project holds a file there", name)
	}
	return nil
}

func inside(dir, name string) (string, error) {
	real, err := filepath.EvalSymlinks(filepath.Join(dir, name))
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(dir, real)
	if err != nil || rel != "." && !filepath.IsLocal(rel) {
		return "", fmt.Errorf("the archive path %q resolves outside the project directory", name)
	}
	return real, nil
}
