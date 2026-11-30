package main

import "testing"

func TestValidateDocument(t *testing.T) {
	tests := []struct {
		name    string
		path    string
		body    string
		wantErr bool
	}{
		{"valid discovery", discoveryPath, `{"issuer":"https://x","jwks_uri":"https://x/openid/v1/jwks"}`, false},
		{"discovery missing jwks_uri", discoveryPath, `{"issuer":"https://x"}`, true},
		{"discovery html", discoveryPath, `<html>login</html>`, true},
		{"valid jwks", jwksPath, `{"keys":[{"kid":"a"}]}`, false},
		{"jwks without keys", jwksPath, `{"keys":[]}`, true},
		{"jwks truncated", jwksPath, `{"keys":[{"kid":"a"}`, true},
		{"empty", jwksPath, ``, true},
		{"unknown path", "/other", `{}`, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if err := validateDocument(tc.path, []byte(tc.body)); (err != nil) != tc.wantErr {
				t.Errorf("err = %v, wantErr %v", err, tc.wantErr)
			}
		})
	}
}
