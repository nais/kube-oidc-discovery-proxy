package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

const (
	maxBodyBytes    = 1 << 20 // 1 MiB
	fetchTimeout    = 10 * time.Second
	monitorInterval = time.Minute
	// retryInterval applies while any path is uncached, so pods become ready
	// soon after the upstream recovers.
	retryInterval = 5 * time.Second
)

// passthroughHeaders are the only upstream headers served. The rest (audit
// IDs, ...) are internal to the apiserver.
var passthroughHeaders = []string{"Content-Type", "Cache-Control"}

// cachedResponse is an immutable snapshot of a successful upstream response.
type cachedResponse struct {
	header http.Header
	body   []byte
}

// write serves the snapshot. net/http drops the body for HEAD.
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

// upstreamCache holds the last good response per path for one upstream. Only
// the monitor fetches; clients only read.
type upstreamCache struct {
	upstream   string
	publicHost string
	transport  http.RoundTripper
	log        *slog.Logger
	upstreamUp *prometheus.GaugeVec

	mu      sync.RWMutex
	entries map[string]*cachedResponse
}

func newUpstreamCache(r route, transport http.RoundTripper, log *slog.Logger, upstreamUp *prometheus.GaugeVec) *upstreamCache {
	// Export the gauge before the first refresh.
	for _, path := range allowedPaths {
		upstreamUp.WithLabelValues(r.Upstream, path).Set(0)
	}
	return &upstreamCache{
		upstream:   r.Upstream,
		publicHost: r.Host,
		transport:  transport,
		log:        log,
		upstreamUp: upstreamUp,
		entries:    make(map[string]*cachedResponse),
	}
}

func (c *upstreamCache) cached(path string) *cachedResponse {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.entries[path]
}

// monitor is the only caller of refresh. It polls every interval, or every
// retry while any path is uncached. It logs failures and the first success
// after one, so recovery is visible without logging every refresh.
func (c *upstreamCache) monitor(ctx context.Context, paths []string, interval, retry time.Duration) {
	healthy := make(map[string]bool, len(paths))
	for {
		wait := interval
		for _, path := range paths {
			if ctx.Err() != nil {
				return
			}
			err := c.refresh(ctx, path)
			switch {
			case err != nil:
				c.log.With("path", path, "err", err).Warn("upstream refresh failed")
			case !healthy[path]:
				c.log.With("path", path).Info("upstream refresh succeeded")
			}
			healthy[path] = err == nil
			if c.cached(path) == nil {
				wait = retry
			}
		}

		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// refresh caches path on success. On failure the previous entry is kept, so
// token validation keeps working through upstream outages.
func (c *upstreamCache) refresh(ctx context.Context, path string) error {
	e, err := c.fetch(ctx, path)
	if err != nil {
		c.upstreamUp.WithLabelValues(c.upstream, path).Set(0)
		return err
	}
	c.upstreamUp.WithLabelValues(c.upstream, path).Set(1)
	c.mu.Lock()
	c.entries[path] = e
	c.mu.Unlock()
	return nil
}

func (c *upstreamCache) fetch(ctx context.Context, path string) (*cachedResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, fetchTimeout)
	defer cancel()

	u := url.URL{Scheme: "https", Host: c.upstream, Path: path}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", mediaTypes[path])

	resp, err := c.transport.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected upstream status %d", resp.StatusCode)
	}

	// Read one extra byte so oversized bodies are rejected, not truncated.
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
