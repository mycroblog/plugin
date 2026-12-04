package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"connectrpc.com/connect"

	"github.com/mycroblog/plugin/gen/my/plugin/billing/v1/billingv1connect"
)

// Upstream is a billing plugin whose lines the plugin returns.
type Upstream struct {
	// Provider names the provider of the upstream's lines that name none.
	Provider string
	// Address is where the upstream listens, for the logs.
	Address string
	Client  billingv1connect.BillingServiceClient
}

// Dial makes the client of an upstream from its configuration. It reads the files the configuration names; it makes no
// connection.
func Dial(c UpstreamConfig) (Upstream, error) {
	addr, err := url.Parse(c.Address)
	if err != nil {
		return Upstream{}, err
	}
	grpc := c.Protocol == "grpc"
	t := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		MaxIdleConns:          10,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
		Protocols:             new(http.Protocols),
	}
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	t.DialContext = dialer.DialContext
	base := c.Address
	switch addr.Scheme {
	case "unix":
		path := addr.Path
		t.Proxy = nil
		t.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", path)
		}
		base = "http://localhost"
		fallthrough
	case "http":
		// gRPC needs HTTP/2, which needs prior knowledge without TLS.
		t.Protocols.SetUnencryptedHTTP2(grpc)
		t.Protocols.SetHTTP1(!grpc)
	case "https":
		t.TLSClientConfig, err = clientTLS(c)
		if err != nil {
			return Upstream{}, err
		}
		t.Protocols.SetHTTP2(true)
		t.Protocols.SetHTTP1(!grpc)
	}

	var rt http.RoundTripper = t
	if c.TokenFile != "" {
		b, err := os.ReadFile(c.TokenFile)
		if err != nil {
			return Upstream{}, fmt.Errorf("token: %w", err)
		}
		token := strings.TrimSpace(string(b))
		if token == "" {
			return Upstream{}, fmt.Errorf("token: %s is empty", c.TokenFile)
		}
		rt = bearer{"Bearer " + token, t}
	}

	var opts []connect.ClientOption
	switch c.Protocol {
	case "grpc":
		opts = append(opts, connect.WithGRPC())
	case "json":
		opts = append(opts, connect.WithProtoJSON())
	}
	return Upstream{
		Provider: c.Provider,
		Address:  c.Address,
		Client:   billingv1connect.NewBillingServiceClient(&http.Client{Transport: rt}, base, opts...),
	}, nil
}

func clientTLS(c UpstreamConfig) (*tls.Config, error) {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if c.CAFile != "" {
		pem, err := os.ReadFile(c.CAFile)
		if err != nil {
			return nil, fmt.Errorf("ca_file: %w", err)
		}
		cfg.RootCAs = x509.NewCertPool()
		if !cfg.RootCAs.AppendCertsFromPEM(pem) {
			return nil, errors.New("ca_file: no certificate in PEM")
		}
	}
	if c.CertFile != "" {
		cert, err := tls.LoadX509KeyPair(c.CertFile, c.KeyFile)
		if err != nil {
			return nil, fmt.Errorf("cert_file, key_file: %w", err)
		}
		cfg.Certificates = []tls.Certificate{cert}
	}
	return cfg, nil
}

// bearer adds the token to every request.
type bearer struct {
	authorization string
	next          http.RoundTripper
}

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", b.authorization)
	return b.next.RoundTrip(r)
}
