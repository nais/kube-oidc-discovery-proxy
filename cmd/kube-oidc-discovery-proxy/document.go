package main

import (
	"encoding/json"
	"errors"
	"fmt"
)

const (
	discoveryPath = "/.well-known/openid-configuration"
	jwksPath      = "/openid/v1/jwks"
)

// validateDocument checks that body is a plausible document for path before it
// is cached. A cached entry outlives upstream outages, so anything malformed
// (an HTML error page, a truncated body, ...) must never be stored.
func validateDocument(path string, body []byte) error {
	switch path {
	case discoveryPath:
		var d struct {
			Issuer  string `json:"issuer"`
			JWKSURI string `json:"jwks_uri"`
		}
		if err := json.Unmarshal(body, &d); err != nil {
			return fmt.Errorf("invalid discovery document: %w", err)
		}
		if d.Issuer == "" || d.JWKSURI == "" {
			return errors.New("invalid discovery document: missing issuer or jwks_uri")
		}
	case jwksPath:
		var k struct {
			Keys []json.RawMessage `json:"keys"`
		}
		if err := json.Unmarshal(body, &k); err != nil {
			return fmt.Errorf("invalid JWKS: %w", err)
		}
		if len(k.Keys) == 0 {
			return errors.New("invalid JWKS: no keys")
		}
	default:
		return fmt.Errorf("no validator for path %q", path)
	}
	return nil
}
