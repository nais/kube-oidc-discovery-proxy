package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

const testJWKS = `{"keys":[{"kid":"a"}]}`

func discardLogger() *slog.Logger { return slog.New(slog.DiscardHandler) }

func newTestGauge() *prometheus.GaugeVec {
	return prometheus.NewGaugeVec(prometheus.GaugeOpts{Name: "test_upstream_up"}, []string{"upstream", "path"})
}

// newTestUpstream starts a TLS upstream and returns a cache pointing at it.
func newTestUpstream(t *testing.T, h http.HandlerFunc) (*httptest.Server, *upstreamCache) {
	t.Helper()
	srv := httptest.NewTLSServer(apiserver(h))
	t.Cleanup(srv.Close)
	c := newUpstreamCache(route{Host: "proxy.test", Upstream: srv.Listener.Addr().String()}, srv.Client().Transport, discardLogger(), newTestGauge())
	return srv, c
}

// apiserver mimics the kube-apiserver's content negotiation: anything but the
// path's media type (or a wildcard/absent Accept) gets 406.
func apiserver(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if a := r.Header.Get("Accept"); a != "" && a != "*/*" && a != mediaTypes[r.URL.Path] {
			http.Error(w, "406: Not Acceptable", http.StatusNotAcceptable)
			return
		}
		h(w, r)
	}
}

func mustGet(t *testing.T, c *upstreamCache, path string) *cachedResponse {
	t.Helper()
	e, err := c.get(path)
	if err != nil {
		t.Fatalf("get %s: %v", path, err)
	}
	return e
}

func TestUpstreamCacheServesFromCache(t *testing.T) {
	var hits atomic.Int32
	_, c := newTestUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "max-age=300")
		_, _ = io.WriteString(w, testJWKS)
	})

	for range 3 {
		e := mustGet(t, c, jwksPath)
		if string(e.body) != testJWKS {
			t.Fatalf("unexpected body %q", e.body)
		}
		if got := e.header.Get("Cache-Control"); got != "max-age=300" {
			t.Fatalf("upstream header not passed through: %q", got)
		}
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("expected 1 upstream hit, got %d", got)
	}
}

func TestUpstreamCacheDropsNonAllowlistedHeaders(t *testing.T) {
	_, c := newTestUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Audit-Id", "internal")
		w.Header().Set("X-Kubernetes-Pf-Flowschema-Uid", "internal")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, testJWKS)
	})

	e := mustGet(t, c, jwksPath)
	for k := range e.header {
		if k != "Content-Type" && k != "Cache-Control" {
			t.Errorf("unexpected header %q cached", k)
		}
	}
}

func TestUpstreamCacheFetchesCanonicalRequest(t *testing.T) {
	var got *http.Request
	_, c := newTestUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		got = r.Clone(context.Background())
		_, _ = io.WriteString(w, testJWKS)
	})

	mustGet(t, c, jwksPath)
	if got.Method != http.MethodGet || got.URL.Path != jwksPath || got.URL.RawQuery != "" || got.ContentLength != 0 {
		t.Fatalf("non-canonical upstream request: %s %s?%s len=%d", got.Method, got.URL.Path, got.URL.RawQuery, got.ContentLength)
	}
}

func TestUpstreamCacheSingleflightCollapsesConcurrentFetches(t *testing.T) {
	var hits atomic.Int32
	// Buffered so extra (non-collapsed) hits fail the assertion instead of
	// blocking the handler forever.
	entered := make(chan struct{}, 10)
	release := make(chan struct{})
	_, c := newTestUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		entered <- struct{}{}
		<-release
		_, _ = io.WriteString(w, testJWKS)
	})

	var wg sync.WaitGroup
	// First caller triggers the fetch and blocks in the handler.
	wg.Go(func() { _, _ = c.get(jwksPath) })
	select {
	case <-entered: // upstream request is now in flight
	case <-time.After(2 * time.Second):
		t.Fatal("upstream request never reached the handler")
	}

	// Additional callers arrive while the fetch is in flight; they must join the
	// in-flight singleflight call rather than issue new upstream requests.
	for range 5 {
		wg.Go(func() { _, _ = c.get(jwksPath) })
	}
	time.Sleep(20 * time.Millisecond) // let late callers register on the group
	close(release)
	wg.Wait()

	if got := hits.Load(); got != 1 {
		t.Fatalf("expected singleflight to collapse to 1 upstream hit, got %d", got)
	}
}

func TestUpstreamCacheKeepsStaleWhenUpstreamIsUnavailable(t *testing.T) {
	srv, c := newTestUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"keys":[{"kid":"fresh"}]}`)
	})
	mustGet(t, c, jwksPath) // primes the cache

	srv.Close() // upstream now unreachable

	e, err := c.refresh(t.Context(), jwksPath)
	if err != nil {
		t.Fatalf("refresh: expected stale response, got error %v", err)
	}
	if string(e.body) != `{"keys":[{"kid":"fresh"}]}` {
		t.Fatalf("expected stale body, got %q", e.body)
	}
	if e := mustGet(t, c, jwksPath); string(e.body) != `{"keys":[{"kid":"fresh"}]}` {
		t.Fatalf("expected stale body, got %q", e.body)
	}
}

func TestUpstreamCacheDoesNotCacheNon200(t *testing.T) {
	var hits atomic.Int32
	_, c := newTestUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		http.Error(w, "nope", http.StatusInternalServerError)
	})

	c.backoff = 0

	if _, err := c.get(jwksPath); err == nil {
		t.Fatal("expected error for non-200 upstream")
	}
	if _, err := c.get(jwksPath); err == nil {
		t.Fatal("expected error for non-200 upstream")
	}
	if got := hits.Load(); got != 2 {
		t.Fatalf("non-200 must not be cached: expected 2 hits, got %d", got)
	}
}

func TestUpstreamCacheGauge(t *testing.T) {
	status := atomic.Int32{}
	status.Store(http.StatusOK)
	srv, c := newTestUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(int(status.Load()))
		_, _ = io.WriteString(w, testJWKS)
	})
	gauge := func() float64 {
		return testutil.ToFloat64(c.upstreamUp.WithLabelValues(c.upstream, jwksPath))
	}

	mustGet(t, c, jwksPath)
	if v := gauge(); v != 1 {
		t.Errorf("expected gauge 1 after 200, got %v", v)
	}

	status.Store(http.StatusInternalServerError)
	_, _ = c.refresh(t.Context(), jwksPath)
	if v := gauge(); v != 0 {
		t.Errorf("expected gauge 0 after non-200, got %v", v)
	}

	status.Store(http.StatusOK)
	_, _ = c.refresh(t.Context(), jwksPath)
	srv.Close()
	_, _ = c.refresh(t.Context(), jwksPath)
	if v := gauge(); v != 0 {
		t.Errorf("expected gauge 0 after transport error, got %v", v)
	}
}

// waitFor polls cond until it is true or the deadline passes.
func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("condition not met before deadline")
}

// TestMonitorRefreshesAfterTicker verifies that the monitor polls immediately
// and again after the ticker fires, even with no client traffic and a cached
// entry.
func TestMonitorRefreshesAfterTicker(t *testing.T) {
	var hits atomic.Int32
	_, c := newTestUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, testJWKS)
	})

	go c.monitor(t.Context(), []string{jwksPath}, 20*time.Millisecond)

	waitFor(t, func() bool { return hits.Load() >= 2 })
	if v := testutil.ToFloat64(c.upstreamUp.WithLabelValues(c.upstream, jwksPath)); v != 1 {
		t.Errorf("expected gauge 1, got %v", v)
	}
}

// TestMonitorStopsOnContextCancellation verifies that after ctx is cancelled,
// no further upstream hits occur.
func TestMonitorStopsOnContextCancellation(t *testing.T) {
	var hits atomic.Int32
	_, c := newTestUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, testJWKS)
	})

	ctx, cancel := context.WithCancel(t.Context())
	interval := 20 * time.Millisecond
	done := make(chan struct{})
	go func() {
		c.monitor(ctx, []string{jwksPath}, interval)
		close(done)
	}()

	waitFor(t, func() bool { return hits.Load() >= 1 })

	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("monitor goroutine did not stop after context cancellation")
	}

	hitsBefore := hits.Load()
	time.Sleep(3 * interval)
	if after := hits.Load(); after > hitsBefore {
		t.Errorf("monitor continued hitting upstream after cancel: before=%d after=%d", hitsBefore, after)
	}
}

func TestUpstreamCacheRejectsInvalidBodies(t *testing.T) {
	var body atomic.Value
	body.Store(testJWKS)
	_, c := newTestUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, body.Load().(string))
	})
	mustGet(t, c, jwksPath)

	for name, b := range map[string]string{
		"html":      "<html>captive portal</html>",
		"truncated": `{"keys":[{"kid":"a"}`,
		"oversized": `{"keys":[{"kid":"` + strings.Repeat("a", maxBodyBytes) + `"}]}`,
	} {
		body.Store(b)
		e, err := c.refresh(t.Context(), jwksPath)
		if err != nil || string(e.body) != testJWKS {
			t.Errorf("%s: expected last good body to be kept, got %v %.40q", name, err, e)
		}
	}
}

func TestUpstreamCacheBacksOffAfterFailure(t *testing.T) {
	var hits atomic.Int32
	_, c := newTestUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		http.Error(w, "nope", http.StatusInternalServerError)
	})
	c.backoff = 50 * time.Millisecond

	for range 5 {
		_, _ = c.get(jwksPath)
	}
	if got := hits.Load(); got != 1 {
		t.Fatalf("expected 1 upstream hit within backoff, got %d", got)
	}
	if _, err := c.get(jwksPath); !errors.Is(err, errRecentFailure) {
		t.Fatalf("expected errRecentFailure, got %v", err)
	}

	time.Sleep(c.backoff)
	_, _ = c.get(jwksPath)
	if got := hits.Load(); got != 2 {
		t.Fatalf("expected retry after backoff, got %d hits", got)
	}

	// The monitor is not subject to the backoff.
	_, _ = c.refresh(t.Context(), jwksPath)
	if got := hits.Load(); got != 3 {
		t.Fatalf("expected monitor refresh to bypass backoff, got %d hits", got)
	}
}
