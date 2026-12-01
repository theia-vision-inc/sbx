package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"
)

// settle is how long a device connection stays open after the handshake, so a guest that refuses the client certificate says so.
const settle = 500 * time.Millisecond

// fetch GETs target verified against roots (nil: the system trust store) and returns its body; any status answers, and no connection stays open.
func (d *driver) fetch(ctx context.Context, target string) (string, error) {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = &tls.Config{RootCAs: d.roots}
	transport.DisableKeepAlives = true
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return "", err
	}
	resp, err := (&http.Client{Transport: transport}).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return string(body), err
}

// handshake completes TLS to the tls URL target with port's device credentials, then waits settle for the guest to refuse them.
func (d *driver) handshake(ctx context.Context, port, target string) error {
	u, err := url.Parse(target)
	if err != nil {
		return err
	}
	cfg := &tls.Config{}
	if device, ok := d.cfg.devices[port]; ok {
		cfg = device.Clone()
	}
	if cfg.RootCAs == nil {
		cfg.RootCAs = d.roots
	}
	cfg.ServerName = u.Hostname()
	conn, err := (&tls.Dialer{Config: cfg}).DialContext(ctx, "tcp", u.Host)
	if err != nil {
		return err
	}
	defer conn.Close()
	if err := conn.SetReadDeadline(time.Now().Add(settle)); err != nil {
		return err
	}
	_, err = conn.Read(make([]byte, 1))
	var timeout net.Error
	if err == nil || errors.As(err, &timeout) && timeout.Timeout() {
		return nil
	}
	return fmt.Errorf("the guest ended the connection after the handshake: %w", err)
}
