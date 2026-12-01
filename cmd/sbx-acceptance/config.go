package main

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"
	"github.com/theia-vision-inc/sbx/spec"
)

// acceptanceFile is the acceptance config as written: the project's own probes, which only the project knows.
type acceptanceFile struct {
	Timeout string `toml:"timeout"`
	Pin     string `toml:"pin"`
	Deploy  struct {
		File string `toml:"file"`
		Port string `toml:"port"`
		Path string `toml:"path"`
	} `toml:"deploy"`
	Devices map[string]struct {
		Cert string `toml:"cert"`
		Key  string `toml:"key"`
		CA   string `toml:"ca"`
	} `toml:"devices"`
}

// acceptance is the loaded acceptance config, with each device port's TLS client settings.
type acceptance struct {
	timeout    time.Duration
	pin        string
	deployFile string
	deployPort string
	deployPath string
	devices    map[string]*tls.Config
}

// loadAcceptance reads file strictly and checks it against the spec, naming the field at fault; paths are relative to file.
func loadAcceptance(file string, sp *spec.Spec) (*acceptance, error) {
	raw, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	var doc acceptanceFile
	if err := toml.NewDecoder(bytes.NewReader(raw)).DisallowUnknownFields().Decode(&doc); err != nil {
		var strict *toml.StrictMissingError
		var decode *toml.DecodeError
		switch {
		case errors.As(err, &strict):
			var fields []string
			for _, e := range strict.Errors {
				fields = append(fields, strings.Join(e.Key(), "."))
			}
			return nil, fmt.Errorf("%s: %s is not an acceptance config field", file, strings.Join(fields, ", "))
		case errors.As(err, &decode):
			return nil, fmt.Errorf("%s: %s: %s", file, strings.Join(decode.Key(), "."), strings.TrimPrefix(decode.Error(), "toml: "))
		}
		return nil, fmt.Errorf("%s: %w", file, err)
	}
	fail := func(field, message string) error { return fmt.Errorf("%s: %s %s", file, field, message) }
	a := &acceptance{timeout: 10 * time.Minute, pin: doc.Pin, deployFile: doc.Deploy.File, deployPort: doc.Deploy.Port, deployPath: doc.Deploy.Path, devices: map[string]*tls.Config{}}
	if doc.Timeout != "" {
		if a.timeout, err = time.ParseDuration(doc.Timeout); err != nil || a.timeout <= 0 {
			return nil, fail("timeout", "is not a positive Go duration")
		}
	}
	if a.pin == "" {
		a.pin = sp.Name + "/acceptance"
	}
	switch {
	case a.deployFile == "" || filepath.IsAbs(a.deployFile) || !filepath.IsLocal(a.deployFile):
		return nil, fail("deploy.file", "names the file, relative to the project, that the run changes in a new commit")
	case sp.Ports[a.deployPort].Protocol != spec.ProtocolHTTPS:
		return nil, fail("deploy.port", "names the spec's https port that serves deploy.file")
	case !strings.HasPrefix(a.deployPath, "/"):
		return nil, fail("deploy.path", "is the URL path, starting with /, at which deploy.port serves deploy.file")
	}
	dir := filepath.Dir(file)
	path := func(p string) string {
		if filepath.IsAbs(p) {
			return p
		}
		return filepath.Join(dir, p)
	}
	for _, port := range slices.Sorted(maps.Keys(doc.Devices)) {
		d := doc.Devices[port]
		field := "devices." + port
		if sp.Ports[port].Protocol != spec.ProtocolTLS {
			return nil, fail(field, "is not one of the spec's tls ports")
		}
		cfg := &tls.Config{}
		switch {
		case d.Cert != "" && d.Key != "":
			pair, err := tls.LoadX509KeyPair(path(d.Cert), path(d.Key))
			if err != nil {
				return nil, fail(field, err.Error())
			}
			cfg.Certificates = []tls.Certificate{pair}
		case d.Cert != "" || d.Key != "":
			return nil, fail(field, "sets cert and key together")
		}
		if d.CA != "" {
			pem, err := os.ReadFile(path(d.CA))
			if err != nil {
				return nil, fail(field+".ca", err.Error())
			}
			cfg.RootCAs = x509.NewCertPool()
			if !cfg.RootCAs.AppendCertsFromPEM(pem) {
				return nil, fail(field+".ca", "holds no PEM certificate")
			}
		}
		a.devices[port] = cfg
	}
	return a, nil
}
