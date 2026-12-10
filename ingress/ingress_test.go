package ingress_test

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/theia-vision-inc/sbx/ingress"
	"github.com/theia-vision-inc/sbx/ingress/bridge"
)

const domain = "sbx.test"

type testCA struct {
	cert *x509.Certificate
	key  *ecdsa.PrivateKey
	pool *x509.CertPool
}

func newCA(t *testing.T, name string) *testCA {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: name},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(cert)
	return &testCA{cert: cert, key: key, pool: pool}
}

// issue signs a leaf for cn, valid from notBefore to notAfter, for the DNS names given.
func (ca *testCA) issue(t *testing.T, cn string, usage x509.ExtKeyUsage, notBefore, notAfter time.Time, names ...string) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	serial, err := rand.Int(rand.Reader, big.NewInt(1<<62))
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: cn},
		DNSNames:     names,
		NotBefore:    notBefore,
		NotAfter:     notAfter,
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{usage},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, ca.cert, &key.PublicKey, ca.key)
	if err != nil {
		t.Fatal(err)
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}
}

func (ca *testCA) server(t *testing.T, names ...string) tls.Certificate {
	t.Helper()
	return ca.issue(t, names[0], x509.ExtKeyUsageServerAuth, time.Now().Add(-time.Hour), time.Now().Add(24*time.Hour), names...)
}

// writePEM writes cert's chain and key to one file and returns its path.
func writePEM(t *testing.T, dir, name string, cert tls.Certificate) string {
	t.Helper()
	key, err := x509.MarshalPKCS8PrivateKey(cert.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	var out []byte
	for _, der := range cert.Certificate {
		out = append(out, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})...)
	}
	out = append(out, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: key})...)
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, out, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// wildcard returns the ingress's static certificate for *.sbx.test, signed by ca.
func wildcard(t *testing.T, ca *testCA) ingress.CertSource {
	t.Helper()
	path := writePEM(t, t.TempDir(), "wildcard.pem", ca.server(t, "*."+domain))
	certs, err := ingress.FileCerts(path, path)
	if err != nil {
		t.Fatalf("FileCerts: %v", err)
	}
	return certs
}

type lookup struct {
	host string
	port int
}

// routes is a fake provider's route table that records every lookup.
type routes struct {
	mu      sync.Mutex
	table   map[lookup]ingress.Route
	err     error
	lookups []lookup
}

func (r *routes) resolve(_ context.Context, host string, port int) (ingress.Route, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lookups = append(r.lookups, lookup{host, port})
	return r.table[lookup{host, port}], r.err
}

func (r *routes) seen() []lookup {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]lookup(nil), r.lookups...)
}

type running struct {
	front       string
	passthrough map[int]string
	done        chan error
}

// start runs the ingress on loopback listeners, one passthrough listener per public port.
func start(t *testing.T, cfg ingress.Config, ports ...int) *running {
	t.Helper()
	front := listen(t)
	r := &running{front: front.Addr().String(), passthrough: map[int]string{}, done: make(chan error, 1)}
	listeners := map[int]net.Listener{}
	for _, port := range ports {
		l := listen(t)
		listeners[port] = l
		r.passthrough[port] = l.Addr().String()
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() { r.done <- ingress.Run(ctx, cfg, front, listeners) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-r.done:
		case <-time.After(5 * time.Second):
			t.Error("Run did not return after its context ended")
		}
	})
	return r
}

func listen(t *testing.T) net.Listener {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return l
}

// serveBridge serves bridge.Handler to target and returns its ws:// endpoint.
func serveBridge(t *testing.T, target, token string) string {
	t.Helper()
	server := httptest.NewServer(bridge.Handler(target, token))
	t.Cleanup(server.Close)
	return "ws" + strings.TrimPrefix(server.URL, "http") + "/"
}

func tokenHeader(token string) http.Header {
	return http.Header{bridge.TokenHeader: []string{token}}
}

// browser trusts only ca and resolves every name to addr, as a wildcard DNS record would.
func browser(ca *testCA, addr string) *http.Client {
	return &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: ca.pool},
			DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, network, addr)
			},
		},
	}
}

func TestBrowserReachesHTTPSName(t *testing.T) {
	ca := newCA(t, "public")
	guest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "hello %s %s", r.Host, r.URL.Path)
	}))
	t.Cleanup(guest.Close)
	table := &routes{table: map[lookup]ingress.Route{
		{"web-abc." + domain, 443}: {Endpoint: serveBridge(t, guest.Listener.Addr().String(), "tok"), Header: tokenHeader("tok")},
	}}
	in := start(t, ingress.Config{Certs: wildcard(t, ca), Resolve: table.resolve})

	resp, err := browser(ca, in.front).Get("https://web-abc." + domain + "/page")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || string(body) != "hello web-abc.sbx.test /page" {
		t.Fatalf("got %d %q, want 200 from the guest", resp.StatusCode, body)
	}
	if got := table.seen(); len(got) != 1 || got[0] != (lookup{"web-abc." + domain, 443}) {
		t.Fatalf("Resolve calls = %v, want one for web-abc.sbx.test on 443", got)
	}
}

// mtlsGuest is a device endpoint that requires a client certificate from deviceCA and answers with its common name and the server name it was asked for.
func mtlsGuest(t *testing.T, deviceCA *testCA, name string) (string, *atomic.Int32) {
	t.Helper()
	var accepted atomic.Int32
	l, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{
		Certificates: []tls.Certificate{deviceCA.server(t, name)},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    deviceCA.pool,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			conn, err := l.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			go func() {
				defer conn.Close()
				tc := conn.(*tls.Conn)
				if err := tc.Handshake(); err != nil {
					return
				}
				state := tc.ConnectionState()
				fmt.Fprintf(tc, "%s %s\n", state.PeerCertificates[0].Subject.CommonName, state.ServerName)
				io.Copy(io.Discard, tc)
			}()
		}
	}()
	return l.Addr().String(), &accepted
}

func device(t *testing.T, deviceCA *testCA) tls.Certificate {
	t.Helper()
	return deviceCA.issue(t, "device-1", x509.ExtKeyUsageClientAuth, time.Now().Add(-time.Hour), time.Now().Add(time.Hour))
}

func TestMutualTLSPassesThrough(t *testing.T) {
	for _, via := range []string{"bridge", "direct"} {
		t.Run(via, func(t *testing.T) {
			deviceCA := newCA(t, "device")
			name := "mqtt-abc." + domain
			guest, _ := mtlsGuest(t, deviceCA, name)
			endpoint := "tcp://" + guest
			if via == "bridge" {
				endpoint = serveBridge(t, guest, "")
			}
			table := &routes{table: map[lookup]ingress.Route{{name, 8883}: {Endpoint: endpoint}}}
			in := start(t, ingress.Config{Certs: wildcard(t, newCA(t, "public")), Resolve: table.resolve}, 8883)

			conn, err := tls.Dial("tcp", in.passthrough[8883], &tls.Config{
				ServerName:   name,
				RootCAs:      deviceCA.pool,
				Certificates: []tls.Certificate{device(t, deviceCA)},
			})
			if err != nil {
				t.Fatalf("mutual TLS through the ingress: %v", err)
			}
			defer conn.Close()
			line, err := bufio.NewReader(conn).ReadString('\n')
			if err != nil {
				t.Fatal(err)
			}
			if line != "device-1 "+name+"\n" {
				t.Fatalf("guest saw %q, want the device's certificate and the original server name", line)
			}
			if got := table.seen(); len(got) != 1 || got[0] != (lookup{name, 8883}) {
				t.Fatalf("Resolve calls = %v, want one for %s on 8883", got, name)
			}
		})
	}
}

// wantClosed asserts the connection ends without a TLS session.
func wantClosed(t *testing.T, addr, serverName string, roots *x509.CertPool) {
	t.Helper()
	raw, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	raw.SetDeadline(time.Now().Add(5 * time.Second))
	conn := tls.Client(raw, &tls.Config{ServerName: serverName, RootCAs: roots, InsecureSkipVerify: serverName == ""})
	if err := conn.Handshake(); err == nil {
		_, err := conn.Read(make([]byte, 1))
		var netErr net.Error
		if err == nil || errors.As(err, &netErr) && netErr.Timeout() {
			t.Fatal("connection stayed open, want it closed")
		}
		return
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		t.Fatal("connection timed out, want it closed")
	}
}

func TestRefusedConnectionsClose(t *testing.T) {
	deviceCA := newCA(t, "device")
	public := newCA(t, "public")
	name := "mqtt-abc." + domain
	guest, accepted := mtlsGuest(t, deviceCA, name)
	good := ingress.Route{Endpoint: "tcp://" + guest}
	cases := []struct {
		test       string
		table      map[lookup]ingress.Route
		err        error
		port       int
		serverName string
	}{
		{"unknown host", map[lookup]ingress.Route{{"other-abc." + domain, 8883}: good}, nil, 8883, name},
		{"resolve error", map[lookup]ingress.Route{{name, 8883}: good}, errors.New("sandbox gone"), 8883, name},
		{"no server name", map[lookup]ingress.Route{{"", 8883}: good}, nil, 8883, ""},
		{"unknown host on 443", map[lookup]ingress.Route{{name, 8883}: good}, nil, 443, "web-abc." + domain},
		{"unsupported endpoint", map[lookup]ingress.Route{{name, 8883}: {Endpoint: "http://" + guest}}, nil, 8883, name},
	}
	for _, c := range cases {
		t.Run(c.test, func(t *testing.T) {
			table := &routes{table: c.table, err: c.err}
			in := start(t, ingress.Config{Certs: wildcard(t, public), Resolve: table.resolve}, 8883)
			addr := in.front
			if c.port != 443 {
				addr = in.passthrough[c.port]
			}
			before := accepted.Load()
			wantClosed(t, addr, c.serverName, public.pool)
			if accepted.Load() != before {
				t.Fatal("the guest was dialed, want the connection closed before forwarding")
			}
		})
	}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestRefusedLookupLogsAFailureAsAWarningAndAnUnknownNameAsInfo(t *testing.T) {
	public := newCA(t, "public")
	cases := []struct {
		test  string
		err   error
		want  []string
		avoid string
	}{
		{"provider failure", errors.New("lambda-microvm route mvm-1: AccessDeniedException: not authorized"), []string{"level=WARN", "route lookup failed", "AccessDeniedException"}, ""},
		{"unknown name", nil, []string{"level=INFO", "reason=\"no route\""}, "level=WARN"},
	}
	for _, c := range cases {
		t.Run(c.test, func(t *testing.T) {
			logs := &syncBuffer{}
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
			t.Cleanup(func() { slog.SetDefault(prev) })
			in := start(t, ingress.Config{Certs: wildcard(t, public), Resolve: (&routes{err: c.err}).resolve})
			wantClosed(t, in.front, "web-abc."+domain, public.pool)
			out := logs.String()
			if c.avoid != "" && strings.Contains(out, c.avoid) {
				t.Errorf("the refusal logged %q, want no %s", out, c.avoid)
			}
			for _, line := range strings.Split(out, "\n") {
				if !strings.Contains(line, "Ingress refused a connection") {
					continue
				}
				for _, want := range c.want {
					if !strings.Contains(line, want) {
						t.Errorf("the refusal logged %q, want %s on the same record", line, want)
					}
				}
				return
			}
			t.Errorf("no refusal was logged in %q", out)
		})
	}
}

func TestClientHelloDeadline(t *testing.T) {
	t.Parallel()
	in := start(t, ingress.Config{Certs: wildcard(t, newCA(t, "public")), Resolve: (&routes{}).resolve}, 8883)
	conn, err := net.Dial("tcp", in.passthrough[8883])
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	began := time.Now()
	conn.SetReadDeadline(began.Add(20 * time.Second))
	_, err = conn.Read(make([]byte, 1))
	if waited := time.Since(began); err == nil || waited < 9*time.Second || waited > 15*time.Second {
		t.Fatalf("silent connection ended after %v with %v, want closed after 10s", waited, err)
	}
}

func TestIdleStop(t *testing.T) {
	front := listen(t)
	began := time.Now()
	err := ingress.Run(context.Background(), ingress.Config{Certs: wildcard(t, newCA(t, "public")), Resolve: (&routes{}).resolve, Idle: 200 * time.Millisecond}, front, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if waited := time.Since(began); waited < 200*time.Millisecond || waited > 3*time.Second {
		t.Fatalf("Run returned after %v, want about 200ms", waited)
	}
	if _, err := net.Dial("tcp", front.Addr().String()); err == nil {
		t.Fatal("front listener still accepts after idle stop")
	}
}

func TestIdleStopWaitsForOpenConnections(t *testing.T) {
	deviceCA := newCA(t, "device")
	name := "mqtt-abc." + domain
	guest, _ := mtlsGuest(t, deviceCA, name)
	table := &routes{table: map[lookup]ingress.Route{{name, 8883}: {Endpoint: "tcp://" + guest}}}
	in := start(t, ingress.Config{Certs: wildcard(t, newCA(t, "public")), Resolve: table.resolve, Idle: 200 * time.Millisecond}, 8883)

	conn, err := tls.Dial("tcp", in.passthrough[8883], &tls.Config{ServerName: name, RootCAs: deviceCA.pool, Certificates: []tls.Certificate{device(t, deviceCA)}})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-in.done:
		t.Fatalf("Run returned %v while a connection was open", err)
	case <-time.After(800 * time.Millisecond):
	}
	conn.Close()
	select {
	case err := <-in.done:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		in.done <- nil
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not stop after the last connection closed and the idle time passed")
	}
}

func TestAnOpenConnectionResolvesItsRouteAgainEachRefresh(t *testing.T) {
	public := newCA(t, "public")
	deviceCA := newCA(t, "device")
	for _, listener := range []string{"front", "passthrough"} {
		t.Run(listener, func(t *testing.T) {
			name, port := "web-abc."+domain, 443
			config := &tls.Config{ServerName: name, RootCAs: public.pool}
			guest := echoAfterEOF(t, nil)
			if listener == "passthrough" {
				name, port = "mqtt-abc."+domain, 8883
				config = &tls.Config{ServerName: name, RootCAs: deviceCA.pool, Certificates: []tls.Certificate{device(t, deviceCA)}}
				guest, _ = mtlsGuest(t, deviceCA, name)
			}
			table := &routes{table: map[lookup]ingress.Route{{name, port}: {Endpoint: "tcp://" + guest, Refresh: 50 * time.Millisecond}}}
			in := start(t, ingress.Config{Certs: wildcard(t, public), Resolve: table.resolve}, 8883)
			addr := in.front
			if listener == "passthrough" {
				addr = in.passthrough[8883]
			}
			conn, err := tls.Dial("tcp", addr, config)
			if err != nil {
				t.Fatal(err)
			}
			time.Sleep(400 * time.Millisecond)
			if n := len(table.seen()); n < 4 {
				t.Fatalf("a connection open for 400ms with a 50ms refresh resolved its route %d times; want at least 4", n)
			}
			conn.Close()
			time.Sleep(100 * time.Millisecond)
			closed := len(table.seen())
			time.Sleep(300 * time.Millisecond)
			if n := len(table.seen()); n != closed {
				t.Fatalf("route lookups went from %d to %d after the connection closed; want none", closed, n)
			}
		})
	}
}

func TestRefreshTriesAgainAfterAFailedLookup(t *testing.T) {
	var calls atomic.Int32
	stop := ingress.Refresh(context.Background(), 20*time.Millisecond, func(context.Context) error {
		calls.Add(1)
		return errors.New("lookup failed")
	})
	time.Sleep(200 * time.Millisecond)
	stop()
	n := calls.Load()
	if n < 3 {
		t.Fatalf("a refresh whose lookups fail resolved %d times in 200ms at 20ms; want at least 3", n)
	}
	time.Sleep(100 * time.Millisecond)
	if after := calls.Load(); after != n {
		t.Fatalf("lookups went from %d to %d after stop; want none", n, after)
	}
}

func TestIdleStopIgnoresRefusedConnections(t *testing.T) {
	in := start(t, ingress.Config{Certs: wildcard(t, newCA(t, "public")), Resolve: (&routes{}).resolve, Idle: 300 * time.Millisecond}, 8883)
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(50 * time.Millisecond):
			}
			for _, addr := range []string{in.front, in.passthrough[8883]} {
				if conn, err := net.Dial("tcp", addr); err == nil {
					conn.Close()
				}
			}
		}
	}()
	select {
	case err := <-in.done:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
		in.done <- nil
	case <-time.After(3 * time.Second):
		t.Fatal("refused connections kept the ingress up past its idle time")
	}
}

// echoAfterEOF is a guest that reads each connection to end of stream, then writes back what it read and closes; with config it speaks TLS.
func echoAfterEOF(t *testing.T, config *tls.Config) string {
	t.Helper()
	l := listen(t)
	t.Cleanup(func() { l.Close() })
	accept := l
	if config != nil {
		accept = tls.NewListener(l, config)
	}
	go func() {
		for {
			conn, err := accept.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				request, _ := io.ReadAll(conn)
				conn.Write(request)
			}()
		}
	}()
	return l.Addr().String()
}

func TestHalfCloseReachesTheGuest(t *testing.T) {
	public := newCA(t, "public")
	deviceCA := newCA(t, "device")
	for _, listener := range []string{"front", "passthrough"} {
		for _, via := range []string{"bridge", "direct"} {
			t.Run(listener+"/"+via, func(t *testing.T) {
				name, port, roots := "web-abc."+domain, 443, public.pool
				var guestTLS *tls.Config
				if listener == "passthrough" {
					name, port, roots = "mqtt-abc."+domain, 8883, deviceCA.pool
					guestTLS = &tls.Config{Certificates: []tls.Certificate{deviceCA.server(t, name)}}
				}
				guest := echoAfterEOF(t, guestTLS)
				endpoint := "tcp://" + guest
				if via == "bridge" {
					endpoint = serveBridge(t, guest, "")
				}
				table := &routes{table: map[lookup]ingress.Route{{name, port}: {Endpoint: endpoint}}}
				in := start(t, ingress.Config{Certs: wildcard(t, public), Resolve: table.resolve}, 8883)
				addr := in.front
				if listener == "passthrough" {
					addr = in.passthrough[8883]
				}
				raw, err := net.Dial("tcp", addr)
				if err != nil {
					t.Fatal(err)
				}
				defer raw.Close()
				raw.SetDeadline(time.Now().Add(5 * time.Second))
				conn := tls.Client(raw, &tls.Config{ServerName: name, RootCAs: roots})
				if _, err := io.WriteString(conn, "request"); err != nil {
					t.Fatal(err)
				}
				if err := conn.CloseWrite(); err != nil {
					t.Fatal(err)
				}
				if err := raw.(*net.TCPConn).CloseWrite(); err != nil {
					t.Fatal(err)
				}
				got, err := io.ReadAll(conn)
				if err != nil || string(got) != "request" {
					t.Fatalf("response after half-close = %q, %v; want %q and end of stream", got, err, "request")
				}
			})
		}
	}
}

func TestRunStopsWithAHalfClosedConnection(t *testing.T) {
	deviceCA := newCA(t, "device")
	name := "mqtt-abc." + domain
	guest := listen(t)
	t.Cleanup(func() { guest.Close() })
	hold := make(chan struct{})
	t.Cleanup(func() { close(hold) })
	sawEOF := make(chan struct{})
	go func() {
		conn, err := tls.NewListener(guest, &tls.Config{Certificates: []tls.Certificate{deviceCA.server(t, name)}}).Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		io.ReadAll(conn)
		close(sawEOF)
		<-hold
	}()
	table := &routes{table: map[lookup]ingress.Route{{name, 8883}: {Endpoint: "tcp://" + guest.Addr().String()}}}
	passthrough := listen(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- ingress.Run(ctx, ingress.Config{Certs: wildcard(t, newCA(t, "public")), Resolve: table.resolve}, listen(t), map[int]net.Listener{8883: passthrough})
	}()

	raw, err := net.Dial("tcp", passthrough.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	if err := tls.Client(raw, &tls.Config{ServerName: name, RootCAs: deviceCA.pool}).Handshake(); err != nil {
		t.Fatal(err)
	}
	if err := raw.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-sawEOF:
	case <-time.After(5 * time.Second):
		t.Fatal("the guest never saw the client's end of stream")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not return after its context ended while the guest held a half-closed connection")
	}
}
