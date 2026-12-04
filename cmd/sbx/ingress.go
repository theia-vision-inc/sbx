package main

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"net"
	"slices"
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
	names, resolvers, err := routing(ctx, c, sp, name, p)
	if err != nil {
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
		certs, err = ingress.ACMECerts(ingress.ACMEConfig{Domain: c.Domain, Dir: c.Ingress.ACMEDir})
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
	s.log.Info("Ingress serving", "providers", names, "domain", c.Domain, "front", front.Addr().String(), "passthrough_ports", len(passthrough), "idle", idle)
	return ingress.Run(ctx, ingress.Config{
		Certs:   certs,
		Resolve: resolveAcross(s.log, names, resolvers),
		Idle:    idle,
	}, front, passthrough)
}

// resolveAcross asks each provider in turn; a name none of them has is no route, and a lookup that failed is the first failure.
func resolveAcross(log *slog.Logger, names []string, resolvers []func(context.Context, string, int) (provider.Route, error)) func(context.Context, string, int) (ingress.Route, error) {
	return func(ctx context.Context, host string, port int) (ingress.Route, error) {
		var failure error
		for i, resolve := range resolvers {
			route, err := resolve(ctx, host, port)
			var missing *provider.NotFoundError
			switch {
			case err == nil:
				return ingress.Route(route), nil
			case errors.As(err, &missing):
				log.Debug("A provider does not route the name", "provider", names[i], "host", host, "port", port, "error", err)
			case failure == nil:
				failure = err
			}
		}
		return ingress.Route{}, failure
	}
}

// routing resolves through the chosen provider, then every other provider the config has a table for, in name order.
func routing(ctx context.Context, c *config, sp *spec.Spec, name string, p provider.Provider) ([]string, []func(context.Context, string, int) (provider.Route, error), error) {
	names, resolvers := []string{name}, []func(context.Context, string, int) (provider.Route, error){provider.Resolver(p, sp, c.Domain)}
	for _, other := range slices.Sorted(maps.Keys(c.Providers)) {
		if other == name {
			continue
		}
		op, err := providers[other](ctx, c, other)
		if err != nil {
			return nil, nil, err
		}
		names, resolvers = append(names, other), append(resolvers, provider.Resolver(op, sp, c.Domain))
	}
	return names, resolvers, nil
}
