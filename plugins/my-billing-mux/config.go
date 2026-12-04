package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
	"unicode"
	"unicode/utf8"
)

// maxProvider is the longest provider name the server takes, in characters.
const maxProvider = 100

// Config is what -config-file holds.
type Config struct {
	// Upstreams are the billing plugins whose lines the plugin returns, in the order it calls them when max_requests
	// caps the requests.
	Upstreams []UpstreamConfig `json:"upstreams"`
}

// UpstreamConfig is a billing plugin and how to reach it.
type UpstreamConfig struct {
	// Provider names the provider of the plugin's lines that name none, so that the lines of two plugins stay apart.
	Provider string `json:"provider"`
	// Address is unix:///path/to.sock, http://host:port, or https://host:port.
	Address string `json:"address"`
	// Protocol is connect (Connect with protobuf, the default), json (Connect with JSON), or grpc.
	Protocol string `json:"protocol,omitempty"`
	// TokenFile holds the bearer token the plugin wants, sent over unix:// and https:// only.
	TokenFile string `json:"token_file,omitempty"`
	// CAFile is the CA of the plugin's certificate over https://; empty means the system's.
	CAFile string `json:"ca_file,omitempty"`
	// CertFile and KeyFile are the client certificate for a plugin that requires mutual TLS.
	CertFile string `json:"cert_file,omitempty"`
	KeyFile  string `json:"key_file,omitempty"`
}

// LoadConfig reads and checks the JSON file at path.
func LoadConfig(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var c Config
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if err := c.check(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return &c, nil
}

func (c *Config) check() error {
	if len(c.Upstreams) == 0 {
		return errors.New("no upstreams")
	}
	for i := range c.Upstreams {
		u := &c.Upstreams[i]
		if err := u.check(); err != nil {
			return fmt.Errorf("upstreams[%d]: %w", i, err)
		}
	}
	return nil
}

func (u *UpstreamConfig) check() error {
	u.Provider = strings.TrimSpace(u.Provider)
	if err := checkProvider(u.Provider); err != nil {
		return fmt.Errorf("provider: %w", err)
	}
	addr, err := url.Parse(u.Address)
	if err != nil {
		return fmt.Errorf("address: %w", err)
	}
	switch addr.Scheme {
	case "unix":
		if addr.Path == "" {
			return fmt.Errorf("address %q has no path", u.Address)
		}
	case "http", "https":
		if addr.Host == "" {
			return fmt.Errorf("address %q has no host", u.Address)
		}
	default:
		return fmt.Errorf("address %q is not unix://, http://, or https://", u.Address)
	}
	switch u.Protocol {
	case "", "connect", "json", "grpc":
	default:
		return fmt.Errorf("protocol %q is not connect, json, or grpc", u.Protocol)
	}
	if u.TokenFile != "" && addr.Scheme == "http" {
		return errors.New("token_file over http://: the token is sent over unix:// and https:// only")
	}
	if addr.Scheme != "https" && (u.CAFile != "" || u.CertFile != "" || u.KeyFile != "") {
		return errors.New("ca_file, cert_file, and key_file are for https:// only")
	}
	if (u.CertFile == "") != (u.KeyFile == "") {
		return errors.New("cert_file and key_file go together")
	}
	return nil
}

// checkProvider checks a provider name as the server does: at most maxProvider characters of UTF-8, without control
// characters.
func checkProvider(p string) error {
	switch {
	case p == "":
		return errors.New("empty")
	case !utf8.ValidString(p):
		return errors.New("not UTF-8")
	case utf8.RuneCountInString(p) > maxProvider:
		return fmt.Errorf("longer than %d characters", maxProvider)
	case strings.ContainsFunc(p, unicode.IsControl):
		return errors.New("has a control character")
	}
	return nil
}
