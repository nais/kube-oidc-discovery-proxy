# kube-oidc-discovery-proxy

A minimal reverse proxy that exposes only the OIDC discovery document and JWKS of upstream Kubernetes apiservers, so a consumer can validate projected service account tokens minted by those clusters.

This is mainly intended for on-prem environments where exposing an ingress for the entire apiserver is undesirable or not possible. Instead of opening up the apiserver, the proxy forwards just the two endpoints needed for token validation.

Only these paths are served per configured host, and only for `GET` and `HEAD`:

- `/.well-known/openid-configuration`
- `/openid/v1/jwks`

Internal operational endpoints are served on a separate listener
(`--internal-bind-address`) that is not exposed through the ingress:

- `/internal/healthz` always returns HTTP 200, for liveness checks.
- `/internal/readyz` returns HTTP 200 once both documents are cached for every
  route, for readiness checks.
- `/internal/metrics` exposes Prometheus metrics, including upstream availability.

## How it works

Each upstream apiserver is exposed under its own predictable host. Requests are routed by `Host` header to a preconfigured upstream — the upstream is never derived from the request, so it cannot be redirected elsewhere.

Client requests are never forwarded. The proxy fetches the documents itself
with plain `GET` requests and serves clients from memory, so nothing a client
sends (method, query, headers, body) reaches the upstream. Only the
`Content-Type` and `Cache-Control` response headers are passed on. Upstream
errors are not passed through; clients get a generic `503` until a response
is cached.

The `jwks_uri` in the discovery document is rewritten to
`https://<proxy host>/openid/v1/jwks` so consumers following it reach the
proxy. The `issuer` is left untouched, as it must match the `iss` claim of the
cluster's tokens.

The proxy reaches these endpoints unauthenticated, so the upstream cluster must grant the `system:unauthenticated` group access to the discovery role:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata:
  name: unauthenticated-oidc-discovery
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: ClusterRole
  name: system:service-account-issuer-discovery
subjects:
  - apiGroup: rbac.authorization.k8s.io
    kind: Group
    name: system:unauthenticated
```

```sh
kube-oidc-discovery-proxy \
  --bind-address :8080 \
  --internal-bind-address :8081 \
  --target apiserver-oidc-dev-fss.example.com=apiserver.dev-fss.nais.io \
  --target apiserver-oidc-prod-fss.example.com=apiserver.prod-fss.nais.io
```

| Flag                      | Description                                        | Default |
|---------------------------|----------------------------------------------------|---------|
| `--bind-address`          | Address to serve the proxied documents on          | `:8080` |
| `--internal-bind-address` | Address to serve `/internal/*` on                  | `:8081` |
| `--target`                | `host=upstream` route (bare `host[:port]`), repeatable | —   |
| `--log-level`             | Log level (`debug`, `info`, `warn`, `error`)       | `info`  |

## Caching

The discovery document and JWKS rarely change, so successful upstream responses are cached and served from memory. A background monitor refreshes them every minute. If a refresh fails, the last successful response remains cached so token validation keeps working through upstream outages.

A response is only cached if it is a `200` with a well-formed document (a
discovery document with `issuer` and `jwks_uri`, or a JWKS with at least one
key) no larger than 1 MiB. Only the monitor fetches from the upstream; client
requests never do. While a path has nothing cached, the monitor retries every
5 seconds and clients get `503`.

## Local development

```sh
mise install      # install tools
mise run test     # run tests
mise run check    # static analysis + helm lint
mise run fmt      # format
```

See `mise run --list` for all available tasks.
