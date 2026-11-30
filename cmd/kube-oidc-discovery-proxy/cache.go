package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"golang.org/x/sync/singleflight"
)

const (
	// maxBodyBytes caps a cached response. Discovery documents and JWKS are tiny.
	maxBodyBytes = 1 << 20 // 1 MiB
	// fetchTimeout bounds a single upstream request.
	fetchTimeout = 10 * time.Second
	// monitorInterval is the cadence at which the background monitor refreshes
	// cached upstream responses.
	monitorInterval = time.Minute
	// failureBackoff is how long a failed fetch for an uncached path is
	// remembered. Client requests in that window get an immediate error instead
	// of reaching the upstream, so internet traffic cannot hammer an unhealthy
	// apiserver.
	failureBackoff = 5 * time.Second
)

var errRecentFailure = errors.New("upstream fetch failed recently")

// passthroughHeaders are the only upstream response headers served to
// clients. Everything else (audit IDs, flow-control UIDs, ...) is internal to
// the apiserver and must not leak.
var passthroughHeaders = []string{"Content-Type", "Cache-Control"}

// cachedResponse is an immutable, fully buffered snapshot of a successful
// upstream response.
type cachedResponse struct {
	header http.Header
	body   []byte
}

// write serves the snapshot. For HEAD requests net/http discards the body.
func (e *cachedResponse) write(w http.ResponseWriter) {
	h := w.Header()
	for k, v := range e.header {
		h[k] = slices.Clone(v)
	}
	h.Set("Content-Length", strconv.Itoa(len(e.body)))
	h.Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(e.body) // #nosec G705 -- validated JSON from a fixed, configured upstream, served with nosniff
}

// upstreamCache holds the last successful response for each path of one
// upstream apiserver. Upstream requests are always built by the proxy itself,
// never derived from a client request, so clients cannot influence what gets
// fetched or cached. singleflight collapses concurrent fetches of the same path.
type upstreamCache struct {
	upstream   string
	publicHost string
	transport  http.RoundTripper
	log        *slog.Logger
	upstreamUp *prometheus.GaugeVec
	backoff    time.Duration

	sf       singleflight.Group
	mu       sync.RWMutex
	entries  map[string]*cachedResponse
	failedAt map[string]time.Time
}

func newUpstreamCache(r route, transport http.RoundTripper, log *slog.Logger, upstreamUp *prometheus.GaugeVec) *upstreamCache {
	return &upstreamCache{
		upstream:   r.Upstream,
		publicHost: r.Host,
		transport:  transport,
		log:        log,
		upstreamUp: upstreamUp,
		backoff:    failureBackoff,
		entries:    make(map[string]*cachedResponse),
		failedAt:   make(map[string]time.Time),
	}
}

// get returns the cached response for path, fetching it from upstream if
// nothing is cached yet and no fetch failed recently. The fetch is detached
// from any client request so a cancelled client cannot abort a fetch shared
// via singleflight.
func (c *upstreamCache) get(path string) (*cachedResponse, error) {
	c.mu.RLock()
	e, failedAt := c.entries[path], c.failedAt[path]
	c.mu.RUnlock()
	if e != nil {
		return e, nil
	}
	if time.Since(failedAt) < c.backoff {
		return nil, errRecentFailure
	}
	return c.refresh(context.Background(), path)
}

// refresh fetches path from upstream and caches the result on success. On
// failure the previous entry, if any, is kept and returned so token validation
// keeps working through upstream outages.
func (c *upstreamCache) refresh(ctx context.Context, path string) (*cachedResponse, error) {
	v, err, _ := c.sf.Do(path, func() (any, error) {
		e, err := c.fetch(ctx, path)
		if err != nil {
			c.upstreamUp.WithLabelValues(c.upstream, path).Set(0)
			if stale := c.cached(path); stale != nil {
				safePath := strings.ReplaceAll(path, "\n", "")
				safePath = strings.ReplaceAll(safePath, "\r", "")
				c.log.With("path", safePath, "err", err).Warn("upstream fetch failed, keeping cached response")
				return stale, nil
			}
			c.mu.Lock()
			c.failedAt[path] = time.Now()
			c.mu.Unlock()
			return nil, err
		}
		c.upstreamUp.WithLabelValues(c.upstream, path).Set(1)
		c.mu.Lock()
		c.entries[path] = e
		delete(c.failedAt, path)
		c.mu.Unlock()
		return e, nil
	})
	if err != nil {
		return nil, err
	}
	return v.(*cachedResponse), nil
}

// fetch performs a canonical GET for path against the upstream and buffers the
// response.
func (c *upstreamCache) fetch(ctx context.Context, path string) (*cachedResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()

	u := url.URL{Scheme: "https", Host: c.upstream, Path: path}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")

	resp, err := c.transport.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected upstream status %d", resp.StatusCode)
	}

	// Read one byte past the limit so an oversized body is rejected rather
	// than silently truncated.
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBodyBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxBodyBytes {
		return nil, fmt.Errorf("upstream body exceeds %d bytes", maxBodyBytes)
	}
	body, err = prepareDocument(path, body, c.publicHost)
	if err != nil {
		return nil, err
	}

	header := make(http.Header, len(passthroughHeaders))
	for _, k := range passthroughHeaders {
		if v := resp.Header.Values(k); len(v) > 0 {
			header[k] = slices.Clone(v)
		}
	}

	return &cachedResponse{header: header, body: body}, nil
}

func (c *upstreamCache) cached(path string) *cachedResponse {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.entries[path]
}

// monitor refreshes every path immediately and then every interval, keeping
// the cache and the upstream_up gauge current without client traffic. It
// returns when ctx is cancelled.
func (c *upstreamCache) monitor(ctx context.Context, paths []string, interval time.Duration) {
	poll := func() {
		for _, path := range paths {
			if ctx.Err() != nil {
				return
			}
			if _, err := c.refresh(ctx, path); err != nil {
				c.log.With("path", path, "err", err).Debug("monitor refresh failed")
			}
		}
	}

	poll()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			poll()
		}
	}
}
