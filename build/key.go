package build

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"

	"github.com/moby/patternmatcher"
	"github.com/moby/patternmatcher/ignorefile"
	"github.com/theia-vision-inc/sbx/spec"
)

const keyFormat = 1

type keyInputs struct {
	Format       int           `json:"format"`
	Dockerfile   string        `json:"dockerfile"`
	Devcontainer string        `json:"devcontainer"`
	Recipe       string        `json:"recipe"`
	Pinned       []string      `json:"pinned"`
	Files        []contextFile `json:"files"`
}

type contextFile struct {
	Path   string      `json:"path"`
	Mode   fs.FileMode `json:"mode"`
	Digest string      `json:"digest"`
}

func imageKey(dir string, s *spec.Spec) (ImageKey, error) {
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
	ignored, err := ignoreMatcher(ignoreFiles)
	if err != nil {
		return "", err
	}
	files, err := contextFiles(dir, ignored)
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
		Format:       keyFormat,
		Dockerfile:   s.Image.Dockerfile,
		Devcontainer: s.Image.Devcontainer,
		Recipe:       recipeDigest,
		Pinned:       pinned,
		Files:        files,
	})
	if err != nil {
		return "", err
	}
	return ImageKey(hex.EncodeToString(hash.Sum(nil))), nil
}

func ignoreMatcher(candidates []string) (*patternmatcher.PatternMatcher, error) {
	for _, path := range candidates {
		file, err := os.Open(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		patterns, err := ignorefile.ReadAll(file)
		file.Close()
		if err != nil {
			return nil, err
		}
		return patternmatcher.New(patterns)
	}
	return patternmatcher.New(nil)
}

func contextFiles(dir string, ignored *patternmatcher.PatternMatcher) ([]contextFile, error) {
	var files []contextFile
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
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
			return err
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
			sum := sha256.Sum256([]byte(target))
			digest = hex.EncodeToString(sum[:])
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
