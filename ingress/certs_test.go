package ingress_test

import (
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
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

// cacheFile is the name ACMECerts caches a certificate under for domain from directoryURL.
func cacheFile(domain, directoryURL string) string {
	sum := sha256.Sum256([]byte(directoryURL + " " + domain))
	return "wildcard-" + hex.EncodeToString(sum[:6]) + ".pem"
}

// called reports whether the CA has been called within a few seconds.
func called(hits *atomic.Int32) bool {
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if hits.Load() > 0 {
			return true
		}
	}
	return false
}

func TestACMECache(t *testing.T) {
	day := 24 * time.Hour
	staging := "https://acme-staging-v02.api.letsencrypt.org/directory"
	cases := []struct {
		test      string
		notBefore time.Duration
		notAfter  time.Duration
		domain    string
		directory string
		serves    bool
		callsCA   bool
	}{
		{"fresh", -day, 89 * day, domain, "", true, false},
		{"due", -80 * day, 10 * day, domain, "", true, true},
		{"expired", -90 * day, -time.Hour, domain, "", false, true},
		{"empty", 0, 0, "", "", false, true},
		{"fresh for another domain", -day, 89 * day, "old.test", "", false, true},
		{"fresh from another directory", -day, 89 * day, domain, staging, false, true},
	}
	for _, c := range cases {
		t.Run(c.test, func(t *testing.T) {
			dir := t.TempDir()
			url, hits := downCA(t)
			var want *x509.Certificate
			if c.domain != "" {
				directory := c.directory
				if directory == "" {
					directory = url
				}
				cert := newCA(t, "acme").issue(t, "*."+c.domain, x509.ExtKeyUsageServerAuth, time.Now().Add(c.notBefore), time.Now().Add(c.notAfter), "*."+c.domain)
				writePEM(t, dir, cacheFile(c.domain, directory), cert)
				want = cert.Leaf
			}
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
			if c.callsCA && !called(hits) {
				t.Fatal("the CA was not called, want it called")
			}
			if !c.callsCA && hits.Load() > 0 {
				t.Fatal("the CA was called, want the cache served")
			}
		})
	}
}

func TestACMERenewsOnHandshake(t *testing.T) {
	dir := t.TempDir()
	url, hits := downCA(t)
	now := time.Now()
	cert := newCA(t, "acme").issue(t, "*."+domain, x509.ExtKeyUsageServerAuth, now.Add(-time.Second), now.Add(3*time.Second), "*."+domain)
	writePEM(t, dir, cacheFile(domain, url), cert)
	certs, err := ingress.ACMECerts(ingress.ACMEConfig{Domain: domain, Dir: dir, DirectoryURL: url})
	if err != nil {
		t.Fatalf("ACMECerts: %v", err)
	}
	if hits.Load() > 0 {
		t.Fatal("the CA was called at start, want the fresh certificate served")
	}
	leaf := cert.Leaf
	time.Sleep(time.Until(leaf.NotBefore.Add(leaf.NotAfter.Sub(leaf.NotBefore)*2/3)) + 50*time.Millisecond)
	hello := &tls.ClientHelloInfo{ServerName: "web-abc." + domain}
	for range 5 {
		if got, _ := certs.GetCertificate(hello); !got.Leaf.Equal(leaf) {
			t.Fatal("served another certificate, want the cached one while renewal fails")
		}
	}
	if !called(hits) {
		t.Fatal("a handshake past two thirds of the certificate's life did not call the CA")
	}
	time.Sleep(300 * time.Millisecond)
	attempt := hits.Load()
	for range 5 {
		certs.GetCertificate(hello)
	}
	time.Sleep(300 * time.Millisecond)
	if more := hits.Load() - attempt; more != 0 {
		t.Fatalf("the CA was called %d more times after a failed renewal, want none until the retry wait passes", more)
	}
}
