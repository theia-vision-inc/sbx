package bridge_test

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/theia-vision-inc/sbx/ingress/bridge"
)

func listen(t *testing.T) net.Listener {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// serve serves bridge.Handler to target and returns its ws:// endpoint.
func serve(t *testing.T, target, token string) string {
	t.Helper()
	server := httptest.NewServer(bridge.Handler(target, token))
	t.Cleanup(server.Close)
	return "ws" + strings.TrimPrefix(server.URL, "http") + "/"
}

func tokenHeader(token string) http.Header {
	return http.Header{bridge.TokenHeader: []string{token}}
}

// echoTarget accepts TCP connections and answers each with its name, then echoes.
func echoTarget(t *testing.T, name string) string {
	t.Helper()
	l := listen(t)
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				io.WriteString(conn, name+"\n")
				io.Copy(conn, conn)
			}()
		}
	}()
	return l.Addr().String()
}

func dialBridge(t *testing.T, endpoint string, header http.Header) (net.Conn, *http.Response, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	ws, resp, err := websocket.Dial(ctx, endpoint, &websocket.DialOptions{HTTPHeader: header})
	if err != nil {
		return nil, resp, err
	}
	conn := websocket.NetConn(context.Background(), ws, websocket.MessageBinary)
	t.Cleanup(func() { conn.Close() })
	return conn, resp, nil
}

func readLine(t *testing.T, conn net.Conn) string {
	t.Helper()
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	var b strings.Builder
	buf := make([]byte, 1)
	for {
		if _, err := conn.Read(buf); err != nil {
			t.Fatalf("read: %v", err)
		}
		if buf[0] == '\n' {
			return b.String()
		}
		b.WriteByte(buf[0])
	}
}

func TestBridgeCarriesBytesToItsTarget(t *testing.T) {
	endpoint := serve(t, echoTarget(t, "fixed"), "tok")
	conn, _, err := dialBridge(t, endpoint, tokenHeader("tok"))
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	if got := readLine(t, conn); got != "fixed" {
		t.Fatalf("greeting = %q, want the fixed target's", got)
	}
	payload := strings.Repeat("x", 200_000) + "\n"
	go io.WriteString(conn, payload)
	if got := readLine(t, conn); len(got) != len(payload)-1 {
		t.Fatalf("echoed %d bytes, want %d", len(got), len(payload)-1)
	}
}

func TestBridgeHeadersCannotSelectAnotherTarget(t *testing.T) {
	other := echoTarget(t, "other")
	endpoint := serve(t, echoTarget(t, "fixed"), "")
	header := http.Header{
		"X-Forwarded-Host": {other},
		"X-Aws-Proxy-Port": {strings.Split(other, ":")[1]},
		"X-Sbx-Target":     {other},
		"Forwarded":        {"host=" + other},
	}
	conn, _, err := dialBridge(t, endpoint, header)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	if got := readLine(t, conn); got != "fixed" {
		t.Fatalf("reached %q, want the bridge's fixed target", got)
	}
}

func TestBridgeRefuses(t *testing.T) {
	target := echoTarget(t, "fixed")
	cases := []struct {
		test   string
		token  string
		path   string
		header http.Header
		status int
	}{
		{"query on the root", "", "?target=elsewhere", nil, http.StatusNotFound},
		{"wrong token", "tok", "", tokenHeader("nope"), http.StatusForbidden},
	}
	for _, c := range cases {
		t.Run(c.test, func(t *testing.T) {
			_, resp, err := dialBridge(t, serve(t, target, c.token)+c.path, c.header)
			if err == nil {
				t.Fatal("dial succeeded, want a refusal")
			}
			if resp == nil || resp.StatusCode != c.status {
				t.Fatalf("response = %v, want status %d", resp, c.status)
			}
		})
	}
}

func TestBridgeUnreachableTarget(t *testing.T) {
	l := listen(t)
	dead := l.Addr().String()
	l.Close()
	_, resp, err := dialBridge(t, serve(t, dead, ""), nil)
	if err == nil || resp == nil || resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("dial = %v, %v; want status 502", resp, err)
	}
}

func TestBridgeUnderStripPrefix(t *testing.T) {
	server := httptest.NewServer(http.StripPrefix("/tcp/8883", bridge.Handler(echoTarget(t, "fixed"), "")))
	t.Cleanup(server.Close)
	endpoint := "ws" + strings.TrimPrefix(server.URL, "http") + "/tcp/8883"
	conn, _, err := dialBridge(t, endpoint, nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	if got := readLine(t, conn); got != "fixed" {
		t.Fatalf("greeting = %q, want the fixed target's", got)
	}
	for _, path := range []string{"/other", "?target=elsewhere"} {
		if _, resp, err := dialBridge(t, endpoint+path, nil); err == nil || resp == nil || resp.StatusCode != http.StatusNotFound {
			t.Fatalf("dial %s = %v, %v; want status 404", path, resp, err)
		}
	}
}
