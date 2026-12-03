package provider

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/theia-vision-inc/sbx/ingress"
	"github.com/theia-vision-inc/sbx/spec"
)

// routes records each Route call and answers it; any other Provider method panics.
type routes struct {
	Provider
	calls []string
}

func (r *routes) Route(_ context.Context, id string, guest int) (Route, error) {
	r.calls = append(r.calls, fmt.Sprintf("%s:%d", id, guest))
	return Route{Endpoint: "wss://vm.example"}, nil
}

func portsSpec() *spec.Spec {
	return &spec.Spec{
		Name:    "demo",
		Secrets: []string{"API_KEY", "DB_PASSWORD"},
		Ports: map[string]spec.Port{
			"web":    {Protocol: spec.ProtocolHTTPS, Guest: 8080},
			"web-ui": {Protocol: spec.ProtocolHTTPS, Guest: 3000},
			"iot":    {Protocol: spec.ProtocolTLS, Guest: 1883, Public: 8883},
		},
	}
}

//----//
// TESTS FOR Resolver (public name to a provider route)
//----//

func TestResolverRoutesHTTPSAndTLSPortsToTheSpecGuestPort(t *testing.T) {
	p := &routes{}
	resolve := Resolver(p, portsSpec(), "sbx.example.com")
	for _, c := range []struct {
		host string
		port int
	}{
		{"web-abc.sbx.example.com", 443},
		{"web-ui-abc.sbx.example.com", 443},
		{"web-microvm-0123.sbx.example.com", 443},
		{"iot-abc.sbx.example.com", 8883},
	} {
		if _, err := resolve(context.Background(), c.host, c.port); err != nil {
			t.Fatalf("Resolve(%s, %d): %v", c.host, c.port, err)
		}
	}
	if want := []string{"abc:8080", "abc:3000", "microvm-0123:8080", "abc:1883"}; !slices.Equal(p.calls, want) {
		t.Fatalf("Route calls = %v, want %v", p.calls, want)
	}
}

func TestResolverRefusesUnknownNames(t *testing.T) {
	p := &routes{}
	resolve := Resolver(p, portsSpec(), "sbx.example.com")
	for _, c := range []struct {
		host string
		port int
	}{
		{"web-abc.other.example.com", 443},
		{"api-abc.sbx.example.com", 443},
		{"web-abc.sbx.example.com", 8883},
		{"iot-abc.sbx.example.com", 443},
		{"iot-abc.sbx.example.com", 1883},
		{"web-.sbx.example.com", 443},
		{"sbx.example.com", 443},
		{"x.web-abc.sbx.example.com", 443},
	} {
		_, err := resolve(context.Background(), c.host, c.port)
		var missing *NotFoundError
		if !errors.As(err, &missing) {
			t.Errorf("Resolve(%s, %d) error = %v, want a *NotFoundError", c.host, c.port, err)
		}
	}
	if len(p.calls) != 0 {
		t.Fatalf("Route called for refused names: %v", p.calls)
	}
}

func TestResolverIsTheIngressResolve(t *testing.T) {
	p := &routes{}
	cfg := ingress.Config{Resolve: Resolver(p, portsSpec(), "sbx.example.com")}
	if _, err := cfg.Resolve(context.Background(), "web-abc.sbx.example.com", 443); err != nil {
		t.Fatalf("Resolve: %v", err)
	}
}

//----//
// TESTS FOR LaunchOptions.Config (the launch config a provider writes)
//----//

func TestLaunchConfigCarriesExactlyTheSpecSecrets(t *testing.T) {
	opts := LaunchOptions{
		Spec:    portsSpec(),
		Secrets: map[string]string{"API_KEY": "k", "DB_PASSWORD": "p"},
		Env:     map[string]string{"MODE": "dev"},
	}
	got, err := opts.Config("abc", "sbx.example.com", "")
	if err != nil {
		t.Fatalf("Config: %v", err)
	}
	if got.ID != "abc" || got.Domain != "sbx.example.com" || got.Secrets["API_KEY"] != "k" || got.Env["MODE"] != "dev" {
		t.Fatalf("Config = %+v", got)
	}
	for _, secrets := range []map[string]string{
		{"API_KEY": "k"},
		{"API_KEY": "k", "DB_PASSWORD": "p", "EXTRA": "x"},
	} {
		opts.Secrets = secrets
		if _, err := opts.Config("abc", "sbx.example.com", ""); err == nil {
			t.Errorf("Config with secrets %v succeeded, want the spec's names exactly", secrets)
		}
	}
}
