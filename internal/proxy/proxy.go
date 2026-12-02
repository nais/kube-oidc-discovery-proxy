package proxy

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// Route maps a public host to its upstream apiserver host. Both are bare
// host[:port] values.
type Route struct {
	Host     string
	Upstream string
}

// allowedPaths are the only paths served.
var allowedPaths = []string{discoveryPath, jwksPath}

// NewHandlers returns the public handler and the internal handler (health,
// readiness, metrics), meant for separate listeners. It starts background
// refreshes for each route that stop when ctx is canceled.
func NewHandlers(ctx context.Context, routes []Route, transport http.RoundTripper, log *slog.Logger) (public, internal http.Handler, err error) {
	seen := make(map[string]struct{}, len(routes))
	for _, r := range routes {
		if _, dup := seen[r.Host]; dup {
			return nil, nil, fmt.Errorf("duplicate route host %q", r.Host)
		}
		seen[r.Host] = struct{}{}
	}

	reg, upstreamUp := newRegistry()

	caches := make(map[string]*routeCache, len(routes))
	for _, r := range routes {
		c := newRouteCache(r, transport, log.With("upstream", r.Upstream), upstreamUp)
		go c.monitor(ctx, allowedPaths, monitorInterval, retryInterval)
		caches[r.Host] = c
		log.With("host", r.Host, "upstream", r.Upstream).Info("registered route")
	}

	return publicHandler(caches, log), internalHandler(caches, reg), nil
}

func sanitizeForLog(s string) string {
	s = strings.ReplaceAll(s, "\n", "")
	s = strings.ReplaceAll(s, "\r", "")
	return s
}

func publicHandler(caches map[string]*routeCache, log *slog.Logger) http.Handler {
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
		// Serve from the cache only; client requests never reach the upstream.
		e := c.cached(r.URL.Path)
		if e == nil {
			log.With("host", sanitizeForLog(r.Host), "path", sanitizeForLog(r.URL.Path)).Debug("not cached yet")
			http.Error(w, "upstream unavailable", http.StatusServiceUnavailable)
			return
		}
		e.write(w)
	})
}

func internalHandler(caches map[string]*routeCache, reg *prometheus.Registry) http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc("GET /internal/healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		_, _ = fmt.Fprintln(w, "ok")
	})

	// Ready once every path of every route is cached.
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
