package provider

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/theia-vision-inc/sbx/spec"
)

// routeOnly answers Route for every sandbox and fails the test on any other call.
type routeOnly struct {
	Provider
	calls []string
}

func (r *routeOnly) Route(_ context.Context, id string, _ int) (Route, error) {
	r.calls = append(r.calls, id)
	return Route{Endpoint: "wss://vm.example/tcp/" + id, Header: http.Header{}}, nil
}

func portsSpec() *spec.Spec {
	return &spec.Spec{
		Name:    "demo",
		Secrets: []string{"API_KEY", "DB_PASSWORD"},
		Ports: map[string]spec.Port{
			"web":    {Protocol: spec.ProtocolHTTPS, Guest: 8080},
			"web-ui": {Protocol: spec.ProtocolHTTPS, Guest: 3000},
			"iot":    {Protocol: spec.ProtocolTLS, Guest: 8883, Public: 8883},
		},
	}
}

//----//
// TESTS FOR Resolver (public name to a provider route)
//----//

func TestResolverRoutesHTTPSAndTLSPorts(t *testing.T) {
	p := &routeOnly{}
	resolve := Resolver(p, portsSpec(), "sbx.example.com")
	cases := []struct {
		host string
		port int
		id   string
	}{
		{"web-abc.sbx.example.com", 443, "abc"},
		{"web-ui-abc.sbx.example.com", 443, "abc"},
		{"web-microvm-0123.sbx.example.com", 443, "microvm-0123"},
		{"iot-abc.sbx.example.com", 8883, "abc"},
	}
	for _, c := range cases {
		route, err := resolve(context.Background(), c.host, c.port)
		if err != nil {
			t.Fatalf("Resolve(%s, %d): %v", c.host, c.port, err)
		}
		if route.Endpoint != "wss://vm.example/tcp/"+c.id {
			t.Errorf("Resolve(%s, %d) endpoint = %q, want sandbox %q", c.host, c.port, route.Endpoint, c.id)
		}
	}
	if got := p.calls; len(got) != len(cases) {
		t.Fatalf("Route calls = %v, want %d", got, len(cases))
	}
}

func TestResolverPassesTheSpecGuestPort(t *testing.T) {
	var guests []int
	p := &guestRecorder{guests: &guests}
	resolve := Resolver(p, portsSpec(), "sbx.example.com")
	for _, host := range []string{"web-abc.sbx.example.com", "web-ui-abc.sbx.example.com"} {
		if _, err := resolve(context.Background(), host, 443); err != nil {
			t.Fatalf("Resolve(%s): %v", host, err)
		}
	}
	if _, err := resolve(context.Background(), "iot-abc.sbx.example.com", 8883); err != nil {
		t.Fatalf("Resolve(iot): %v", err)
	}
	if want := []int{8080, 3000, 8883}; len(guests) != 3 || guests[0] != want[0] || guests[1] != want[1] || guests[2] != want[2] {
		t.Fatalf("guest ports = %v, want %v", guests, want)
	}
}

type guestRecorder struct {
	Provider
	guests *[]int
}

func (g *guestRecorder) Route(_ context.Context, _ string, guest int) (Route, error) {
	*g.guests = append(*g.guests, guest)
	return Route{Endpoint: "wss://vm.example"}, nil
}

func TestResolverRefusesUnknownNames(t *testing.T) {
	p := &routeOnly{}
	resolve := Resolver(p, portsSpec(), "sbx.example.com")
	for _, c := range []struct {
		host string
		port int
	}{
		{"web-abc.other.example.com", 443},
		{"api-abc.sbx.example.com", 443},
		{"web-abc.sbx.example.com", 8883},
		{"iot-abc.sbx.example.com", 443},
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
