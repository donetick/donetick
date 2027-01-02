package auth

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"

	"donetick.com/core/config"
	"golang.org/x/oauth2"
)

type IdentityProviderUserInfo struct {
	Identifier  string
	Username    string
	DisplayName string
	Email       string
	Picture     string
	Groups      []string
}

type IdentityProvider struct {
	config    *config.OAuth2Config
	isEnabled bool
}

func NewIdentityProvider(cfg *config.Config) *IdentityProvider {
	if cfg.OAuth2Config.ClientID == "" || cfg.OAuth2Config.ClientSecret == "" {
		return &IdentityProvider{isEnabled: false}
	}
	return &IdentityProvider{config: &cfg.OAuth2Config, isEnabled: true}
}

// isNativeRedirect reports whether the redirect URI uses a non-http(s) scheme,
// i.e. a custom scheme used by mobile/desktop apps.
func isNativeRedirect(redirect string) bool {
	u, err := url.Parse(redirect)
	if err != nil || u.Scheme == "" {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	return scheme != "http" && scheme != "https"
}

func (i *IdentityProvider) ExchangeToken(ctx context.Context, code string, redirectURL string, verifier string) (string, error) {
	if !i.isEnabled {
		return "", errors.New("identity provider is not enabled")
	}

	if code == "" {
		return "", errors.New("authorization code is empty")
	}

	// Use provided redirect URL if given, otherwise fall back to config
	redirect := i.config.RedirectURL
	if len(redirectURL) > 0 && redirectURL != "" {
		redirect = redirectURL
	}

	// Native apps redirect to a custom scheme (e.g. donetick://auth/oauth2) and
	// are registered as public clients with some providers (Microsoft Entra
	// rejects a client secret there with AADSTS700025). When PKCE and
	// native_public_client are enabled, authenticate those exchanges with the
	// verifier only; by default the client secret is always sent.
	clientSecret := i.config.ClientSecret
	authStyle := oauth2.AuthStyleAutoDetect
	if i.config.PKCE && i.config.NativePublicClient && isNativeRedirect(redirect) {
		clientSecret = ""
		// Send client_id in the form body only; the default auto-detect would
		// still send an HTTP Basic header with an empty secret.
		authStyle = oauth2.AuthStyleInParams
	}

	conf := &oauth2.Config{
		ClientID:     i.config.ClientID,
		ClientSecret: clientSecret,
		RedirectURL:  redirect,
		Scopes:       i.config.Scopes,
		Endpoint: oauth2.Endpoint{
			AuthURL:   i.config.AuthURL,
			TokenURL:  i.config.TokenURL,
			AuthStyle: authStyle,
		},
	}

	options := make([]oauth2.AuthCodeOption, 0)
	if i.config.PKCE {
		if verifier == "" {
			return "", errors.New("verifier is empty")
		}
		options = append(options, oauth2.VerifierOption(verifier))
	}

	token, err := conf.Exchange(ctx, code, options...)
	if err != nil {
		// Enhanced error handling for OAuth2 errors
		switch {
		case strings.Contains(err.Error(), "invalid_grant"):
			return "", errors.New("oauth2: invalid_grant - The authorization code is invalid, expired, revoked, or does not match the redirect URI")
		case strings.Contains(err.Error(), "invalid_client"):
			return "", errors.New("oauth2: invalid_client - Client authentication failed")
		case strings.Contains(err.Error(), "invalid_request"):
			return "", errors.New("oauth2: invalid_request - The request is missing a required parameter or is otherwise malformed")
		default:
			return "", err
		}
	}

	accessToken, ok := token.AccessToken, token.Valid()
	if !ok {
		return "", errors.New("access token not found or invalid")
	}

	return accessToken, nil
}

func (i *IdentityProvider) GetUserInfo(ctx context.Context, accessToken string) (*IdentityProviderUserInfo, error) {
	req, err := http.NewRequest("GET", i.config.UserInfoURL, nil)
	if err != nil {
		return nil, err
	}

	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Accept", "application/json")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var claims map[string]any
	err = json.Unmarshal(body, &claims)
	if err != nil {
		return nil, errors.New("failed to unmarshal claims")
	}
	userInfo := IdentityProviderUserInfo{}
	if val, ok := claims["sub"]; ok {
		userInfo.Identifier = val.(string)
	}
	if val, ok := claims["preferred_username"]; ok {
		userInfo.Username, _ = val.(string)
	}
	if val, ok := claims["name"]; ok {
		userInfo.DisplayName = val.(string)
	}
	if val, ok := claims["email"]; ok {
		userInfo.Email = val.(string)
	}
	if val, ok := claims["picture"]; ok {
		pictureURL := val.(string)
		isValid := isPictureURLValid(pictureURL)
		if isValid {
			userInfo.Picture = pictureURL
		}
	}
	if val, ok := claims["groups"]; ok {
		if groups, ok := val.([]interface{}); ok {
			for _, g := range groups {
				if s, ok := g.(string); ok {
					userInfo.Groups = append(userInfo.Groups, s)
				}
			}
		}
	}
	return &userInfo, nil
}

// Check if the provided URL is reachable and returns a valid image
func isPictureURLValid(url string) bool {
	resp, err := http.Get(url)
	if err != nil {
		return false
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return false
	}

	contentType := resp.Header.Get("Content-Type")
	return strings.HasPrefix(contentType, "image/")
}
