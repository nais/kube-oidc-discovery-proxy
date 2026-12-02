package main

import (
	"testing"

	"github.com/nais/kube-oidc-discovery-proxy/internal/proxy"
)

func TestParseFlagsDefaults(t *testing.T) {
	cfg, err := parseFlags([]string{"--target", "one.proxy.test=one.example.com"})
	if err != nil {
		t.Fatalf("parse flags: %v", err)
	}
	if cfg.BindAddress != ":8080" || cfg.InternalBindAddress != ":8081" || cfg.LogLevel != "info" || len(cfg.Routes) != 1 {
		t.Fatalf("unexpected defaults: %#v", cfg)
	}
}

func TestParseFlagsRequiresTarget(t *testing.T) {
	if _, err := parseFlags(nil); err == nil {
		t.Fatal("expected error without --target")
	}
}

func TestParseFlags(t *testing.T) {
	cfg, err := parseFlags([]string{
		"--bind-address", ":9090",
		"--internal-bind-address", ":9091",
		"--log-level", "debug",
		"--target", "one.proxy.test=one.example.com",
		"--target", "two.proxy.test=two.example.com",
	})
	if err != nil {
		t.Fatalf("parse flags: %v", err)
	}

	if cfg.BindAddress != ":9090" || cfg.InternalBindAddress != ":9091" || cfg.LogLevel != "debug" {
		t.Fatalf("unexpected config: %#v", cfg)
	}
	wantRoutes := []proxy.Route{
		{Host: "one.proxy.test", Upstream: "one.example.com"},
		{Host: "two.proxy.test", Upstream: "two.example.com"},
	}
	if len(cfg.Routes) != len(wantRoutes) {
		t.Fatalf("got %d routes, want %d", len(cfg.Routes), len(wantRoutes))
	}
	for i := range wantRoutes {
		if cfg.Routes[i] != wantRoutes[i] {
			t.Errorf("route %d: got %#v, want %#v", i, cfg.Routes[i], wantRoutes[i])
		}
	}
}

func TestParseFlagsRejectsInvalidTarget(t *testing.T) {
	for _, target := range []string{
		"invalid",
		"=upstream.example.com",
		"proxy.test=",
		"proxy.test=https://upstream.example.com",
		"proxy.test=upstream.example.com/path",
		"proxy.test=upstream.example.com?x=1",
		"proxy.test=user@upstream.example.com",
		"proxy.test=:443",
		"proxy.test/x=upstream.example.com",
	} {
		if _, err := parseFlags([]string{"--target", target}); err == nil {
			t.Errorf("%q: expected invalid target error", target)
		}
	}
}

func TestParseFlagsAcceptsUpstreamPort(t *testing.T) {
	cfg, err := parseFlags([]string{"--target", "proxy.test=upstream.example.com:6443"})
	if err != nil {
		t.Fatalf("parse flags: %v", err)
	}
	if cfg.Routes[0].Upstream != "upstream.example.com:6443" {
		t.Errorf("unexpected route %#v", cfg.Routes[0])
	}
}
