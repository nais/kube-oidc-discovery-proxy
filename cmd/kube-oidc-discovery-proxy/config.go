package main

import (
	"errors"
	"flag"
	"fmt"
	"net/url"
	"strings"

	"github.com/nais/kube-oidc-discovery-proxy/internal/proxy"
)

type Config struct {
	BindAddress         string
	InternalBindAddress string
	LogLevel            string
	Routes              []proxy.Route
}

func DefaultConfig() Config {
	return Config{
		BindAddress:         ":8080",
		InternalBindAddress: ":8081",
		LogLevel:            "info",
	}
}

func parseFlags(args []string) (Config, error) {
	cfg := DefaultConfig()
	flags := flag.NewFlagSet("kube-oidc-discovery-proxy", flag.ContinueOnError)
	flags.StringVar(&cfg.BindAddress, "bind-address", cfg.BindAddress, "address to serve proxied documents on")
	flags.StringVar(&cfg.InternalBindAddress, "internal-bind-address", cfg.InternalBindAddress, "address to serve /internal/* (health, readiness, metrics) on")
	flags.StringVar(&cfg.LogLevel, "log-level", cfg.LogLevel, "which log level to output")
	flags.Func("target", "host=upstream route, repeatable", func(value string) error {
		host, upstream, ok := strings.Cut(value, "=")
		if !ok || !isHost(host) || !isHost(upstream) {
			return fmt.Errorf("target must be host=upstream with bare host[:port] values, got %q", value)
		}
		cfg.Routes = append(cfg.Routes, proxy.Route{Host: host, Upstream: upstream})
		return nil
	})
	if err := flags.Parse(args); err != nil {
		return Config{}, err
	}
	if len(cfg.Routes) == 0 {
		return Config{}, errors.New("at least one --target is required")
	}
	return cfg, nil
}

// isHost reports whether s is a bare host[:port] with no scheme, userinfo,
// path, query or fragment.
func isHost(s string) bool {
	u, err := url.Parse("https://" + s)
	return err == nil && u.Host == s && u.Hostname() != "" &&
		u.User == nil && u.Path == "" && u.RawQuery == "" && u.Fragment == ""
}
