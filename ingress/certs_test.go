package ingress_test

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/theia-vision-inc/sbx/ingress"
)

const serverInternal = "urn:ietf:params:acme:error:serverInternal"

// downCA is an ACME directory, trusted through lego's LEGO_CA_CERTIFICATES, that answers every request with a serverInternal problem and counts them.
func downCA(t *testing.T) (string, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusServiceUnavailable)
		w.Write([]byte(`{"type":"` + serverInternal + `","detail":"down","status":503}`))
	}))
	t.Cleanup(server.Close)
	roots := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(roots, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("LEGO_CA_CERTIFICATES", roots)
	return server.URL + "/directory", &hits
}

func wantCertError(t *testing.T, err error, source, code string) {
	t.Helper()
	var certErr *ingress.CertError
	if !errors.As(err, &certErr) {
		t.Fatalf("err = %v, want *ingress.CertError", err)
	}
	if certErr.Source != source || certErr.Code != code || certErr.Err == nil {
		t.Fatalf("CertError = %+v, want source %q, code %q and a cause", certErr, source, code)
	}
}

func TestFileCertsMissingFile(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing.pem")
	_, err := ingress.FileCerts(missing, missing)
	wantCertError(t, err, "file "+missing, "")
}

func TestACMECache(t *testing.T) {
	day := 24 * time.Hour
	cases := []struct {
		test      string
		notBefore time.Duration
		notAfter  time.Duration
		cached    bool
		serves    bool
		callsCA   bool
	}{
		{"fresh", -day, 89 * day, true, true, false},
		{"due", -80 * day, 10 * day, true, true, true},
		{"expired", -90 * day, -time.Hour, true, false, true},
		{"empty", 0, 0, false, false, true},
	}
	for _, c := range cases {
		t.Run(c.test, func(t *testing.T) {
			dir := t.TempDir()
			var want *x509.Certificate
			if c.cached {
				cert := newCA(t, "acme").issue(t, "*."+domain, x509.ExtKeyUsageServerAuth, time.Now().Add(c.notBefore), time.Now().Add(c.notAfter), "*."+domain)
				writePEM(t, dir, "wildcard.pem", cert)
				want = cert.Leaf
			}
			url, hits := downCA(t)
			certs, err := ingress.ACMECerts(ingress.ACMEConfig{Domain: domain, Dir: dir, DirectoryURL: url})
			if c.serves {
				if err != nil {
					t.Fatalf("ACMECerts: %v", err)
				}
				if got, _ := certs.GetCertificate(&tls.ClientHelloInfo{ServerName: "web-abc." + domain}); !got.Leaf.Equal(want) {
					t.Fatal("served another certificate, want the cached one")
				}
			} else {
				wantCertError(t, err, "acme *."+domain, serverInternal)
			}
			if called := hits.Load() > 0; called != c.callsCA {
				t.Fatalf("the CA was called: %v, want %v", called, c.callsCA)
			}
		})
	}
}
