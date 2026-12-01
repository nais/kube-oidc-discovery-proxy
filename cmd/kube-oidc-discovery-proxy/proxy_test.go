package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

const proxyHost = "dev-fss.proxy.test"

// newTestProxy starts a TLS upstream with h and returns the public and
// internal handlers routing proxyHost to it.
func newTestProxy(t *testing.T, h http.HandlerFunc) (public, internal http.Handler) {
	t.Helper()
	srv := httptest.NewTLSServer(apiserver(h))
	t.Cleanup(srv.Close)
	routes := []route{{Host: proxyHost, Upstream: srv.Listener.Addr().String()}}
	public, internal, err := newHandlers(t.Context(), routes, srv.Client().Transport, discardLogger())
	if err != nil {
		t.Fatalf("newHandlers: %v", err)
	}
	return public, internal
}

// waitCached waits until the public handler serves path from the cache.
func waitCached(t *testing.T, h http.Handler, path string) {
	t.Helper()
	waitFor(t, func() bool { return do(h, http.MethodGet, proxyHost, path, nil).Code == http.StatusOK })
}

func do(h http.Handler, method, host, target string, body io.Reader) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "http://"+host+target, body)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestHealthzAlways200(t *testing.T) {
	_, h, err := newHandlers(t.Context(), nil, http.DefaultTransport, discardLogger())
	if err != nil {
		t.Fatalf("newHandlers: %v", err)
	}

	for _, host := range []string{"", "some.other.host", "internal"} {
		if rec := do(h, http.MethodGet, host, "/internal/healthz", nil); rec.Code != http.StatusOK {
			t.Errorf("host=%q: got %d, want 200", host, rec.Code)
		}
	}
}

func TestInternalEndpointsNotOnPublicHandler(t *testing.T) {
	public, _ := newTestProxy(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, testJWKS)
	})
	for _, path := range []string{"/internal/healthz", "/internal/readyz", "/internal/metrics"} {
		if rec := do(public, http.MethodGet, proxyHost, path, nil); rec.Code != http.StatusNotFound {
			t.Errorf("%s on public handler: got %d, want 404", path, rec.Code)
		}
	}
}

func TestReadyzWaitsForCache(t *testing.T) {
	readyz := func(h http.Handler) int { return do(h, http.MethodGet, "", "/internal/readyz", nil).Code }

	_, down := newTestProxy(t, func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "down", http.StatusServiceUnavailable)
	})
	if got := readyz(down); got != http.StatusServiceUnavailable {
		t.Errorf("readyz with unavailable upstream: got %d, want 503", got)
	}

	// Only the JWKS is valid, so the route is never fully cached.
	partialPublic, partial := newTestProxy(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, testJWKS)
	})
	waitCached(t, partialPublic, jwksPath)
	if got := readyz(partial); got != http.StatusServiceUnavailable {
		t.Errorf("readyz with partially cached route: got %d, want 503", got)
	}

	_, up := newTestProxy(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == discoveryPath {
			_, _ = io.WriteString(w, `{"issuer":"https://x","jwks_uri":"https://x/openid/v1/jwks"}`)
			return
		}
		_, _ = io.WriteString(w, testJWKS)
	})
	waitFor(t, func() bool { return readyz(up) == http.StatusOK })
}

func TestProxyRejectsUnknownHostPathAndMethod(t *testing.T) {
	h, _ := newTestProxy(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, testJWKS)
	})
	waitCached(t, h, jwksPath)

	tests := []struct {
		name     string
		method   string
		host     string
		path     string
		wantCode int
	}{
		{"disallowed path", http.MethodGet, proxyHost, "/secrets", http.StatusNotFound},
		{"unknown host", http.MethodGet, "other.proxy.test", jwksPath, http.StatusNotFound},
		{"POST", http.MethodPost, proxyHost, jwksPath, http.StatusMethodNotAllowed},
		{"DELETE", http.MethodDelete, proxyHost, jwksPath, http.StatusMethodNotAllowed},
		{"GET", http.MethodGet, proxyHost, jwksPath, http.StatusOK},
		{"HEAD", http.MethodHead, proxyHost, jwksPath, http.StatusOK},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if rec := do(h, tc.method, tc.host, tc.path, nil); rec.Code != tc.wantCode {
				t.Errorf("got %d, want %d", rec.Code, tc.wantCode)
			}
		})
	}
}

func TestNewHandlerRejectsDuplicateRouteHosts(t *testing.T) {
	routes := []route{
		{Host: "dup.proxy.test", Upstream: "upstream1.example.com"},
		{Host: "dup.proxy.test", Upstream: "upstream2.example.com"},
	}
	_, _, err := newHandlers(t.Context(), routes, http.DefaultTransport, discardLogger())
	if err == nil {
		t.Fatal("expected error for duplicate host, got nil")
	}
	if !strings.Contains(err.Error(), "dup.proxy.test") {
		t.Errorf("error should mention duplicate host, got: %v", err)
	}
}

func TestProxyServesUpstreamResponse(t *testing.T) {
	h, _ := newTestProxy(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/jwk-set+json")
		w.Header().Set("Audit-Id", "internal")
		_, _ = io.WriteString(w, testJWKS)
	})
	waitCached(t, h, jwksPath)

	rec := do(h, http.MethodGet, proxyHost, jwksPath, nil)
	if rec.Code != http.StatusOK || rec.Body.String() != testJWKS {
		t.Fatalf("got %d %q", rec.Code, rec.Body.String())
	}
	if got := rec.Header().Get("Content-Type"); got != "application/jwk-set+json" {
		t.Errorf("Content-Type = %q", got)
	}
	if got := rec.Header().Get("Audit-Id"); got != "" {
		t.Errorf("Audit-Id leaked: %q", got)
	}
}

// TestProxyDoesNotForwardClientRequest verifies that client requests never
// reach the upstream: with no monitor running, a cold cache answers 503 and
// only an explicit refresh fills it.
func TestProxyDoesNotForwardClientRequest(t *testing.T) {
	var hits atomic.Int32
	_, c := newTestUpstream(t, func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, testJWKS)
	})
	h := publicHandler(map[string]*upstreamCache{proxyHost: c}, discardLogger())

	for _, m := range []string{http.MethodHead, http.MethodGet} {
		req := httptest.NewRequest(m, "http://"+proxyHost+jwksPath+"?evil=1", strings.NewReader("body"))
		req.Header.Set("X-Evil", "1")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("%s on cold cache: got %d, want 503", m, rec.Code)
		}
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("client requests reached upstream: %d hits", got)
	}

	mustRefresh(t, c, jwksPath)
	if rec := do(h, http.MethodGet, proxyHost, jwksPath, nil); rec.Body.String() != testJWKS {
		t.Fatalf("got %q after refresh", rec.Body.String())
	}
}

func TestProxyHidesUpstreamErrors(t *testing.T) {
	h, _ := newTestProxy(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Audit-Id", "internal")
		http.Error(w, "system:anonymous cannot get path", http.StatusForbidden)
	})

	rec := do(h, http.MethodGet, proxyHost, jwksPath, nil)
	if rec.Code != http.StatusServiceUnavailable {
		t.Errorf("got %d, want 503", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "anonymous") || rec.Header().Get("Audit-Id") != "" {
		t.Errorf("upstream error leaked: %q %v", rec.Body.String(), rec.Header())
	}
}

func TestProxyRewritesDiscoveryJWKSURI(t *testing.T) {
	h, _ := newTestProxy(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == discoveryPath {
			_, _ = io.WriteString(w, `{"issuer":"https://kubernetes.default.svc","jwks_uri":"https://10.0.0.1:6443/openid/v1/jwks"}`)
			return
		}
		_, _ = io.WriteString(w, testJWKS)
	})
	waitCached(t, h, discoveryPath)

	rec := do(h, http.MethodGet, proxyHost, discoveryPath, nil)
	if !strings.Contains(rec.Body.String(), `"jwks_uri":"https://`+proxyHost+jwksPath+`"`) {
		t.Errorf("jwks_uri not rewritten: %s", rec.Body.String())
	}
}
