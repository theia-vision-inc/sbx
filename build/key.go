package build

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"github.com/moby/patternmatcher"
	"github.com/moby/patternmatcher/ignorefile"
	"github.com/theia-vision-inc/sbx/spec"
)

// IgnoreFileError is a .dockerignore that can't be read or holds an invalid pattern.
type IgnoreFileError struct {
	File string
	Err  error
}

func (e *IgnoreFileError) Error() string { return fmt.Sprintf("ignore file %s: %v", e.File, e.Err) }

func (e *IgnoreFileError) Unwrap() error { return e.Err }

type keyInputs struct {
	Dockerfile   string        `json:"dockerfile"`
	Devcontainer string        `json:"devcontainer"`
	Recipe       string        `json:"recipe"`
	Pinned       []string      `json:"pinned"`
	Files        []contextFile `json:"files"`
}

type sandboxInputs struct {
	Base   string            `json:"base"`
	Spec   string            `json:"spec"`
	Agents map[string]string `json:"agents"`
}

type contextFile struct {
	Path   string      `json:"path"`
	Mode   fs.FileMode `json:"mode"`
	Digest string      `json:"digest"`
}

// sandboxKey is the key of the sandbox image: the user image's key, the spec file and every configured agent binary.
func sandboxKey(base string, specFile []byte, agents map[string][]byte) (ImageKey, error) {
	inputs := sandboxInputs{Base: base, Spec: hashOf(specFile), Agents: map[string]string{}}
	for arch, binary := range agents {
		inputs.Agents[arch] = hashOf(binary)
	}
	hash := sha256.New()
	if err := json.NewEncoder(hash).Encode(inputs); err != nil {
		return "", err
	}
	return ImageKey(hex.EncodeToString(hash.Sum(nil))), nil
}

func hashOf(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// imageKey is the key of the user image the Dockerfile or devcontainer.json builds.
func imageKey(dir string, s *spec.Spec) (string, error) {
	recipe := s.Image.Dockerfile
	var ignoreFiles []string
	if recipe != "" {
		ignoreFiles = append(ignoreFiles, filepath.Join(dir, filepath.FromSlash(recipe))+".dockerignore")
	} else {
		recipe = s.Image.Devcontainer
	}
	ignoreFiles = append(ignoreFiles, filepath.Join(dir, ".dockerignore"))
	recipeDigest, err := fileDigest(filepath.Join(dir, filepath.FromSlash(recipe)))
	if err != nil {
		return "", err
	}
	ignored, ignoreFile, err := ignoreMatcher(ignoreFiles)
	if err != nil {
		return "", err
	}
	files, err := contextFiles(dir, ignored, ignoreFile)
	if err != nil {
		return "", err
	}
	pinned := slices.Clone(s.Image.Pull)
	for _, service := range s.Services {
		if service.Image != "" {
			pinned = append(pinned, service.Image)
		}
	}
	slices.Sort(pinned)
	hash := sha256.New()
	err = json.NewEncoder(hash).Encode(keyInputs{
		Dockerfile:   s.Image.Dockerfile,
		Devcontainer: s.Image.Devcontainer,
		Recipe:       recipeDigest,
		Pinned:       pinned,
		Files:        files,
	})
	if err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}

func ignoreMatcher(candidates []string) (*patternmatcher.PatternMatcher, string, error) {
	for _, path := range candidates {
		file, err := os.Open(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, "", &IgnoreFileError{File: path, Err: err}
		}
		patterns, err := ignorefile.ReadAll(file)
		file.Close()
		if err != nil {
			return nil, "", &IgnoreFileError{File: path, Err: err}
		}
		matcher, err := patternmatcher.New(patterns)
		if err != nil {
			return nil, "", &IgnoreFileError{File: path, Err: err}
		}
		return matcher, path, nil
	}
	matcher, err := patternmatcher.New(nil)
	return matcher, "", err
}

func contextFiles(dir string, ignored *patternmatcher.PatternMatcher, ignoreFile string) ([]contextFile, error) {
	dir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, err
	}
	var files []contextFile
	err = filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || path == dir {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		skip, err := ignored.MatchesOrParentMatches(rel)
		if err != nil {
			return &IgnoreFileError{File: ignoreFile, Err: err}
		}
		if skip {
			if entry.IsDir() && !ignored.Exclusions() {
				return filepath.SkipDir
			}
			return nil
		}
		var digest string
		switch {
		case entry.Type().IsRegular():
			digest, err = fileDigest(path)
		case entry.Type()&fs.ModeSymlink != 0:
			var target string
			target, err = os.Readlink(path)
			digest = hashOf([]byte(target))
		default:
			return nil
		}
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		files = append(files, contextFile{Path: rel, Mode: info.Mode() & (fs.ModeType | fs.ModePerm), Digest: digest})
		return nil
	})
	return files, err
}

func fileDigest(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return hex.EncodeToString(hash.Sum(nil)), nil
}
