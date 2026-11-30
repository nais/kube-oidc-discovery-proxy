package main

import (
	"errors"
	"flag"
	"fmt"
	"net/url"
	"strings"
)

// route maps an inbound request host to the upstream apiserver host it should
// be proxied to. Each apiserver is exposed under its own predictable host so a
// consumer can store one issuer URL per environment.
type route struct {
	Host     string
	Upstream string
}

type Config struct {
	BindAddress         string
	InternalBindAddress string
	LogLevel            string
	Routes              []route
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
	flags.Var(targets{routes: &cfg.Routes}, "target", "host=upstream route, repeatable")
	if err := flags.Parse(args); err != nil {
		return Config{}, err
	}
	if len(cfg.Routes) == 0 {
		return Config{}, errors.New("at least one --target is required")
	}
	return cfg, nil
}

// targets is a flag.Value accepting repeated host=upstream pairs.
type targets struct {
	routes *[]route
}

func (t targets) String() string {
	if t.routes == nil {
		return ""
	}
	parts := make([]string, 0, len(*t.routes))
	for _, r := range *t.routes {
		parts = append(parts, r.Host+"="+r.Upstream)
	}
	return strings.Join(parts, ",")
}

func (t targets) Set(v string) error {
	host, upstream, ok := strings.Cut(v, "=")
	if !ok || !isHost(host) || !isHost(upstream) {
		return fmt.Errorf("target must be host=upstream with bare host[:port] values, got %q", v)
	}
	*t.routes = append(*t.routes, route{Host: host, Upstream: upstream})
	return nil
}

// isHost reports whether s is a bare host[:port] with no scheme, userinfo,
// path, query or fragment.
func isHost(s string) bool {
	u, err := url.Parse("https://" + s)
	return err == nil && u.Host == s && u.Hostname() != "" &&
		u.User == nil && u.Path == "" && u.RawQuery == "" && u.Fragment == ""
}
