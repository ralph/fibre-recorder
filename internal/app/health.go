package app

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http"
	"time"
)

// Healthcheck asks the server that runs with the same settings whether it
// answers. It's for the container's health check, which therefore needs no
// change when the port does (decision 21).
func Healthcheck(ctx context.Context, o Options) error {
	cfg, err := LoadConfig(o)
	if err != nil {
		return err
	}
	scheme := "http"
	if cfg.TLS.CertFile != "" {
		scheme = "https"
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, scheme+"://fibre-recorder/healthz", nil)
	if err != nil {
		return err
	}
	client := &http.Client{Transport: &http.Transport{
		DisableKeepAlives: true,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			// Without a host, or with 0.0.0.0 or ::, that's this computer.
			return new(net.Dialer).DialContext(ctx, network, cfg.Listen)
		},
		// The certificate is for the server's public name, and this is it.
		TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
	}}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	// Behind a proxy the server refuses everybody else, also this computer
	// if it listens on another address than loopback. But it answers.
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusForbidden {
		return fmt.Errorf("the server on %s answers %s", cfg.Listen, resp.Status)
	}
	return nil
}
