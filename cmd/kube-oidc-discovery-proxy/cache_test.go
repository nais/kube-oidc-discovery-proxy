package main

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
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

// mustRefresh refreshes path and returns the newly cached response.
func mustRefresh(t *testing.T, c *upstreamCache, path string) *cachedResponse {
	t.Helper()
	if err := c.refresh(t.Context(), path); err != nil {
		t.Fatalf("refresh %s: %v", path, err)
	}
	return c.cached(path)
}

func TestUpstreamCachePassesThroughHeaders(t *testing.T) {
	_, c := newTestUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "max-age=300")
		_, _ = io.WriteString(w, testJWKS)
	})

	e := mustRefresh(t, c, jwksPath)
	if string(e.body) != testJWKS {
		t.Fatalf("unexpected body %q", e.body)
	}
	if got := e.header.Get("Cache-Control"); got != "max-age=300" {
		t.Fatalf("upstream header not passed through: %q", got)
	}
}

func TestUpstreamCacheDropsNonAllowlistedHeaders(t *testing.T) {
	_, c := newTestUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Audit-Id", "internal")
		w.Header().Set("X-Kubernetes-Pf-Flowschema-Uid", "internal")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, testJWKS)
	})

	e := mustRefresh(t, c, jwksPath)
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

	mustRefresh(t, c, jwksPath)
	if got.Method != http.MethodGet || got.URL.Path != jwksPath || got.URL.RawQuery != "" || got.ContentLength != 0 {
		t.Fatalf("non-canonical upstream request: %s %s?%s len=%d", got.Method, got.URL.Path, got.URL.RawQuery, got.ContentLength)
	}
}

func TestUpstreamCacheKeepsStaleWhenUpstreamIsUnavailable(t *testing.T) {
	srv, c := newTestUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"keys":[{"kid":"fresh"}]}`)
	})
	mustRefresh(t, c, jwksPath) // primes the cache

	srv.Close() // upstream now unreachable

	if err := c.refresh(t.Context(), jwksPath); err == nil {
		t.Fatal("refresh: expected error with upstream down")
	}
	if e := c.cached(jwksPath); e == nil || string(e.body) != `{"keys":[{"kid":"fresh"}]}` {
		t.Fatalf("expected stale body to be kept, got %v", e)
	}
}

func TestUpstreamCacheDoesNotCacheNon200(t *testing.T) {
	_, c := newTestUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "nope", http.StatusInternalServerError)
	})

	if err := c.refresh(t.Context(), jwksPath); err == nil {
		t.Fatal("expected error for non-200 upstream")
	}
	if e := c.cached(jwksPath); e != nil {
		t.Fatalf("non-200 must not be cached, got %q", e.body)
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

	mustRefresh(t, c, jwksPath)
	if v := gauge(); v != 1 {
		t.Errorf("expected gauge 1 after 200, got %v", v)
	}

	status.Store(http.StatusInternalServerError)
	_ = c.refresh(t.Context(), jwksPath)
	if v := gauge(); v != 0 {
		t.Errorf("expected gauge 0 after non-200, got %v", v)
	}

	status.Store(http.StatusOK)
	_ = c.refresh(t.Context(), jwksPath)
	srv.Close()
	_ = c.refresh(t.Context(), jwksPath)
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

	go c.monitor(t.Context(), []string{jwksPath}, 20*time.Millisecond, time.Hour)

	waitFor(t, func() bool { return hits.Load() >= 2 })
	if v := testutil.ToFloat64(c.upstreamUp.WithLabelValues(c.upstream, jwksPath)); v != 1 {
		t.Errorf("expected gauge 1, got %v", v)
	}
}

// TestMonitorRetriesFasterWhileUncached verifies that the monitor uses the
// retry interval until every path is cached, then falls back to the regular
// interval.
func TestMonitorRetriesFasterWhileUncached(t *testing.T) {
	var hits atomic.Int32
	_, c := newTestUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		if hits.Add(1) < 3 {
			http.Error(w, "down", http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, testJWKS)
	})

	go c.monitor(t.Context(), []string{jwksPath}, time.Hour, 10*time.Millisecond)

	waitFor(t, func() bool { return c.cached(jwksPath) != nil })
	time.Sleep(50 * time.Millisecond)
	if got := hits.Load(); got != 3 {
		t.Fatalf("expected retries to stop once cached, got %d hits", got)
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
		c.monitor(ctx, []string{jwksPath}, interval, interval)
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
	mustRefresh(t, c, jwksPath)

	for name, b := range map[string]string{
		"html":      "<html>captive portal</html>",
		"truncated": `{"keys":[{"kid":"a"}`,
		"oversized": `{"keys":[{"kid":"` + strings.Repeat("a", maxBodyBytes) + `"}]}`,
	} {
		body.Store(b)
		if err := c.refresh(t.Context(), jwksPath); err == nil {
			t.Errorf("%s: expected refresh to fail", name)
		}
		if e := c.cached(jwksPath); string(e.body) != testJWKS {
			t.Errorf("%s: expected last good body to be kept, got %.40q", name, e.body)
		}
	}
}
