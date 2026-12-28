package auth

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"

	"github.com/bowmanjd/attache/internal/config"
)

const (
	oidcDiscoveryTries   = 3
	oidcDiscoveryTimeout = 3 * time.Second
	oidcDiscoveryPause   = 500 * time.Millisecond
)

type oidcClient struct {
	provider *oidc.Provider
	verifier *oidc.IDTokenVerifier
	oauth2   oauth2.Config
}

// oidcConnector looks up the login service's addresses when they are first needed,
// so Attaché can start and keep running while the login service is down.
type oidcConnector struct {
	issuer     string
	oauth2     oauth2.Config
	httpClient *http.Client
	client     atomic.Pointer[oidcClient]
}

type oidcFlowPayload struct {
	State    string `json:"state"`
	Nonce    string `json:"nonce"`
	Verifier string `json:"verifier"`
	Next     string `json:"next"`
}

func newOIDCConnector(cfg *config.Config, clientSecret string, httpClient *http.Client) (*oidcConnector, error) {
	issuer := strings.TrimSpace(cfg.OIDC.IssuerURL)
	clientID := strings.TrimSpace(cfg.OIDC.ClientID)
	if issuer == "" || clientID == "" {
		return nil, errors.New("oidc.issuer_url and oidc.client_id are required")
	}

	redirectURI := strings.TrimSpace(cfg.OIDC.RedirectURI)
	if redirectURI == "" && strings.TrimSpace(cfg.ExternalURL) != "" {
		redirectURI = strings.TrimRight(strings.TrimSpace(cfg.ExternalURL), "/") + "/auth/callback"
	}
	if redirectURI == "" {
		return nil, errors.New("oidc.redirect_uri or external_url is required when OIDC is configured")
	}

	scopes := cfg.OIDC.Scopes
	if len(scopes) == 0 {
		scopes = []string{oidc.ScopeOpenID, "profile", "email"}
	}

	return &oidcConnector{
		issuer:     issuer,
		httpClient: httpClient,
		oauth2: oauth2.Config{
			ClientID:     clientID,
			ClientSecret: clientSecret,
			RedirectURL:  redirectURI,
			Scopes:       scopes,
		},
	}, nil
}

// connect returns the client found earlier, or tries up to the given number of times to find it.
func (c *oidcConnector) connect(ctx context.Context, tries int) (*oidcClient, error) {
	var lastErr error
	for try := range tries {
		if client := c.client.Load(); client != nil {
			return client, nil
		}
		if try > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(oidcDiscoveryPause):
			}
		}
		client, err := c.discover(ctx)
		if err == nil {
			c.client.Store(client)
			return client, nil
		}
		lastErr = err
	}
	return nil, lastErr
}

func (c *oidcConnector) discover(ctx context.Context) (*oidcClient, error) {
	ctx, cancel := context.WithTimeout(ctx, oidcDiscoveryTimeout)
	defer cancel()
	if c.httpClient != nil {
		ctx = oidc.ClientContext(ctx, c.httpClient)
	}
	provider, err := oidc.NewProvider(ctx, c.issuer)
	if err != nil {
		return nil, fmt.Errorf("discover OIDC provider %s: %w", c.issuer, err)
	}
	oauthCfg := c.oauth2
	oauthCfg.Endpoint = provider.Endpoint()
	return &oidcClient{
		provider: provider,
		verifier: provider.Verifier(&oidc.Config{ClientID: oauthCfg.ClientID}),
		oauth2:   oauthCfg,
	}, nil
}

var loginUnavailablePage = template.Must(template.New("login-unavailable").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="color-scheme" content="light dark">
<title>Sign-in unavailable · Attaché</title>
</head>
<body>
<h1>Sign-in is unavailable right now</h1>
<p>Attaché is running, but the login service is not answering. Devices that are already signed in still work.</p>
<p><a href="{{.}}">Try again</a></p>
</body>
</html>
`))

func writeLoginUnavailable(w http.ResponseWriter, nextPath string) {
	retryURL := "/auth/login"
	if nextPath != "/" {
		retryURL += "?next=" + url.QueryEscape(nextPath)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusServiceUnavailable)
	_ = loginUnavailablePage.Execute(w, retryURL)
}

func (s *Service) handleOIDCLogin(w http.ResponseWriter, r *http.Request) {
	if s.oidc == nil {
		http.Error(w, "OIDC login is not configured", http.StatusNotFound)
		return
	}

	nextPath := sanitizeNextPath(r.URL.Query().Get("next"))
	client, err := s.oidc.connect(r.Context(), oidcDiscoveryTries)
	if err != nil {
		slog.Warn("login service is unreachable; sign-in refused", "error", err)
		writeLoginUnavailable(w, nextPath)
		return
	}

	state, err := randomURLToken(24)
	if err != nil {
		http.Error(w, "failed to generate login state", http.StatusInternalServerError)
		return
	}
	nonce, err := randomURLToken(24)
	if err != nil {
		http.Error(w, "failed to generate login nonce", http.StatusInternalServerError)
		return
	}
	verifier := oauth2.GenerateVerifier()

	signedFlow, err := s.encodeFlowCookie(oidcFlowPayload{
		State:    state,
		Nonce:    nonce,
		Verifier: verifier,
		Next:     nextPath,
	})
	if err != nil {
		http.Error(w, "failed to prepare login flow", http.StatusInternalServerError)
		return
	}

	http.SetCookie(w, &http.Cookie{
		Name:     oidcFlowCookieName,
		Value:    signedFlow,
		Path:     "/auth",
		MaxAge:   600,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   s.isSecureRequest(r),
	})

	authURL := client.oauth2.AuthCodeURL(
		state,
		oidc.Nonce(nonce),
		oauth2.S256ChallengeOption(verifier),
	)
	http.Redirect(w, r, authURL, http.StatusFound)
}

func (s *Service) handleOIDCCallback(w http.ResponseWriter, r *http.Request) {
	if s.oidc == nil {
		http.Error(w, "OIDC login is not configured", http.StatusNotFound)
		return
	}

	// Always clear the one-time flow cookie.
	http.SetCookie(w, &http.Cookie{
		Name:     oidcFlowCookieName,
		Value:    "",
		Path:     "/auth",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   s.isSecureRequest(r),
	})

	if errParam := strings.TrimSpace(r.URL.Query().Get("error")); errParam != "" {
		http.Error(w, "login cancelled or refused by identity provider", http.StatusForbidden)
		return
	}

	flowCookie, err := r.Cookie(oidcFlowCookieName)
	if err != nil || flowCookie.Value == "" {
		http.Error(w, "missing login state cookie", http.StatusBadRequest)
		return
	}
	flow, err := s.decodeFlowCookie(flowCookie.Value)
	if err != nil {
		http.Error(w, "invalid login state cookie", http.StatusBadRequest)
		return
	}

	gotState := r.URL.Query().Get("state")
	if subtle.ConstantTimeCompare([]byte(gotState), []byte(flow.State)) != 1 {
		http.Error(w, "OIDC state mismatch", http.StatusBadRequest)
		return
	}

	code := strings.TrimSpace(r.URL.Query().Get("code"))
	if code == "" {
		http.Error(w, "missing authorization code", http.StatusBadRequest)
		return
	}

	client, err := s.oidc.connect(r.Context(), oidcDiscoveryTries)
	if err != nil {
		slog.Warn("login service is unreachable; sign-in refused", "error", err)
		writeLoginUnavailable(w, sanitizeNextPath(flow.Next))
		return
	}

	ctx := r.Context()
	if s.httpClient != nil {
		ctx = context.WithValue(ctx, oauth2.HTTPClient, s.httpClient)
		ctx = oidc.ClientContext(ctx, s.httpClient)
	}

	token, err := client.oauth2.Exchange(ctx, code, oauth2.VerifierOption(flow.Verifier))
	if err != nil {
		http.Error(w, "failed to exchange OIDC authorization code", http.StatusUnauthorized)
		return
	}

	rawIDToken, ok := token.Extra("id_token").(string)
	if !ok || rawIDToken == "" {
		http.Error(w, "OIDC provider did not return an ID token", http.StatusUnauthorized)
		return
	}

	idToken, err := client.verifier.Verify(ctx, rawIDToken)
	if err != nil {
		http.Error(w, "invalid OIDC ID token", http.StatusUnauthorized)
		return
	}

	if subtle.ConstantTimeCompare([]byte(idToken.Nonce), []byte(flow.Nonce)) != 1 {
		http.Error(w, "OIDC nonce mismatch", http.StatusBadRequest)
		return
	}

	var claims struct {
		PreferredUsername string `json:"preferred_username"`
		Username          string `json:"username"`
	}
	if err := idToken.Claims(&claims); err != nil {
		http.Error(w, "failed to read OIDC claims", http.StatusUnauthorized)
		return
	}

	oidcUsername := strings.TrimSpace(claims.PreferredUsername)
	if oidcUsername == "" {
		oidcUsername = strings.TrimSpace(claims.Username)
	}
	if oidcUsername == "" {
		if userInfo, err := client.provider.UserInfo(ctx, oauth2.StaticTokenSource(token)); err == nil {
			var uiClaims struct {
				PreferredUsername string `json:"preferred_username"`
				Username          string `json:"username"`
			}
			if err := userInfo.Claims(&uiClaims); err == nil {
				oidcUsername = strings.TrimSpace(uiClaims.PreferredUsername)
				if oidcUsername == "" {
					oidcUsername = strings.TrimSpace(uiClaims.Username)
				}
			}
		}
	}

	member, mapped := s.roster.LookupOIDCUsername(oidcUsername)
	if !mapped {
		http.Error(w, "your account is not mapped to an Attaché Member", http.StatusForbidden)
		return
	}

	sessionSecret, err := randomURLToken(32)
	if err != nil {
		http.Error(w, "failed to create auth session", http.StatusInternalServerError)
		return
	}
	now := s.now().UTC()
	if err := s.store.CreateAuthSession(r.Context(), HashSecret(sessionSecret), member.Name, now, now, now.Add(SessionLifetime)); err != nil {
		http.Error(w, "failed to persist auth session", http.StatusInternalServerError)
		return
	}

	s.setSessionCookie(w, r, sessionSecret)
	http.Redirect(w, r, sanitizeNextPath(flow.Next), http.StatusSeeOther)
}

func (s *Service) encodeFlowCookie(payload oidcFlowPayload) (string, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	enc := base64.RawURLEncoding.EncodeToString(raw)
	mac := hmac.New(sha256.New, s.flowHMACKey)
	_, _ = mac.Write([]byte(enc))
	sig := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	return enc + "." + sig, nil
}

func (s *Service) decodeFlowCookie(val string) (oidcFlowPayload, error) {
	enc, sig, ok := strings.Cut(val, ".")
	if !ok || enc == "" || sig == "" {
		return oidcFlowPayload{}, errors.New("malformed flow cookie")
	}
	mac := hmac.New(sha256.New, s.flowHMACKey)
	_, _ = mac.Write([]byte(enc))
	expected := base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
	if subtle.ConstantTimeCompare([]byte(sig), []byte(expected)) != 1 {
		return oidcFlowPayload{}, errors.New("invalid flow cookie signature")
	}
	raw, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil {
		return oidcFlowPayload{}, err
	}
	var payload oidcFlowPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return oidcFlowPayload{}, err
	}
	return payload, nil
}

func randomURLToken(numBytes int) (string, error) {
	b := make([]byte, numBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
