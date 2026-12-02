package proxy

import (
	"github.com/prometheus/client_golang/prometheus"
)

// newRegistry returns a registry without default collectors, holding the
// upstream_up gauge.
func newRegistry() (*prometheus.Registry, *prometheus.GaugeVec) {
	reg := prometheus.NewRegistry()
	upstreamUp := prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "kube_oidc_discovery_proxy_upstream_up",
		Help: "1 if the last fetch from the upstream path succeeded with HTTP 200, 0 otherwise.",
	}, []string{"upstream", "path"})
	reg.MustRegister(upstreamUp)
	return reg, upstreamUp
}
