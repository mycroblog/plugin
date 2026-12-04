package main

import (
	"context"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"

	billingv1 "github.com/mycroblog/plugin/gen/my/plugin/billing/v1"
	"github.com/mycroblog/plugin/gen/my/plugin/billing/v1/billingv1connect"
	"github.com/mycroblog/plugin/internal/server"
)

func writeFile(t *testing.T, dir, name, content string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func upstreamHandler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle(billingv1connect.NewBillingServiceHandler(&fakeUpstream{answer: answers(billingv1.Outcome_OUTCOME_OK, 1, line("", "Compute"))}))
	return mux
}

func fetchOnce(t *testing.T, u Upstream) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	res, err := u.Client.Fetch(ctx, connect.NewRequest(&billingv1.FetchRequest{Months: []string{"2026-11"}, MaxRequests: 1}))
	if err != nil {
		t.Fatal(err)
	}
	if res.Msg.GetOutcome() != billingv1.Outcome_OUTCOME_OK {
		t.Fatalf("outcome %s", res.Msg.GetOutcome())
	}
}

// TestDialUnix reaches a plugin served as the plugins of this repository are, with a token, over each protocol.
func TestDialUnix(t *testing.T) {
	// A Unix socket's path is short: t.TempDir may be too long.
	dir, err := os.MkdirTemp("", "mux")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "p.sock")
	tokenFile := writeFile(t, dir, "token", "secret\n")

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- server.Run(ctx, server.Config{Address: "unix://" + sock, TokenFile: tokenFile, ShutdownTimeout: time.Second}, upstreamHandler())
	}()
	t.Cleanup(func() { cancel(); <-done })
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(sock); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("no socket")
		}
	}

	for _, protocol := range []string{"", "connect", "json", "grpc"} {
		t.Run("protocol "+protocol, func(t *testing.T) {
			u, err := Dial(UpstreamConfig{Provider: "A", Address: "unix://" + sock, Protocol: protocol, TokenFile: tokenFile})
			if err != nil {
				t.Fatal(err)
			}
			fetchOnce(t, u)
		})
	}
	t.Run("without the token", func(t *testing.T) {
		u, err := Dial(UpstreamConfig{Provider: "A", Address: "unix://" + sock})
		if err != nil {
			t.Fatal(err)
		}
		_, err = u.Client.Fetch(context.Background(), connect.NewRequest(&billingv1.FetchRequest{Months: []string{"2026-11"}, MaxRequests: 1}))
		if connect.CodeOf(err) != connect.CodeUnauthenticated {
			t.Fatalf("error %v, want unauthenticated", err)
		}
	})
}

func TestDialHTTPS(t *testing.T) {
	srv := httptest.NewUnstartedServer(upstreamHandler())
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	ca := writeFile(t, t.TempDir(), "ca.pem", string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})))

	for _, protocol := range []string{"connect", "grpc"} {
		t.Run(protocol, func(t *testing.T) {
			u, err := Dial(UpstreamConfig{Provider: "A", Address: srv.URL, Protocol: protocol, CAFile: ca})
			if err != nil {
				t.Fatal(err)
			}
			fetchOnce(t, u)
		})
	}
	t.Run("an unknown CA", func(t *testing.T) {
		u, err := Dial(UpstreamConfig{Provider: "A", Address: srv.URL})
		if err != nil {
			t.Fatal(err)
		}
		_, err = u.Client.Fetch(context.Background(), connect.NewRequest(&billingv1.FetchRequest{Months: []string{"2026-11"}, MaxRequests: 1}))
		if err == nil || !strings.Contains(err.Error(), "certificate") {
			t.Fatalf("error %v, want one of the certificate", err)
		}
	})
}

func TestLoadConfig(t *testing.T) {
	dir := t.TempDir()
	ok := `{"upstreams": [
		{"provider": " Hetzner ", "address": "unix:///run/my/hetzner.sock", "token_file": "/run/secrets/t"},
		{"provider": "Neon", "address": "https://neon.example:8443", "protocol": "grpc", "ca_file": "/ca.pem"},
		{"provider": "Fly.io", "address": "http://fly:8080", "protocol": "json"}
	]}`
	c, err := LoadConfig(writeFile(t, dir, "ok.json", ok))
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Upstreams) != 3 || c.Upstreams[0].Provider != "Hetzner" {
		t.Fatalf("%+v", c)
	}

	for name, content := range map[string]string{
		"no upstreams":     `{"upstreams": []}`,
		"unknown field":    `{"upstreams": [{"provider": "A", "address": "http://a:1", "tokn_file": "x"}]}`,
		"no provider":      `{"upstreams": [{"address": "http://a:1"}]}`,
		"long provider":    `{"upstreams": [{"provider": "` + strings.Repeat("a", 101) + `", "address": "http://a:1"}]}`,
		"provider newline": `{"upstreams": [{"provider": "A\nB", "address": "http://a:1"}]}`,
		"scheme":           `{"upstreams": [{"provider": "A", "address": "tcp://a:1"}]}`,
		"no host":          `{"upstreams": [{"provider": "A", "address": "http://"}]}`,
		"protocol":         `{"upstreams": [{"provider": "A", "address": "http://a:1", "protocol": "grpc-web"}]}`,
		"token over http":  `{"upstreams": [{"provider": "A", "address": "http://a:1", "token_file": "/t"}]}`,
		"CA without TLS":   `{"upstreams": [{"provider": "A", "address": "unix:///a.sock", "ca_file": "/ca"}]}`,
		"cert without key": `{"upstreams": [{"provider": "A", "address": "https://a:1", "cert_file": "/c"}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := LoadConfig(writeFile(t, dir, "bad.json", content)); err == nil {
				t.Fatal("no error")
			}
		})
	}
}
