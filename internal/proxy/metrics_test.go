package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestMetricsScrapeContainsUpstreamUp(t *testing.T) {
	routes := []Route{{Host: "proxy.test", Upstream: "upstream.example.com"}}

	_, h, err := NewHandlers(t.Context(), routes, http.DefaultTransport, discardLogger())
	if err != nil {
		t.Fatalf("newHandler: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/internal/metrics", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("metrics: got %d, want 200", rec.Code)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `kube_oidc_discovery_proxy_upstream_up{path="/openid/v1/jwks",upstream="upstream.example.com"}`) {
		t.Errorf("metrics body missing pre-initialised upstream_up; got:\n%s", body)
	}
}
