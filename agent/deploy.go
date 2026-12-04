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
	if err := os.MkdirAll(a.cfg.State, 0o755); err != nil {
		return err
	}
	spool, err := os.CreateTemp(a.cfg.State, ".archive-*")
	if err != nil {
		return err
	}
	defer os.Remove(spool.Name())
	defer spool.Close()
	if _, err := io.Copy(spool, body); err != nil {
		return fmt.Errorf("the agent could not receive the project files: %v", err)
	}
	needs, delivered := map[string]bool{}, map[string]bool{}
	err = entries(spool, func(name string, h *tar.Header, _ io.Reader) error {
		needs[name] = needs[name] || h.Typeflag == tar.TypeDir
		if h.Typeflag != tar.TypeDir {
			delivered[name] = true
		}
		for p := filepath.Dir(name); p != "."; p = filepath.Dir(p) {
			needs[p] = true
		}
		return nil
	})
	if err != nil {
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
	previous, err := a.readDelivered()
	if err != nil {
		return err
	}
	stuck, err := removeStale(root, dir, previous, needs, inTheWay)
	if err != nil {
		return err
	}
	err = entries(spool, func(name string, h *tar.Header, r io.Reader) error {
		return extract(root, dir, name, h, r)
	})
	if err == nil {
		var rest []error
		rest, err = removeStale(root, dir, previous, needs, unreached)
		stuck = append(stuck, rest...)
	}
	if err == nil {
		err = a.writeDelivered(slices.Sorted(maps.Keys(delivered)))
	}
	return errors.Join(append([]error{err}, stuck...)...)
}

func entries(spool io.ReadSeeker, each func(name string, h *tar.Header, r io.Reader) error) error {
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
			if _, err := io.Copy(io.Discard, gz); err != nil {
				return fmt.Errorf("the project files are not a gzip tar: %v", err)
			}
			return nil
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
		if err := each(name, h, archive); err != nil {
			return err
		}
	}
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

func missing(err error) bool {
	return errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ENOTDIR)
}

func removeStale(root *os.Root, dir string, previous []string, needs map[string]bool, stale func(root *os.Root, real string, reached map[string]bool) bool) ([]error, error) {
	var reached map[string]bool
	var stuck []error
	for _, name := range previous {
		if isDir, ok := needs[name]; ok && !isDir {
			continue
		}
		if reached == nil {
			var err error
			if reached, err = resolveAll(dir, needs); err != nil {
				return nil, err
			}
		}
		real, err := resolve(dir, name)
		if missing(err) {
			continue
		}
		if err == nil && !stale(root, real, reached) {
			continue
		}
		if err == nil {
			err = root.Remove(real)
		}
		if err != nil && !missing(err) {
			stuck = append(stuck, failed("remove", name, err))
		}
	}
	return stuck, nil
}

func resolveAll(dir string, needs map[string]bool) (map[string]bool, error) {
	reached := map[string]bool{}
	for name, isDir := range needs {
		real, err := resolve(dir, name)
		if missing(err) {
			continue
		}
		if err != nil {
			return nil, failed("inspect", name, err)
		}
		reached[real] = reached[real] || isDir
		for p := filepath.Dir(real); p != "."; p = filepath.Dir(p) {
			reached[p] = true
		}
	}
	return reached, nil
}

func inTheWay(root *os.Root, real string, reached map[string]bool) bool {
	for p := filepath.Dir(real); p != "."; p = filepath.Dir(p) {
		if asDir, ok := reached[p]; ok && !asDir {
			return true
		}
	}
	if asDir := reached[real]; !asDir {
		return false
	}
	info, err := root.Stat(real)
	return err != nil || !info.IsDir()
}

func unreached(_ *os.Root, real string, reached map[string]bool) bool {
	_, ok := reached[real]
	return !ok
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

func extract(root *os.Root, dir, name string, h *tar.Header, r io.Reader) error {
	if h.Typeflag == tar.TypeDir {
		return mkdirAll(root, name)
	}
	if err := mkdirAll(root, filepath.Dir(name)); err != nil {
		return err
	}
	if err := removeExisting(root, name); err != nil {
		return err
	}
	if h.Typeflag == tar.TypeSymlink {
		parent, err := inside(dir, filepath.Dir(name))
		if err != nil {
			return err
		}
		if err := os.Symlink(h.Linkname, filepath.Join(parent, filepath.Base(name))); err != nil {
			return failed("create the symlink", name, err)
		}
		return nil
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
		return failed("set the mode of", name, err)
	}
	if err := f.Close(); err != nil {
		return failed("write", name, err)
	}
	parent, err := inside(dir, filepath.Dir(name))
	if err != nil {
		return err
	}
	if err := os.Chtimes(filepath.Join(parent, filepath.Base(name)), time.Time{}, h.ModTime); err != nil {
		return failed("set the modification time of", name, err)
	}
	return nil
}

func removeExisting(root *os.Root, name string) error {
	err := root.Remove(name)
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if !errors.Is(err, syscall.ENOTEMPTY) && !errors.Is(err, syscall.EEXIST) {
		return failed("replace", name, err)
	}
	dirs, err := onlyDirectories(root, name)
	if err != nil {
		return fmt.Errorf("the agent could not replace %q: %v", name, err)
	}
	for _, d := range dirs {
		if err := root.Remove(d); err != nil {
			return failed("remove", d, err)
		}
	}
	return nil
}

func onlyDirectories(root *os.Root, name string) ([]string, error) {
	d, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	children, err := d.ReadDir(-1)
	d.Close()
	if err != nil {
		return nil, err
	}
	var dirs []string
	for _, child := range children {
		p := filepath.Join(name, child.Name())
		if !child.IsDir() {
			return nil, fmt.Errorf("it holds %q, which is not a directory", p)
		}
		sub, err := onlyDirectories(root, p)
		if err != nil {
			return nil, err
		}
		dirs = append(dirs, sub...)
	}
	return append(dirs, name), nil
}

func mkdirAll(root *os.Root, name string) error {
	if name == "." {
		return nil
	}
	if err := mkdirAll(root, filepath.Dir(name)); err != nil {
		return err
	}
	err := root.Mkdir(name, 0o755)
	if err == nil {
		return nil
	}
	if !errors.Is(err, fs.ErrExist) {
		return failed("create the directory", name, err)
	}
	info, err := root.Stat(name)
	if err != nil {
		return failed("inspect", name, err)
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
