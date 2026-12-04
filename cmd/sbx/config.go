package main

import (
	"bytes"
	"errors"
	"fmt"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"

	"github.com/pelletier/go-toml/v2"
)

// config is the one config file: the default provider, the shared settings and each provider's table.
type config struct {
	Provider string `toml:"provider"`
	Domain   string `toml:"domain"`
	Pins     string `toml:"pins"`
	Build    struct {
		Repo    string `toml:"repo"`
		S3Cache *struct {
			Bucket string `toml:"bucket"`
			Region string `toml:"region"`
		} `toml:"s3_cache"`
		Agent struct {
			ARM64 string `toml:"arm64"`
			AMD64 string `toml:"amd64"`
		} `toml:"agent"`
	} `toml:"build"`
	Ingress struct {
		Listen  string `toml:"listen"`
		Idle    string `toml:"idle"`
		Cert    string `toml:"cert"`
		Key     string `toml:"key"`
		ACMEDir string `toml:"acme_dir"`
	} `toml:"ingress"`
	Providers map[string]map[string]any `toml:"providers"`

	file string
}

// sharedKeys are the settings a provider's Config takes from the top of the file, never from its own table, in any letter case.
var sharedKeys = map[string]string{"domain": "domain", "repo": "build.repo"}

type problem struct {
	Field   string
	Message string
}

// configError is a config file that can't be read or parsed, or the fields that make it unusable.
type configError struct {
	File     string
	Problems []problem
	Err      error
}

func (e *configError) Error() string {
	if len(e.Problems) == 0 {
		return fmt.Sprintf("%s: %v", e.File, e.Err)
	}
	lines := make([]string, 0, len(e.Problems))
	for _, p := range e.Problems {
		lines = append(lines, fmt.Sprintf("%s: %s: %s", e.File, p.Field, p.Message))
	}
	return strings.Join(lines, "\n")
}

func (e *configError) Unwrap() error { return e.Err }

func loadConfig(file string) (*config, error) {
	raw, err := os.ReadFile(file)
	if err != nil {
		return nil, &configError{File: file, Err: err}
	}
	c := &config{file: file}
	if problems, err := decodeStrict(raw, c, "", true); err != nil {
		return nil, &configError{File: file, Problems: problems, Err: err}
	}
	var problems []problem
	for _, name := range slices.Sorted(maps.Keys(c.Providers)) {
		if _, ok := providers[name]; !ok {
			problems = append(problems, problem{Field: "providers." + name, Message: "is not a provider sbx knows; it knows " + known()})
		}
	}
	if len(problems) > 0 {
		return nil, &configError{File: file, Problems: problems}
	}
	return c, nil
}

// decodeStrict decodes TOML into target, naming each unknown or mistyped field under prefix, with its line when lines is set.
func decodeStrict(raw []byte, target any, prefix string, lines bool) ([]problem, error) {
	err := toml.NewDecoder(bytes.NewReader(raw)).DisallowUnknownFields().Decode(target)
	var strict *toml.StrictMissingError
	var decode *toml.DecodeError
	describe := func(err *toml.DecodeError, message string) problem {
		if lines {
			line, _ := err.Position()
			message = fmt.Sprintf("line %d: %s", line, message)
		}
		return problem{Field: prefix + strings.Join(err.Key(), "."), Message: message}
	}
	switch {
	case errors.As(err, &strict):
		problems := make([]problem, 0, len(strict.Errors))
		for _, unknown := range strict.Errors {
			problems = append(problems, describe(&unknown, "is not a config field"))
		}
		return problems, err
	case errors.As(err, &decode):
		message := strings.TrimPrefix(decode.Error(), "toml: ")
		if strings.HasPrefix(message, "cannot decode TOML") {
			message = "has the wrong type"
		}
		return []problem{describe(decode, message)}, err
	}
	return nil, err
}

// decodeProvider decodes the provider's table strictly into target, then fills its domain and repo from the shared settings.
func (c *config) decodeProvider(name string, target any) error {
	if _, err := c.launchEnv(name, nil); err != nil {
		return err
	}
	table := maps.Clone(c.Providers[name])
	delete(table, "env")
	prefix := "providers." + name + "."
	var problems []problem
	for _, key := range slices.Sorted(maps.Keys(table)) {
		if shared, ok := sharedKeys[strings.ToLower(key)]; ok {
			problems = append(problems, problem{Field: prefix + key, Message: "is set once, as " + shared + " at the top of the file"})
		}
	}
	raw, err := toml.Marshal(table)
	if err != nil {
		return &configError{File: c.file, Err: err}
	}
	decodeProblems, err := decodeStrict(raw, target, prefix, false)
	if problems = append(problems, decodeProblems...); len(problems) > 0 || err != nil {
		return &configError{File: c.file, Problems: problems, Err: err}
	}
	shared, err := toml.Marshal(map[string]string{"domain": c.Domain, "repo": c.Build.Repo})
	if err != nil {
		return &configError{File: c.file, Err: err}
	}
	if err := toml.Unmarshal(shared, target); err != nil {
		return &configError{File: c.file, Err: err}
	}
	return nil
}

// need fails naming field when value is empty.
func (c *config) need(field, value, message string) error {
	if value != "" {
		return nil
	}
	return &configError{File: c.file, Problems: []problem{{Field: field, Message: message}}}
}

var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func (c *config) launchEnv(name string, secrets []string) (map[string]string, error) {
	raw, ok := c.Providers[name]["env"]
	if !ok {
		return nil, nil
	}
	prefix := "providers." + name + ".env"
	table, ok := raw.(map[string]any)
	if !ok {
		return nil, &configError{File: c.file, Problems: []problem{{Field: prefix, Message: "must be a table of variable names to strings"}}}
	}
	env := make(map[string]string, len(table))
	var problems []problem
	for _, key := range slices.Sorted(maps.Keys(table)) {
		value, isString := table[key].(string)
		switch {
		case !envName.MatchString(key):
			problems = append(problems, problem{Field: prefix + "." + key, Message: "must be an environment variable name"})
		case slices.Contains(secrets, key):
			problems = append(problems, problem{Field: prefix + "." + key, Message: "is one of the spec's secrets, which come from the environment"})
		case !isString:
			problems = append(problems, problem{Field: prefix + "." + key, Message: "must be a string"})
		case strings.ContainsRune(value, 0):
			problems = append(problems, problem{Field: prefix + "." + key, Message: "must not contain a NUL byte, which no process can receive in its environment"})
		default:
			env[key] = value
		}
	}
	if len(problems) > 0 {
		return nil, &configError{File: c.file, Problems: problems}
	}
	return env, nil
}
