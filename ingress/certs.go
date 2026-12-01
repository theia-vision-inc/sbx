package ingress

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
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

// ACMECerts serves a wildcard for *.<Domain> obtained by DNS-01 through Route 53 and cached in Dir, obtained again at start once two thirds of its life has passed.
func ACMECerts(cfg ACMEConfig) (CertSource, error) {
	path := filepath.Join(cfg.Dir, "wildcard.pem")
	cached, cacheErr := tls.LoadX509KeyPair(path, path)
	if cacheErr == nil && time.Since(cached.Leaf.NotBefore) < cached.Leaf.NotAfter.Sub(cached.Leaf.NotBefore)*2/3 {
		return staticCert{cert: &cached}, nil
	}
	pair, err := obtain(cfg, path)
	if err == nil {
		return staticCert{cert: pair}, nil
	}
	code := ""
	if problem := (*acme.ProblemDetails)(nil); errors.As(err, &problem) {
		code = problem.Type
	}
	err = &CertError{Source: "acme *." + cfg.Domain, Code: code, Err: err}
	if cacheErr == nil && time.Now().Before(cached.Leaf.NotAfter) {
		slog.Warn("Certificate renewal failed, serving the cached one", "domain", cfg.Domain, "not_after", cached.Leaf.NotAfter, "error", err)
		return staticCert{cert: &cached}, nil
	}
	return nil, err
}

func obtain(cfg ACMEConfig, path string) (*tls.Certificate, error) {
	if err := os.MkdirAll(cfg.Dir, 0o700); err != nil {
		return nil, err
	}
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	user := &acmeUser{key: key}
	config := lego.NewConfig(user)
	if cfg.DirectoryURL != "" {
		config.CADirURL = cfg.DirectoryURL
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
