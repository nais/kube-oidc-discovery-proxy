package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

const proxyHost = "dev-fss.proxy.test"

// newTestProxy starts a TLS upstream with h and returns a handler routing
// proxyHost to it.
func newTestProxy(t *testing.T, h http.HandlerFunc) http.Handler {
	t.Helper()
	srv := httptest.NewTLSServer(h)
	t.Cleanup(srv.Close)
	routes := []route{{Host: proxyHost, Upstream: srv.Listener.Addr().String()}}
	handler, err := newHandler(t.Context(), routes, srv.Client().Transport, discardLogger())
	if err != nil {
		t.Fatalf("newHandler: %v", err)
	}
	return handler
}

func do(h http.Handler, method, host, target string, body io.Reader) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "http://"+host+target, body)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestHealthzAlways200(t *testing.T) {
	h, err := newHandler(t.Context(), nil, http.DefaultTransport, discardLogger())
	if err != nil {
		t.Fatalf("newHandler: %v", err)
	}

	for _, host := range []string{"", "some.other.host", "internal"} {
		if rec := do(h, http.MethodGet, host, "/internal/healthz", nil); rec.Code != http.StatusOK {
			t.Errorf("host=%q: got %d, want 200", host, rec.Code)
		}
	}
}

func TestProxyRejectsUnknownHostPathAndMethod(t *testing.T) {
	h := newTestProxy(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, testJWKS)
	})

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
	_, err := newHandler(t.Context(), routes, http.DefaultTransport, discardLogger())
	if err == nil {
		t.Fatal("expected error for duplicate host, got nil")
	}
	if !strings.Contains(err.Error(), "dup.proxy.test") {
		t.Errorf("error should mention duplicate host, got: %v", err)
	}
}

func TestProxyServesUpstreamResponse(t *testing.T) {
	h := newTestProxy(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/jwk-set+json")
		w.Header().Set("Audit-Id", "internal")
		_, _ = io.WriteString(w, testJWKS)
	})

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

// TestProxyDoesNotForwardClientRequest verifies that nothing a client controls
// beyond host and path reaches the upstream, and that a HEAD request on a cold
// cache cannot poison the cache with an empty body.
func TestProxyDoesNotForwardClientRequest(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	h := newTestProxy(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		seen = append(seen, r.Method+" "+r.URL.RequestURI()+" "+r.Header.Get("X-Evil")+string(b))
		mu.Unlock()
		_, _ = io.WriteString(w, testJWKS)
	})

	req := httptest.NewRequest(http.MethodHead, "http://"+proxyHost+jwksPath+"?evil=1", nil)
	req.Header.Set("X-Evil", "1")
	h.ServeHTTP(httptest.NewRecorder(), req)

	rec := do(h, http.MethodGet, proxyHost, jwksPath, nil)
	if rec.Body.String() != testJWKS {
		t.Fatalf("cache poisoned by HEAD: GET body %q", rec.Body.String())
	}

	mu.Lock()
	defer mu.Unlock()
	for _, s := range seen {
		if s != "GET "+jwksPath+" " && s != "GET /.well-known/openid-configuration " {
			t.Errorf("client request leaked upstream: %q", s)
		}
	}
}

func TestProxyHidesUpstreamErrors(t *testing.T) {
	h := newTestProxy(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Audit-Id", "internal")
		http.Error(w, "system:anonymous cannot get path", http.StatusForbidden)
	})

	rec := do(h, http.MethodGet, proxyHost, jwksPath, nil)
	if rec.Code != http.StatusBadGateway {
		t.Errorf("got %d, want 502", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "anonymous") || rec.Header().Get("Audit-Id") != "" {
		t.Errorf("upstream error leaked: %q %v", rec.Body.String(), rec.Header())
	}
}

func TestProxyRewritesDiscoveryJWKSURI(t *testing.T) {
	h := newTestProxy(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == discoveryPath {
			_, _ = io.WriteString(w, `{"issuer":"https://kubernetes.default.svc","jwks_uri":"https://10.0.0.1:6443/openid/v1/jwks"}`)
			return
		}
		_, _ = io.WriteString(w, testJWKS)
	})

	rec := do(h, http.MethodGet, proxyHost, discoveryPath, nil)
	if !strings.Contains(rec.Body.String(), `"jwks_uri":"https://`+proxyHost+jwksPath+`"`) {
		t.Errorf("jwks_uri not rewritten: %s", rec.Body.String())
	}
}
