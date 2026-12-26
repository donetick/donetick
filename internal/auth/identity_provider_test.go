package auth

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"donetick.com/core/config"
)

// exchangeAndCapture runs ExchangeToken against a fake token endpoint and
// reports whether the request carried client authentication.
func exchangeAndCapture(t *testing.T, pkce, native bool, redirect string) (sentSecret bool) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Fatalf("parse form: %v", err)
		}
		_, _, hasBasic := r.BasicAuth()
		sentSecret = hasBasic || r.PostForm.Get("client_secret") != ""
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"tok","token_type":"Bearer","expires_in":3600}`))
	}))
	defer srv.Close()

	ip := NewIdentityProvider(&config.Config{OAuth2Config: config.OAuth2Config{
		ClientID:           "id",
		ClientSecret:       "secret",
		TokenURL:           srv.URL,
		RedirectURL:        "https://donetick.example.com/auth/oauth2",
		PKCE:               pkce,
		NativePublicClient: native,
	}})
	if _, err := ip.ExchangeToken(context.Background(), "code", redirect, "verifier-verifier-verifier-verifier-1234"); err != nil {
		t.Fatalf("ExchangeToken: %v", err)
	}
	return sentSecret
}

func TestExchangeTokenClientSecret(t *testing.T) {
	tests := []struct {
		name       string
		pkce       bool
		native     bool
		redirect   string
		wantSecret bool
	}{
		{"web https redirect with PKCE keeps secret", true, false, "https://donetick.example.com/auth/oauth2", true},
		{"default redirect with PKCE keeps secret", true, false, "", true},
		{"mobile custom-scheme redirect with PKCE is public client", true, true, "donetick://auth/oauth2", false},
		{"mobile custom-scheme redirect with PKCE but no flag keeps secret", true, false, "donetick://auth/oauth2", true},
		{"mobile custom-scheme redirect without PKCE keeps secret", false, false, "donetick://auth/oauth2", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := exchangeAndCapture(t, tc.pkce, tc.native, tc.redirect); got != tc.wantSecret {
				t.Errorf("client secret sent = %v, want %v", got, tc.wantSecret)
			}
		})
	}
}
