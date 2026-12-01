// Package pin maps a pin name to the image key it points at, kept in a directory, AWS SSM Parameter Store or an OCI repository.
package pin

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/aws/smithy-go"
	"github.com/google/go-containerregistry/pkg/v1/remote/transport"
	"github.com/theia-vision-inc/sbx/build"
)

var (
	nameRule   = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]*(/[a-z0-9][a-z0-9.-]*)*$`)
	keyRule    = regexp.MustCompile(`^[0-9a-f]{64}$`)
	schemeRule = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*:`)
	errNoPin   = errors.New("no pin")
)

const maxName = 124

// Store holds pins at one location.
type Store struct {
	location string
	backend  backend
}

type backend interface {
	put(ctx context.Context, name, value string) error
	get(ctx context.Context, name string) (string, error)
}

// NotFoundError is a store that holds no pin of that name.
type NotFoundError struct {
	Location string
	Name     string
}

func (e *NotFoundError) Error() string {
	return fmt.Sprintf("no pin named %s in %s", e.Name, e.Location)
}

// Error is an invalid location, name or key, a malformed stored value, or a backend failure with its vendor code.
type Error struct {
	Location string
	Name     string
	Code     string
	Err      error
}

func (e *Error) Error() string {
	where := "pin store " + e.Location
	if e.Name != "" {
		where = fmt.Sprintf("pin %s in %s", e.Name, e.Location)
	}
	if e.Code != "" {
		return fmt.Sprintf("%s: %s: %v", where, e.Code, e.Err)
	}
	return fmt.Sprintf("%s: %v", where, e.Err)
}

func (e *Error) Unwrap() error { return e.Err }

// Open returns the store at location: file://<absolute dir>, ssm:/<prefix>, oci://<registry>/<repository> or a directory path.
func Open(ctx context.Context, location string) (*Store, error) {
	var b backend
	var err error
	switch {
	case strings.HasPrefix(location, "file://"):
		b, err = openFile(strings.TrimPrefix(location, "file://"), true)
	case strings.HasPrefix(location, "ssm:"):
		b, err = openSSM(ctx, strings.TrimPrefix(location, "ssm:"))
	case strings.HasPrefix(location, "oci://"):
		b, err = openOCI(strings.TrimPrefix(location, "oci://"))
	case location == "" || schemeRule.MatchString(location):
		err = errors.New("want file://<absolute dir>, ssm:/<prefix>, oci://<registry>/<repository> or a directory path")
	default:
		b, err = openFile(location, false)
	}
	if err != nil {
		return nil, &Error{Location: location, Err: err}
	}
	return &Store{location: location, backend: b}, nil
}

// Pin points name at key, replacing whatever it pointed at.
func (s *Store) Pin(ctx context.Context, name string, key build.ImageKey) error {
	if err := checkName(name); err != nil {
		return &Error{Location: s.location, Name: name, Err: err}
	}
	if !keyRule.MatchString(string(key)) {
		return &Error{Location: s.location, Name: name, Err: fmt.Errorf("%q is not an image key", key)}
	}
	if err := s.backend.put(ctx, name, string(key)); err != nil {
		return &Error{Location: s.location, Name: name, Code: vendorCode(err), Err: err}
	}
	return nil
}

// Resolve returns the image key name points at, or a *NotFoundError when there is no such pin.
func (s *Store) Resolve(ctx context.Context, name string) (build.ImageKey, error) {
	if err := checkName(name); err != nil {
		return "", &Error{Location: s.location, Name: name, Err: err}
	}
	value, err := s.backend.get(ctx, name)
	if errors.Is(err, errNoPin) {
		return "", &NotFoundError{Location: s.location, Name: name}
	}
	if err != nil {
		return "", &Error{Location: s.location, Name: name, Code: vendorCode(err), Err: err}
	}
	if !keyRule.MatchString(value) {
		return "", &Error{Location: s.location, Name: name, Err: fmt.Errorf("holds %q, not an image key", value)}
	}
	return build.ImageKey(value), nil
}

func checkName(name string) error {
	if len(name) > maxName || !nameRule.MatchString(name) {
		return fmt.Errorf("a pin name is at most %d characters of /-separated segments, each a lowercase letter or digit then lowercase letters, digits, '.' and '-'", maxName)
	}
	return nil
}

func flat(name string) string { return strings.ReplaceAll(name, "/", "_") }

func vendorCode(err error) string {
	var api smithy.APIError
	var registry *transport.Error
	switch {
	case errors.As(err, &api):
		return api.ErrorCode()
	case errors.As(err, &registry) && len(registry.Errors) > 0:
		return string(registry.Errors[0].Code)
	}
	return ""
}
