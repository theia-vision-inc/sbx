package ingress

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync/atomic"
	"time"

	"github.com/go-acme/lego/v4/acme"
	"github.com/go-acme/lego/v4/certcrypto"
	"github.com/go-acme/lego/v4/certificate"
	"github.com/go-acme/lego/v4/lego"
	"github.com/go-acme/lego/v4/providers/dns/route53"
	"github.com/go-acme/lego/v4/registration"
)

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
	return staticCert{cert: &cert}, nil
}

type staticCert struct{ cert *tls.Certificate }

func (s staticCert) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	return s.cert, nil
}

// ACMEConfig names the wildcard's domain, the directory caching it, and the CA's directory URL (empty for Let's Encrypt).
type ACMEConfig struct {
	Domain       string
	Dir          string
	DirectoryURL string
}

// ACMECerts serves a wildcard for *.<Domain> obtained by DNS-01 through Route 53 and cached in Dir, renewed in the background once two thirds of its life has passed.
func ACMECerts(cfg ACMEConfig) (CertSource, error) {
	if cfg.DirectoryURL == "" {
		cfg.DirectoryURL = lego.LEDirectoryProduction
	}
	sum := sha256.Sum256([]byte(cfg.DirectoryURL + " " + cfg.Domain))
	a := &acmeCerts{cfg: cfg, path: filepath.Join(cfg.Dir, "wildcard-"+hex.EncodeToString(sum[:6])+".pem")}
	cached, err := tls.LoadX509KeyPair(a.path, a.path)
	if err != nil || !time.Now().Before(cached.Leaf.NotAfter) {
		pair, err := obtain(cfg, a.path)
		if err != nil {
			return nil, acmeError(cfg, err)
		}
		a.cert.Store(pair)
		return a, nil
	}
	a.cert.Store(&cached)
	if due(cached.Leaf) {
		a.renew()
	}
	return a, nil
}

const renewRetry = 30 * time.Minute

type acmeCerts struct {
	cfg      ACMEConfig
	path     string
	cert     atomic.Pointer[tls.Certificate]
	renewing atomic.Bool
}

func (a *acmeCerts) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	cert := a.cert.Load()
	if due(cert.Leaf) {
		a.renew()
	}
	return cert, nil
}

func (a *acmeCerts) renew() {
	if !a.renewing.CompareAndSwap(false, true) {
		return
	}
	go func() {
		pair, err := obtain(a.cfg, a.path)
		if err != nil {
			slog.Warn("Certificate renewal failed, serving the current one", "domain", a.cfg.Domain, "not_after", a.cert.Load().Leaf.NotAfter, "retry_in", renewRetry.String(), "error", acmeError(a.cfg, err))
			time.AfterFunc(renewRetry, func() { a.renewing.Store(false) })
			return
		}
		a.cert.Store(pair)
		a.renewing.Store(false)
	}()
}

func due(leaf *x509.Certificate) bool {
	return time.Since(leaf.NotBefore) >= leaf.NotAfter.Sub(leaf.NotBefore)*2/3
}

func acmeError(cfg ACMEConfig, err error) error {
	code := ""
	if problem := (*acme.ProblemDetails)(nil); errors.As(err, &problem) {
		code = problem.Type
	}
	return &CertError{Source: "acme *." + cfg.Domain, Code: code, Err: err}
}

func obtain(cfg ACMEConfig, path string) (*tls.Certificate, error) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	user := &acmeUser{key: key}
	config := lego.NewConfig(user)
	config.CADirURL = cfg.DirectoryURL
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
	res, err := client.Certificate.Obtain(certificate.ObtainRequest{Domains: []string{"*." + cfg.Domain}, Bundle: true})
	if err != nil {
		return nil, err
	}
	combined := append(append([]byte(nil), res.Certificate...), res.PrivateKey...)
	pair, err := tls.X509KeyPair(combined, combined)
	if err != nil {
		return nil, err
	}
	if err := writeFile(path, combined); err != nil {
		return nil, err
	}
	slog.Info("Certificate obtained", "domain", cfg.Domain, "not_after", pair.Leaf.NotAfter)
	return &pair, nil
}

func writeFile(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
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
