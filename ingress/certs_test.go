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

func served(t *testing.T, certs ingress.CertSource) *x509.Certificate {
	t.Helper()
	cert, err := certs.GetCertificate(&tls.ClientHelloInfo{ServerName: "web-abc." + domain})
	if err != nil {
		t.Fatalf("GetCertificate: %v", err)
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil {
		t.Fatal(err)
	}
	return leaf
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

func TestFileCertsSeparateFiles(t *testing.T) {
	ca := newCA(t, "public")
	dir := t.TempDir()
	pair := writePEM(t, dir, "pair.pem", ca.server(t, "*."+domain))
	certs, err := ingress.FileCerts(pair, pair)
	if err != nil {
		t.Fatalf("FileCerts: %v", err)
	}
	if got := served(t, certs).DNSNames; len(got) != 1 || got[0] != "*."+domain {
		t.Fatalf("served %v, want the file's wildcard", got)
	}
	missing := filepath.Join(dir, "missing.pem")
	_, err = ingress.FileCerts(missing, missing)
	wantCertError(t, err, "file "+missing, "")
}

// cache writes the ACME source's cached wildcard into dir with the given validity.
func cache(t *testing.T, dir string, notBefore, notAfter time.Time) *x509.Certificate {
	t.Helper()
	cert := newCA(t, "acme").issue(t, "*."+domain, x509.ExtKeyUsageServerAuth, notBefore, notAfter, "*."+domain)
	writePEM(t, dir, "wildcard.pem", cert)
	return cert.Leaf
}

func TestACMEServesFreshCache(t *testing.T) {
	dir := t.TempDir()
	want := cache(t, dir, time.Now().Add(-time.Hour), time.Now().Add(89*24*time.Hour))
	url, hits := downCA(t)
	certs, err := ingress.ACMECerts(ingress.ACMEConfig{Domain: domain, Dir: dir, DirectoryURL: url})
	if err != nil {
		t.Fatalf("ACMECerts: %v", err)
	}
	if got := served(t, certs); !got.Equal(want) {
		t.Fatal("served another certificate, want the cached one")
	}
	time.Sleep(100 * time.Millisecond)
	if hits.Load() != 0 {
		t.Fatalf("the CA got %d requests, want none for a fresh cache", hits.Load())
	}
}

func TestACMEObtainsWithoutUsableCache(t *testing.T) {
	cases := map[string]func(t *testing.T, dir string){
		"empty": func(*testing.T, string) {},
		"expired": func(t *testing.T, dir string) {
			cache(t, dir, time.Now().Add(-90*24*time.Hour), time.Now().Add(-time.Hour))
		},
	}
	for name, setup := range cases {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			setup(t, dir)
			url, hits := downCA(t)
			_, err := ingress.ACMECerts(ingress.ACMEConfig{Domain: domain, Dir: dir, DirectoryURL: url})
			wantCertError(t, err, "acme *."+domain, serverInternal)
			if hits.Load() == 0 {
				t.Fatal("the configured CA got no request")
			}
		})
	}
}

func TestACMERenewsDueCertificateInBackground(t *testing.T) {
	dir := t.TempDir()
	want := cache(t, dir, time.Now().Add(-80*24*time.Hour), time.Now().Add(10*24*time.Hour))
	url, hits := downCA(t)
	certs, err := ingress.ACMECerts(ingress.ACMEConfig{Domain: domain, Dir: dir, DirectoryURL: url})
	if err != nil {
		t.Fatalf("ACMECerts: %v", err)
	}
	if got := served(t, certs); !got.Equal(want) {
		t.Fatal("served another certificate, want the cached one while it renews")
	}
	deadline := time.Now().Add(5 * time.Second)
	for hits.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if hits.Load() == 0 {
		t.Fatal("no renewal reached the CA")
	}
	time.Sleep(200 * time.Millisecond)
	after := hits.Load()
	served(t, certs)
	time.Sleep(200 * time.Millisecond)
	if hits.Load() != after {
		t.Fatal("a failed renewal was retried on the next handshake, want it held back")
	}
}
