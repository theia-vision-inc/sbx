package main

import (
	"context"
	"net"
	"strconv"
	"time"

	"github.com/theia-vision-inc/sbx/ingress"
	"github.com/theia-vision-inc/sbx/provider"
	"github.com/theia-vision-inc/sbx/spec"
)

const (
	defaultListen = ":443"
	defaultIdle   = 15 * time.Minute
)

func ingressCommand(ctx context.Context, s *session, args []string) error {
	s.flagSet()
	if _, err := s.parse(args, 0, 0); err != nil {
		return err
	}
	sp, _, err := s.spec()
	if err != nil {
		return err
	}
	c, name, p, err := s.load(ctx)
	if err != nil {
		return err
	}
	if err := c.need("domain", c.Domain, "names the public domain sandboxes are named under"); err != nil {
		return err
	}
	idle := defaultIdle
	if c.Ingress.Idle != "" {
		if idle, err = time.ParseDuration(c.Ingress.Idle); err != nil || idle < 0 {
			return &configError{File: c.file, Problems: []problem{{Field: "ingress.idle", Message: "must be a non-negative duration such as 15m"}}, Err: err}
		}
	}
	var certs ingress.CertSource
	switch {
	case c.Ingress.Cert != "":
		key := c.Ingress.Key
		if key == "" {
			key = c.Ingress.Cert
		}
		certs, err = ingress.FileCerts(c.Ingress.Cert, key)
	case c.Ingress.ACMEDir != "":
		certs, err = ingress.ACMECerts(ingress.ACMEConfig{Domain: c.Domain, Dir: c.Ingress.ACMEDir, DirectoryURL: c.Ingress.ACMEDirectory})
	default:
		err = c.need("ingress.cert", "", "names the wildcard certificate's PEM file; or set ingress.acme_dir to obtain one by ACME")
	}
	if err != nil {
		return err
	}
	listen := c.Ingress.Listen
	if listen == "" {
		listen = defaultListen
	}
	host, _, err := net.SplitHostPort(listen)
	if err != nil {
		return &configError{File: c.file, Problems: []problem{{Field: "ingress.listen", Message: "must be a host:port address such as :443"}}, Err: err}
	}
	front, err := net.Listen("tcp", listen)
	if err != nil {
		return err
	}
	passthrough := map[int]net.Listener{}
	for _, port := range sp.Ports {
		if _, ok := passthrough[port.Public]; port.Protocol != spec.ProtocolTLS || ok {
			continue
		}
		l, err := net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(port.Public)))
		if err != nil {
			front.Close()
			for _, open := range passthrough {
				open.Close()
			}
			return err
		}
		passthrough[port.Public] = l
	}
	resolve := provider.Resolver(p, sp, c.Domain)
	s.log.Info("Ingress serving", "provider", name, "domain", c.Domain, "front", front.Addr().String(), "passthrough_ports", len(passthrough), "idle", idle)
	return ingress.Run(ctx, ingress.Config{
		Certs: certs,
		Resolve: func(ctx context.Context, host string, port int) (ingress.Route, error) {
			route, err := resolve(ctx, host, port)
			return ingress.Route(route), err
		},
		Idle: idle,
	}, front, passthrough)
}
