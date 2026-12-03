package pin

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

type fileBackend struct{ dir string }

func openFile(dir string, absolute bool) (*fileBackend, error) {
	if absolute && !filepath.IsAbs(dir) {
		return nil, errors.New("a file:// location names an absolute directory")
	}
	return &fileBackend{dir: dir}, nil
}

func (f *fileBackend) put(_ context.Context, name, value string) error {
	if err := os.MkdirAll(f.dir, 0o755); err != nil {
		return err
	}
	temp, err := os.CreateTemp(f.dir, ".pin-*")
	if err != nil {
		return err
	}
	defer os.Remove(temp.Name())
	_, err = temp.WriteString(value + "\n")
	if err == nil {
		err = temp.Chmod(0o644)
	}
	if closeErr := temp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(temp.Name(), filepath.Join(f.dir, flat(name)))
}

func (f *fileBackend) get(_ context.Context, name string) (string, error) {
	body, err := os.ReadFile(filepath.Join(f.dir, flat(name)))
	if errors.Is(err, fs.ErrNotExist) {
		return "", ErrNotFound
	}
	return strings.TrimSpace(string(body)), err
}
