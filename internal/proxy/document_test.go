package proxy

import (
	"encoding/json"
	"testing"
)

func TestPrepareDocumentValidates(t *testing.T) {
	tests := []struct {
		name    string
		path    string
		body    string
		wantErr bool
	}{
		{"valid discovery", discoveryPath, `{"issuer":"https://x","jwks_uri":"https://x/openid/v1/jwks"}`, false},
		{"discovery missing jwks_uri", discoveryPath, `{"issuer":"https://x"}`, true},
		{"discovery non-string issuer", discoveryPath, `{"issuer":1,"jwks_uri":"https://x/openid/v1/jwks"}`, true},
		{"discovery html", discoveryPath, `<html>login</html>`, true},
		{"valid jwks", jwksPath, `{"keys":[{"kid":"a"}]}`, false},
		{"jwks without keys", jwksPath, `{"keys":[]}`, true},
		{"jwks truncated", jwksPath, `{"keys":[{"kid":"a"}`, true},
		{"empty", jwksPath, ``, true},
		{"unknown path", "/other", `{}`, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := prepareDocument(tc.path, []byte(tc.body), "proxy.test"); (err != nil) != tc.wantErr {
				t.Errorf("err = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}

func TestPrepareDocumentRewritesJWKSURI(t *testing.T) {
	in := `{"issuer":"https://kubernetes.default.svc","jwks_uri":"https://10.0.0.1:6443/openid/v1/jwks","response_types_supported":["id_token"]}`
	out, err := prepareDocument(discoveryPath, []byte(in), "apiserver-oidc-dev.example.com")
	if err != nil {
		t.Fatalf("prepareDocument: %v", err)
	}

	var doc struct {
		Issuer        string   `json:"issuer"`
		JWKSURI       string   `json:"jwks_uri"`
		ResponseTypes []string `json:"response_types_supported"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if doc.JWKSURI != "https://apiserver-oidc-dev.example.com/openid/v1/jwks" {
		t.Errorf("jwks_uri = %q", doc.JWKSURI)
	}
	if doc.Issuer != "https://kubernetes.default.svc" {
		t.Errorf("issuer must be untouched, got %q", doc.Issuer)
	}
	if len(doc.ResponseTypes) != 1 || doc.ResponseTypes[0] != "id_token" {
		t.Errorf("other fields must be preserved, got %v", doc.ResponseTypes)
	}
}
