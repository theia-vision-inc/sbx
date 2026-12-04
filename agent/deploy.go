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
	"syscall"
	"time"
)

type deployLine struct {
	Progress string `json:"progress,omitempty"`
	Revision string `json:"revision,omitempty"`
	Error    string `json:"error,omitempty"`
}

func (a *Agent) deploy(w http.ResponseWriter, r *http.Request) {
	revision := r.Header.Get(RevisionHeader)
	if revision == "" {
		httpError(w, http.StatusBadRequest, "The "+RevisionHeader+" header must name the revision.")
		return
	}
	select {
	case a.deploying <- struct{}{}:
	default:
		httpError(w, http.StatusConflict, "A deploy is already running.")
		return
	}
	s := &stream{w: w}
	progress := func(message string) { s.send(deployLine{Progress: message}) }
	a.cfg.Log.Info("Deploy started", "revision", revision)
	err := a.apply(r.Context(), revision, r.Body, progress)
	<-a.deploying
	if err != nil {
		a.cfg.Log.Warn("Deploy failed", "revision", revision, "error", err)
		s.send(deployLine{Error: sentence(err)})
		return
	}
	a.cfg.Log.Info("Deploy finished", "revision", revision)
	s.send(deployLine{Revision: revision})
}

func (a *Agent) apply(ctx context.Context, revision string, body io.Reader, progress func(string)) error {
	gen := a.unready()
	// Go's HTTP/1 server closes the request body once the response starts, so it is unpacked before any progress.
	if err := a.unpack(body); err != nil {
		return err
	}
	progress("Unpacked the project files")
	if len(a.cfg.Spec.Deploy) > 0 {
		progress("Running the deploy command")
		cmd := command(ctx, a.cfg.Dir, a.cfg.Spec.Deploy, append(a.commandEnv(nil), "SBX_REVISION="+revision))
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
			restartNow(ctx, a.processes[name].restart)
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	progress("Waiting for the ready check")
	select {
	case <-a.checkReady(gen):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (a *Agent) unpack(body io.Reader) error {
	root, err := os.OpenRoot(a.cfg.Dir)
	if err != nil {
		return err
	}
	defer root.Close()
	dir, err := filepath.EvalSymlinks(a.cfg.Dir)
	if err != nil {
		return err
	}
	previous, err := a.readDelivered()
	if err != nil {
		return err
	}
	gz, err := gzip.NewReader(body)
	if err != nil {
		return fmt.Errorf("the project files are not a gzip tar: %v", err)
	}
	archive := tar.NewReader(gz)
	present, delivered := map[string]bool{}, map[string]bool{}
	for {
		h, err := archive.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("the project files are not a gzip tar: %v", err)
		}
		if h.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		name, err := entryPath(h)
		if err != nil {
			return err
		}
		if err := extract(root, dir, name, h, archive, previous); err != nil {
			return err
		}
		if h.Typeflag != tar.TypeDir {
			delivered[name] = true
		}
		for p := name; p != "."; p = filepath.Dir(p) {
			present[p] = true
		}
	}
	var kept map[string]bool
	var stuck []error
	for _, name := range previous {
		if present[name] {
			continue
		}
		if kept == nil {
			if kept, err = resolveAll(dir, present); err != nil {
				return err
			}
		}
		if err := removeDelivered(root, dir, name, kept); err != nil {
			stuck = append(stuck, err)
		}
	}
	if err := a.writeDelivered(slices.Sorted(maps.Keys(delivered))); err != nil {
		return err
	}
	return errors.Join(stuck...)
}

func failed(action, name string, err error) error {
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		err = pathErr.Err
	}
	return fmt.Errorf("the agent could not %s %q: %v", action, name, err)
}

func (a *Agent) deliveredRecord() string { return filepath.Join(a.cfg.State, "delivered") }

func (a *Agent) readDelivered() ([]string, error) {
	data, err := os.ReadFile(a.deliveredRecord())
	if errors.Is(err, fs.ErrNotExist) || len(data) == 0 {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return strings.Split(string(data), "\x00"), nil
}

func (a *Agent) writeDelivered(names []string) error {
	if err := os.MkdirAll(a.cfg.State, 0o755); err != nil {
		return err
	}
	temp, err := os.CreateTemp(a.cfg.State, ".delivered-*")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	_, err = temp.WriteString(strings.Join(names, "\x00"))
	if err == nil {
		err = temp.Chmod(0o644)
	}
	if closeErr := temp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(temp.Name(), a.deliveredRecord())
}

func resolve(dir, name string) (string, error) {
	parent, err := inside(dir, filepath.Dir(name))
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(dir, parent)
	if err != nil {
		return "", err
	}
	return filepath.Join(rel, filepath.Base(name)), nil
}

func resolveAll(dir string, names map[string]bool) (map[string]bool, error) {
	resolved := map[string]bool{}
	for name := range names {
		real, err := resolve(dir, name)
		if err != nil {
			return nil, err
		}
		for p := real; p != "."; p = filepath.Dir(p) {
			resolved[p] = true
		}
	}
	return resolved, nil
}

func removeDelivered(root *os.Root, dir, name string, kept map[string]bool) error {
	real, err := resolve(dir, name)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR) {
		return nil
	}
	if err != nil {
		return err
	}
	if kept[real] {
		return nil
	}
	if err := root.Remove(real); err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
		return failed("remove", name, err)
	}
	return nil
}

func entryPath(h *tar.Header) (string, error) {
	name := filepath.FromSlash(path.Clean(h.Name))
	if !filepath.IsLocal(name) {
		return "", fmt.Errorf("the archive entry %q is outside the project directory", h.Name)
	}
	switch h.Typeflag {
	case tar.TypeReg, tar.TypeDir:
	case tar.TypeSymlink:
		if strings.HasPrefix(h.Linkname, "/") || !filepath.IsLocal(filepath.Join(filepath.Dir(name), filepath.FromSlash(h.Linkname))) {
			return "", fmt.Errorf("the archive symlink %q points outside the project directory", h.Name)
		}
	default:
		return "", fmt.Errorf("the archive entry %q is not a file, directory or symlink", h.Name)
	}
	return name, nil
}

func extract(root *os.Root, dir, name string, h *tar.Header, r io.Reader, previous []string) error {
	if h.Typeflag == tar.TypeDir {
		return mkdirAll(root, name, previous)
	}
	if err := mkdirAll(root, filepath.Dir(name), previous); err != nil {
		return err
	}
	if err := removeExisting(root, name, previous); err != nil {
		return err
	}
	if h.Typeflag == tar.TypeSymlink {
		parent, err := inside(dir, filepath.Dir(name))
		if err != nil {
			return err
		}
		return os.Symlink(h.Linkname, filepath.Join(parent, filepath.Base(name)))
	}
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return failed("create", name, err)
	}
	if _, err := io.Copy(f, r); err != nil {
		f.Close()
		return failed("write", name, err)
	}
	if err := f.Chmod(fs.FileMode(h.Mode)&0o755 | 0o600); err != nil {
		f.Close()
		return failed("write", name, err)
	}
	if err := f.Close(); err != nil {
		return failed("write", name, err)
	}
	parent, err := inside(dir, filepath.Dir(name))
	if err != nil {
		return err
	}
	return os.Chtimes(filepath.Join(parent, filepath.Base(name)), time.Time{}, h.ModTime)
}

func removeExisting(root *os.Root, name string, previous []string) error {
	err := root.Remove(name)
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if info, statErr := root.Lstat(name); statErr != nil || !info.IsDir() {
		return failed("replace", name, err)
	}
	var files []string
	for _, p := range previous {
		if strings.HasPrefix(p, name+string(filepath.Separator)) {
			files = append(files, p)
		}
	}
	var dirs []string
	for _, p := range files {
		if err := root.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return failed("remove", p, err)
		}
		for d := filepath.Dir(p); d != name; d = filepath.Dir(d) {
			dirs = append(dirs, d)
		}
	}
	slices.SortFunc(dirs, func(a, b string) int { return len(b) - len(a) })
	for _, d := range dirs {
		root.Remove(d)
	}
	if err := root.Remove(name); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return failed("replace", name, err)
	}
	return nil
}

func mkdirAll(root *os.Root, name string, previous []string) error {
	if name == "." {
		return nil
	}
	if err := mkdirAll(root, filepath.Dir(name), previous); err != nil {
		return err
	}
	err := root.Mkdir(name, 0o755)
	if !errors.Is(err, fs.ErrExist) {
		if err != nil {
			return failed("create the directory", name, err)
		}
		return nil
	}
	info, err := root.Stat(name)
	if err != nil {
		return failed("inspect", name, err)
	}
	if info.IsDir() {
		return nil
	}
	if !slices.Contains(previous, name) {
		return fmt.Errorf("the archive needs %q to be a directory, but the project holds a file there that no deploy delivered", name)
	}
	if err := root.Remove(name); err != nil {
		return failed("replace", name, err)
	}
	if err := root.Mkdir(name, 0o755); err != nil {
		return failed("create the directory", name, err)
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
