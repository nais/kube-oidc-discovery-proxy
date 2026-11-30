package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
)

const (
	discoveryPath = "/.well-known/openid-configuration"
	jwksPath      = "/openid/v1/jwks"
)

// mediaTypes is the media type the apiserver serves for each path. It answers
// any other Accept header with 406 Not Acceptable.
var mediaTypes = map[string]string{
	discoveryPath: "application/json",
	jwksPath:      "application/jwk-set+json",
}

// prepareDocument checks that body is a plausible document for path and
// returns the bytes to cache. A cached entry outlives upstream outages, so
// anything malformed (an HTML error page, a truncated body, ...) must never be
// stored.
//
// The discovery document's jwks_uri is rewritten to point at publicHost, since
// the upstream's own URL is not reachable for consumers. The issuer is left
// untouched: it must match the iss claim of tokens minted by the cluster.
func prepareDocument(path string, body []byte, publicHost string) ([]byte, error) {
	switch path {
	case discoveryPath:
		return prepareDiscovery(body, publicHost)
	case jwksPath:
		var k struct {
			Keys []json.RawMessage `json:"keys"`
		}
		if err := json.Unmarshal(body, &k); err != nil {
			return nil, fmt.Errorf("invalid JWKS: %w", err)
		}
		if len(k.Keys) == 0 {
			return nil, errors.New("invalid JWKS: no keys")
		}
		return body, nil
	default:
		return nil, errors.New("no handling for requested path")
	}
}

func prepareDiscovery(body []byte, publicHost string) ([]byte, error) {
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("invalid discovery document: %w", err)
	}
	for _, k := range []string{"issuer", "jwks_uri"} {
		var v string
		if err := json.Unmarshal(doc[k], &v); err != nil || v == "" {
			return nil, fmt.Errorf("invalid discovery document: missing or invalid %s", k)
		}
	}

	jwksURI := url.URL{Scheme: "https", Host: publicHost, Path: jwksPath}
	rewritten, err := json.Marshal(jwksURI.String())
	if err != nil {
		return nil, err
	}
	doc["jwks_uri"] = rewritten
	return json.Marshal(doc)
}
