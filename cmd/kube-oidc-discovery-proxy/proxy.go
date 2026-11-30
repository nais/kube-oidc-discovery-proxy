package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"slices"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// allowedPaths are the only request paths the proxy serves. They expose the
// OIDC discovery document and JWKS of an upstream Kubernetes apiserver so a
// consumer can validate projected service account tokens minted by that cluster.
var allowedPaths = []string{discoveryPath, jwksPath}

// newHandlers returns the public handler serving the cached upstream
// documents and the internal handler serving health, readiness and metrics.
// They are meant for separate listeners so only the public one is exposed.
func newHandlers(ctx context.Context, routes []route, transport http.RoundTripper, log *slog.Logger) (public, internal http.Handler, err error) {
	// Validate for duplicate hosts before doing any work.
	seen := make(map[string]struct{}, len(routes))
	for _, r := range routes {
		if _, dup := seen[r.Host]; dup {
			return nil, nil, fmt.Errorf("duplicate route host %q", r.Host)
		}
		seen[r.Host] = struct{}{}
	}

	reg, upstreamUp := newRegistry()

	caches := make(map[string]*upstreamCache, len(routes))
	for _, r := range routes {
		// Pre-initialize gauge labels so they appear in /internal/metrics before the first poll.
		for _, path := range allowedPaths {
			upstreamUp.WithLabelValues(r.Upstream, path).Set(0)
		}
		c := newUpstreamCache(r, transport, log.With("upstream", r.Upstream), upstreamUp)
		go c.monitor(ctx, allowedPaths, monitorInterval)
		caches[r.Host] = c
		log.With("host", r.Host, "upstream", r.Upstream).Info("registered route")
	}

	return publicHandler(caches, log), internalHandler(caches, reg), nil
}

func publicHandler(caches map[string]*upstreamCache, log *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !slices.Contains(allowedPaths, r.URL.Path) {
			http.NotFound(w, r)
			return
		}
		c, ok := caches[r.Host]
		if !ok {
			http.Error(w, "unknown host", http.StatusNotFound)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		// Responses are always served from the cache, which is filled by
		// requests the proxy builds itself. Nothing from the client request
		// besides the (allowlisted) host and path reaches the upstream.
		e, err := c.get(r.URL.Path)
		if err != nil {
			log.With("host", r.Host, "path", r.URL.Path, "err", err).Debug("upstream unavailable")
			http.Error(w, "upstream unavailable", http.StatusBadGateway)
			return
		}
		e.write(w)
	})
}

func internalHandler(caches map[string]*upstreamCache, reg *prometheus.Registry) http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /internal/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = fmt.Fprintln(w, "ok")
	})

	// Ready once every route has every path cached, so a pod never receives
	// traffic it can only answer by fetching from the upstream.
	mux.HandleFunc("GET /internal/readyz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		for _, c := range caches {
			for _, path := range allowedPaths {
				if c.cached(path) == nil {
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = fmt.Fprintf(w, "%s%s not cached\n", c.upstream, path)
					return
				}
			}
		}
		_, _ = fmt.Fprintln(w, "ok")
	})

	mux.Handle("GET /internal/metrics", promhttp.HandlerFor(reg, promhttp.HandlerOpts{}))
	return mux
}

func newLogger(level string) *slog.Logger {
	lvl := new(slog.LevelVar)
	switch level {
	case "debug":
		lvl.Set(slog.LevelDebug)
	case "warn", "warning":
		lvl.Set(slog.LevelWarn)
	case "error":
		lvl.Set(slog.LevelError)
	default:
		lvl.Set(slog.LevelInfo)
	}
	return slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: lvl}))
}
