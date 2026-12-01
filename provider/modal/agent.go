package modal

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
)

// agentClient speaks the guest agent's HTTP API through the sandbox's encrypted Modal tunnel, carrying the agent token.
type agentClient struct {
	base   string
	header http.Header
	client *http.Client
}

func (c *agentClient) do(ctx context.Context, method, path string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return nil, err
	}
	for name, values := range c.header {
		req.Header[name] = values
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		resp.Body.Close()
		return nil, fmt.Errorf("agent %s %s answered %s", method, path, resp.Status)
	}
	return resp, nil
}

func (c *agentClient) Ready(ctx context.Context) (bool, error) {
	resp, err := c.do(ctx, http.MethodGet, "/healthz", nil)
	if err != nil {
		return false, err
	}
	defer resp.Body.Close()
	var health struct {
		Ready bool `json:"ready"`
	}
	err = json.NewDecoder(resp.Body).Decode(&health)
	return health.Ready, err
}

func (c *agentClient) Exec(ctx context.Context, command []string, env map[string]string, stdout, stderr io.Writer) (int, error) {
	body, err := json.Marshal(map[string]any{"command": command, "env": env})
	if err != nil {
		return 0, err
	}
	resp, err := c.do(ctx, http.MethodPost, "/exec", bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	stream := json.NewDecoder(resp.Body)
	for {
		var record struct {
			Stdout *string `json:"stdout"`
			Stderr *string `json:"stderr"`
			Exit   *int    `json:"exit"`
			Error  *string `json:"error"`
		}
		if err := stream.Decode(&record); err != nil {
			if errors.Is(err, io.EOF) {
				return 0, errors.New("agent exec stream ended without an exit code")
			}
			return 0, err
		}
		switch {
		case record.Exit != nil:
			return *record.Exit, nil
		case record.Error != nil:
			return 0, errors.New(*record.Error)
		case record.Stdout != nil:
			_, err = io.WriteString(stdout, *record.Stdout)
		case record.Stderr != nil:
			_, err = io.WriteString(stderr, *record.Stderr)
		}
		if err != nil {
			return 0, err
		}
	}
}

func (c *agentClient) Logs(ctx context.Context, service string, follow bool, w io.Writer) error {
	query := url.Values{"service": {service}, "follow": {strconv.FormatBool(follow)}}
	resp, err := c.do(ctx, http.MethodGet, "/logs?"+query.Encode(), nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	stream := json.NewDecoder(resp.Body)
	for {
		var record struct {
			Line string `json:"line"`
		}
		if err := stream.Decode(&record); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if _, err := io.WriteString(w, record.Line+"\n"); err != nil {
			return err
		}
	}
}
