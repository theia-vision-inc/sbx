package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// Client calls a guest agent's API, sending headers (the provider's ingress credentials, the agent token) on each call.
type Client struct {
	base    string
	headers http.Header
	http    *http.Client
}

// Error is a failed call to the agent: a transport failure, a refusal with its HTTP status, or a failure the agent reported.
type Error struct {
	Op      string
	Status  int
	Message string
	Err     error
}

func (e *Error) Error() string {
	switch {
	case e.Err != nil:
		return fmt.Sprintf("agent %s: %v", e.Op, e.Err)
	case e.Status != 0:
		return fmt.Sprintf("agent %s: HTTP %d: %s", e.Op, e.Status, e.Message)
	}
	return fmt.Sprintf("agent %s: %s", e.Op, e.Message)
}

func (e *Error) Unwrap() error { return e.Err }

type LoadError struct {
	Message string
}

func (e *LoadError) Error() string { return e.Message }

type SeedError struct {
	Message string
}

func (e *SeedError) Error() string { return e.Message }

// NewClient returns a Client for the agent at baseURL.
func NewClient(baseURL string, headers http.Header) *Client {
	return NewClientWith(baseURL, headers, &http.Client{})
}

// NewClientWith returns a Client for the agent at baseURL that sends its calls through client, such as one trusting a provider's certificate.
func NewClientWith(baseURL string, headers http.Header, client *http.Client) *Client {
	return &Client{base: strings.TrimSuffix(baseURL, "/"), headers: headers.Clone(), http: client}
}

func (c *Client) call(ctx context.Context, op, method, path string, body io.Reader, header http.Header) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return nil, &Error{Op: op, Err: err}
	}
	for _, h := range []http.Header{c.headers, header} {
		for k, v := range h {
			req.Header[k] = v
		}
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, &Error{Op: op, Err: err}
	}
	if resp.StatusCode != http.StatusOK {
		defer resp.Body.Close()
		var refusal struct {
			Error string `json:"error"`
		}
		message := http.StatusText(resp.StatusCode)
		if json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&refusal) == nil && refusal.Error != "" {
			message = refusal.Error
		}
		return nil, &Error{Op: op, Status: resp.StatusCode, Message: message}
	}
	return resp, nil
}

func lines[T any](body io.Reader, op string, each func(T) (bool, error)) error {
	decoder := json.NewDecoder(body)
	for {
		var line T
		if err := decoder.Decode(&line); errors.Is(err, io.EOF) {
			return io.EOF
		} else if err != nil {
			return &Error{Op: op, Err: err}
		}
		if final, err := each(line); final || err != nil {
			return err
		}
	}
}

// Exec runs command in the sandbox with env added, streaming its output, and returns its exit code.
func (c *Client) Exec(ctx context.Context, command []string, env map[string]string, stdout, stderr io.Writer) (int, error) {
	body, err := json.Marshal(execRequest{Command: command, Env: env})
	if err != nil {
		return -1, &Error{Op: "exec", Err: err}
	}
	resp, err := c.call(ctx, "exec", http.MethodPost, "/exec", bytes.NewReader(body), http.Header{"Content-Type": {"application/json"}})
	if err != nil {
		return -1, err
	}
	defer resp.Body.Close()
	code := -1
	err = lines(resp.Body, "exec", func(line execLine) (bool, error) {
		switch {
		case line.Exit != nil:
			code = *line.Exit
			return true, nil
		case line.Error != "":
			return true, &Error{Op: "exec", Message: line.Error}
		case line.Stdout != "":
			_, err := io.WriteString(stdout, line.Stdout)
			return false, err
		default:
			_, err := io.WriteString(stderr, line.Stderr)
			return false, err
		}
	})
	if errors.Is(err, io.EOF) {
		return -1, &Error{Op: "exec", Message: "the agent ended the exec without an exit code"}
	}
	return code, err
}

// Logs writes a service's log lines to w; with follow it keeps writing until ctx ends.
func (c *Client) Logs(ctx context.Context, service string, follow bool, w io.Writer) error {
	query := url.Values{"service": {service}, "follow": {strconv.FormatBool(follow)}}
	resp, err := c.call(ctx, "logs", http.MethodGet, "/logs?"+query.Encode(), nil, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	err = lines(resp.Body, "logs", func(line logLine) (bool, error) {
		_, err := io.WriteString(w, line.Line+"\n")
		return false, err
	})
	if errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

// Ready reports whether the sandbox's ready check has passed since boot or the last deploy.
func (c *Client) Ready(ctx context.Context) (bool, error) {
	h, err := c.health(ctx, "ready")
	return h.Ready, err
}

func (c *Client) health(ctx context.Context, op string) (health, error) {
	resp, err := c.call(ctx, op, http.MethodGet, "/healthz", nil, nil)
	if err != nil {
		return health{}, err
	}
	defer resp.Body.Close()
	var h health
	if err := json.NewDecoder(resp.Body).Decode(&h); err != nil {
		return health{}, &Error{Op: op, Err: err}
	}
	return h, nil
}

// Prepared reports whether the agent has seeded and passed its ready check since boot, with or without a launch config.
func (c *Client) Prepared(ctx context.Context) (bool, error) {
	h, err := c.health(ctx, "prepared")
	if err == nil && h.LoadError != "" {
		return false, &LoadError{Message: h.LoadError}
	}
	if err == nil && h.SeedError != "" {
		return false, &SeedError{Message: h.SeedError}
	}
	return h.Prepared, err
}

// Deploy sends a gzip tar of project files as revision, writing the agent's progress lines to progress.
func (c *Client) Deploy(ctx context.Context, revision string, tarGz io.Reader, progress io.Writer) error {
	header := http.Header{"Content-Type": {"application/gzip"}, RevisionHeader: {revision}}
	resp, err := c.call(ctx, "deploy", http.MethodPost, "/deploy", tarGz, header)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	err = lines(resp.Body, "deploy", func(line deployLine) (bool, error) {
		switch {
		case line.Revision != "":
			return true, nil
		case line.Error != "":
			return true, &Error{Op: "deploy", Message: line.Error}
		}
		_, err := io.WriteString(progress, line.Progress+"\n")
		return false, err
	})
	if errors.Is(err, io.EOF) {
		return &Error{Op: "deploy", Message: "the agent ended the deploy without a result"}
	}
	return err
}
