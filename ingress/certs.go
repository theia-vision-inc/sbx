package ingress

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/go-acme/lego/v4/acme"
	"github.com/go-acme/lego/v4/certcrypto"
	"github.com/go-acme/lego/v4/certificate"
	"github.com/go-acme/lego/v4/lego"
	"github.com/go-acme/lego/v4/providers/dns/route53"
	"github.com/go-acme/lego/v4/registration"
)

const renewRetry = time.Hour

// CertSource serves the front's certificate for *.<domain>.
type CertSource interface {
	GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error)
}

// CertError is a certificate that could not be loaded or obtained, with the ACME problem type as Code when the CA gave one.
type CertError struct {
	Source string
	Code   string
	Err    error
}

func (e *CertError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("certificate from %s: %s: %v", e.Source, e.Code, e.Err)
	}
	return fmt.Sprintf("certificate from %s: %v", e.Source, e.Err)
}

func (e *CertError) Unwrap() error { return e.Err }

// FileCerts serves the PEM certificate chain and key in certFile and keyFile, such as a wildcard from a private CA.
func FileCerts(certFile, keyFile string) (CertSource, error) {
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, &CertError{Source: "file " + certFile, Err: err}
	}
	return fileCerts{cert: &cert}, nil
}

type fileCerts struct{ cert *tls.Certificate }

func (f fileCerts) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) { return f.cert, nil }

// ACMEConfig names the wildcard's domain, the directory caching it and its account key, and the CA's directory URL (empty for Let's Encrypt).
type ACMEConfig struct {
	Domain       string
	Dir          string
	DirectoryURL string
}

// ACMECerts serves a wildcard for *.<Domain> obtained by DNS-01 through Route 53, cached in Dir and renewed in the background once two thirds of its life has passed.
func ACMECerts(cfg ACMEConfig) (CertSource, error) {
	a := &acmeCerts{cfg: cfg}
	cached, err := tls.LoadX509KeyPair(a.path(), a.path())
	if err == nil && time.Now().Before(cached.Leaf.NotAfter) {
		a.cert = &cached
		return a, nil
	}
	if err := a.obtain(); err != nil {
		return nil, err
	}
	return a, nil
}

type acmeCerts struct {
	cfg      ACMEConfig
	mu       sync.Mutex
	cert     *tls.Certificate
	renewing bool
	nextTry  time.Time
}

func (a *acmeCerts) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	leaf := a.cert.Leaf
	renewAt := leaf.NotAfter.Add(-leaf.NotAfter.Sub(leaf.NotBefore) / 3)
	if now := time.Now(); now.After(renewAt) && now.After(a.nextTry) && !a.renewing {
		a.renewing = true
		go a.renew()
	}
	return a.cert, nil
}

func (a *acmeCerts) renew() {
	err := a.obtain()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.renewing = false
	if err != nil {
		a.nextTry = time.Now().Add(renewRetry)
		slog.Warn("Certificate renewal failed", "domain", a.cfg.Domain, "retry_in", renewRetry.String(), "error", err)
	}
}

func (a *acmeCerts) path() string { return filepath.Join(a.cfg.Dir, "wildcard.pem") }

func (a *acmeCerts) obtain() error {
	pair, err := a.request()
	if err != nil {
		code := ""
		if problem := (*acme.ProblemDetails)(nil); errors.As(err, &problem) {
			code = problem.Type
		}
		return &CertError{Source: "acme *." + a.cfg.Domain, Code: code, Err: err}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.cert = pair
	return nil
}

func (a *acmeCerts) request() (*tls.Certificate, error) {
	if err := os.MkdirAll(a.cfg.Dir, 0o700); err != nil {
		return nil, err
	}
	key, err := a.accountKey()
	if err != nil {
		return nil, err
	}
	user := &acmeUser{key: key}
	config := lego.NewConfig(user)
	if a.cfg.DirectoryURL != "" {
		config.CADirURL = a.cfg.DirectoryURL
	}
	config.Certificate.KeyType = certcrypto.EC256
	client, err := lego.NewClient(config)
	if err != nil {
		return nil, err
	}
	provider, err := route53.NewDNSProvider()
	if err != nil {
		return nil, err
	}
	if err := client.Challenge.SetDNS01Provider(provider); err != nil {
		return nil, err
	}
	if user.reg, err = client.Registration.Register(registration.RegisterOptions{TermsOfServiceAgreed: true}); err != nil {
		return nil, err
	}
	res, err := client.Certificate.Obtain(certificate.ObtainRequest{Domains: []string{"*." + a.cfg.Domain}, Bundle: true})
	if err != nil {
		return nil, err
	}
	combined := append(append([]byte(nil), res.Certificate...), res.PrivateKey...)
	pair, err := tls.X509KeyPair(combined, combined)
	if err != nil {
		return nil, err
	}
	if err := writeFile(a.path(), combined); err != nil {
		return nil, err
	}
	slog.Info("Certificate obtained", "domain", a.cfg.Domain, "not_after", pair.Leaf.NotAfter)
	return &pair, nil
}

func (a *acmeCerts) accountKey() (crypto.Signer, error) {
	path := filepath.Join(a.cfg.Dir, "account.key")
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return nil, err
		}
		der, err := x509.MarshalPKCS8PrivateKey(key)
		if err != nil {
			return nil, err
		}
		return key, writeFile(path, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))
	}
	if err != nil {
		return nil, err
	}
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, fmt.Errorf("%s holds no PEM key", path)
	}
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		return nil, err
	}
	signer, ok := key.(crypto.Signer)
	if !ok {
		return nil, fmt.Errorf("%s holds a key that cannot sign", path)
	}
	return signer, nil
}

func writeFile(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

type acmeUser struct {
	key crypto.Signer
	reg *registration.Resource
}

func (u *acmeUser) GetEmail() string                        { return "" }
func (u *acmeUser) GetRegistration() *registration.Resource { return u.reg }
func (u *acmeUser) GetPrivateKey() crypto.PrivateKey        { return u.key }
