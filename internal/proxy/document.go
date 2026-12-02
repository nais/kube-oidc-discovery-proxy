package proxy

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

// mediaTypes is what the apiserver serves per path. Other Accept values get 406.
var mediaTypes = map[string]string{
	discoveryPath: "application/json",
	jwksPath:      "application/jwk-set+json",
}

// prepareDocument validates body and returns the bytes to cache. Cached
// entries outlive outages, so malformed bodies must never be stored.
//
// The discovery jwks_uri is rewritten to publicHost, as the upstream URL is
// unreachable for consumers. The issuer is kept: it must match the iss claim.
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
