package auth_test

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bowmanjd/attache/internal/auth"
	"github.com/bowmanjd/attache/internal/config"
	"github.com/bowmanjd/attache/internal/store"
)

type mockOIDCProvider struct {
	server       *httptest.Server
	key          *rsa.PrivateKey
	kid          string
	clientID     string
	clientSecret string

	mu               sync.Mutex
	nextUsername     string
	overrideNonce    string
	issuedCodes      map[string]issuedAuthCode
	seenCodeExchange bool
	discoveryDown    bool
	discoveryCalls   int
}

type issuedAuthCode struct {
	nonce         string
	codeChallenge string
	username      string
	redirectURI   string
}

func newMockOIDC(t *testing.T, clientID, clientSecret string) *mockOIDCProvider {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("rsa.GenerateKey: %v", err)
	}
	p := &mockOIDCProvider{
		key:          key,
		kid:          "test-key-1",
		clientID:     clientID,
		clientSecret: clientSecret,
		nextUsername: "alice-oidc",
		issuedCodes:  make(map[string]issuedAuthCode),
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", p.handleDiscovery)
	mux.HandleFunc("GET /jwks", p.handleJWKS)
	mux.HandleFunc("GET /authorize", p.handleAuthorize)
	mux.HandleFunc("POST /token", p.handleToken)

	p.server = httptest.NewServer(mux)
	t.Cleanup(p.server.Close)
	return p
}

func (p *mockOIDCProvider) setNextLogin(username, overrideNonce string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.nextUsername = username
	p.overrideNonce = overrideNonce
}

func (p *mockOIDCProvider) setDiscoveryDown(down bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.discoveryDown = down
	p.discoveryCalls = 0
}

func (p *mockOIDCProvider) discoveryCallCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.discoveryCalls
}

func (p *mockOIDCProvider) handleDiscovery(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	p.discoveryCalls++
	down := p.discoveryDown
	p.mu.Unlock()
	if down {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	}
	base := p.server.URL
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"issuer":                                base,
		"authorization_endpoint":                base + "/authorize",
		"token_endpoint":                        base + "/token",
		"jwks_uri":                              base + "/jwks",
		"id_token_signing_alg_values_supported": []string{"RS256"},
		"response_types_supported":              []string{"code"},
		"subject_types_supported":               []string{"public"},
	})
}

func (p *mockOIDCProvider) handleJWKS(w http.ResponseWriter, r *http.Request) {
	n := base64.RawURLEncoding.EncodeToString(p.key.PublicKey.N.Bytes())
	e := base64.RawURLEncoding.EncodeToString(big.NewInt(int64(p.key.PublicKey.E)).Bytes())
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"keys": []map[string]any{
			{
				"kty": "RSA",
				"alg": "RS256",
				"use": "sig",
				"kid": p.kid,
				"n":   n,
				"e":   e,
			},
		},
	})
}

func (p *mockOIDCProvider) handleAuthorize(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Get("client_id") != p.clientID {
		http.Error(w, "invalid client_id", http.StatusBadRequest)
		return
	}
	if q.Get("code_challenge_method") != "S256" || q.Get("code_challenge") == "" {
		http.Error(w, "missing PKCE S256 challenge", http.StatusBadRequest)
		return
	}
	state := q.Get("state")
	nonce := q.Get("nonce")
	redirectURI := q.Get("redirect_uri")

	p.mu.Lock()
	username := p.nextUsername
	if p.overrideNonce != "" {
		nonce = p.overrideNonce
	}
	code := "code-" + username + "-" + state
	p.issuedCodes[code] = issuedAuthCode{
		nonce:         nonce,
		codeChallenge: q.Get("code_challenge"),
		username:      username,
		redirectURI:   redirectURI,
	}
	p.mu.Unlock()

	u, _ := url.Parse(redirectURI)
	vals := u.Query()
	vals.Set("code", code)
	vals.Set("state", state)
	u.RawQuery = vals.Encode()
	http.Redirect(w, r, u.String(), http.StatusFound)
}

func (p *mockOIDCProvider) handleToken(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, "bad form", http.StatusBadRequest)
		return
	}
	// Verify client credentials (either Basic auth or form body).
	cid, csec, ok := r.BasicAuth()
	if !ok {
		cid = r.FormValue("client_id")
		csec = r.FormValue("client_secret")
	}
	if cid != p.clientID || csec != p.clientSecret {
		http.Error(w, "invalid client credentials", http.StatusUnauthorized)
		return
	}

	code := r.FormValue("code")
	verifier := r.FormValue("code_verifier")

	p.mu.Lock()
	issued, exists := p.issuedCodes[code]
	delete(p.issuedCodes, code)
	p.seenCodeExchange = true
	p.mu.Unlock()

	if !exists {
		http.Error(w, "invalid code", http.StatusBadRequest)
		return
	}

	sum := sha256.Sum256([]byte(verifier))
	gotChallenge := base64.RawURLEncoding.EncodeToString(sum[:])
	if gotChallenge != issued.codeChallenge {
		http.Error(w, "PKCE verification failed", http.StatusBadRequest)
		return
	}

	now := time.Now().UTC()
	idToken := p.signJWT(map[string]any{
		"iss":                p.server.URL,
		"sub":                "sub-" + issued.username,
		"aud":                p.clientID,
		"exp":                now.Add(10 * time.Minute).Unix(),
		"iat":                now.Unix(),
		"nonce":              issued.nonce,
		"preferred_username": issued.username,
	})

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"access_token": "access-tok-" + issued.username,
		"token_type":   "Bearer",
		"expires_in":   600,
		"id_token":     idToken,
	})
}

func (p *mockOIDCProvider) signJWT(claims map[string]any) string {
	hdrJSON, _ := json.Marshal(map[string]any{
		"alg": "RS256",
		"typ": "JWT",
		"kid": p.kid,
	})
	clmJSON, _ := json.Marshal(claims)
	signingInput := base64.RawURLEncoding.EncodeToString(hdrJSON) + "." + base64.RawURLEncoding.EncodeToString(clmJSON)
	digest := sha256.Sum256([]byte(signingInput))
	sig, err := rsa.SignPKCS1v15(rand.Reader, p.key, crypto.SHA256, digest[:])
	if err != nil {
		panic(err)
	}
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig)
}

func setupOIDCTestApp(t *testing.T, nowFn func() time.Time) (*httptest.Server, *mockOIDCProvider, *store.Store, *auth.Service) {
	t.Helper()
	return setupOIDCTestAppWith(t, nowFn, newMockOIDC(t, "attache-client", "oidc-secret-xyz"))
}

func setupOIDCTestAppWith(t *testing.T, nowFn func() time.Time, oidcSrv *mockOIDCProvider) (*httptest.Server, *mockOIDCProvider, *store.Store, *auth.Service) {
	t.Helper()

	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "attache.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	rosterPath := filepath.Join(dir, "members.json")
	rosterRaw := `{
		"members": [
			{"name": "alice", "oidc_username": "alice-oidc", "display_name": "Alice"},
			{"name": "bob", "oidc_username": "bob-oidc", "display_name": "Bob"}
		]
	}`
	if err := os.WriteFile(rosterPath, []byte(rosterRaw), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg := config.Default()
	cfg.StateDir = dir
	cfg.Members.File = rosterPath
	cfg.OIDC.IssuerURL = oidcSrv.server.URL
	cfg.OIDC.ClientID = "attache-client"

	roster, err := cfg.LoadMemberRoster()
	if err != nil {
		t.Fatalf("LoadMemberRoster: %v", err)
	}

	var appSrv *httptest.Server
	var authSvc *auth.Service

	// Create server URL first so RedirectURI matches the running httptest.Server.
	mux := http.NewServeMux()
	appSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authSvc.Wrap(mux).ServeHTTP(w, r)
	}))
	t.Cleanup(appSrv.Close)

	cfg.ExternalURL = appSrv.URL
	cfg.OIDC.RedirectURI = appSrv.URL + "/auth/callback"

	authSvc, err = auth.New(context.Background(), auth.Options{
		Config:       cfg,
		Store:        st,
		Roster:       roster,
		OIDCSecret:   "oidc-secret-xyz",
		HAVoiceToken: "ha-voice-secret-token",
		Now:          nowFn,
	})
	if err != nil {
		t.Fatalf("auth.New: %v", err)
	}
	authSvc.Register(mux)

	mux.HandleFunc("GET /api/v1/me", func(w http.ResponseWriter, r *http.Request) {
		p, ok := auth.PrincipalFromContext(r.Context())
		if !ok {
			http.Error(w, "no principal", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"kind":        string(p.Kind),
			"member":      p.MemberID,
			"platform":    p.Platform,
			"auth_method": p.AuthMethod,
		})
	})
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		m, ok := auth.MemberFromContext(r.Context())
		if !ok {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		_, _ = w.Write([]byte("hello " + m))
	})
	mux.Handle("GET /api/v1/voice/status", authSvc.RequireVoice(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, _ := auth.PrincipalFromContext(r.Context())
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"speaker": p.Speaker,
		})
	})))

	return appSrv, oidcSrv, st, authSvc
}

func TestOIDCLoginSlidingSessionLogoutAndProxyHeaderRejection(t *testing.T) {
	current := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	var clockMu sync.Mutex
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return current
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		current = current.Add(d)
		clockMu.Unlock()
	}

	appSrv, oidcSrv, st, _ := setupOIDCTestApp(t, nowFn)

	// 1. Proxy identity headers must NEVER authenticate a caller.
	for _, hdr := range []string{"X-Authentik-Username", "X-Authentik-Groups", "X-Forwarded-User", "Remote-User"} {
		req, _ := http.NewRequest(http.MethodGet, appSrv.URL+"/api/v1/me", nil)
		req.Header.Set(hdr, "alice")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("proxy header %s authenticated request: status = %d, want 401", hdr, resp.StatusCode)
		}
	}

	// 2. Unauthenticated browser GET / redirects to /auth/login.
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := noRedirect.Get(appSrv.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusFound || !strings.HasPrefix(resp.Header.Get("Location"), "/auth/login") {
		t.Fatalf("unauthenticated GET / status=%d location=%q", resp.StatusCode, resp.Header.Get("Location"))
	}

	// 3. Unmapped OIDC username is refused with 403 and creates zero auth_sessions.
	unmappedJar, _ := cookiejar.New(nil)
	unmappedClient := &http.Client{Jar: unmappedJar}
	oidcSrv.setNextLogin("stranger-oidc", "")
	unmappedResp, err := unmappedClient.Get(appSrv.URL + "/auth/login")
	if err != nil {
		t.Fatal(err)
	}
	unmappedResp.Body.Close()
	if unmappedResp.StatusCode != http.StatusForbidden {
		t.Fatalf("unmapped OIDC login status = %d, want 403", unmappedResp.StatusCode)
	}
	var sessCount int
	if err := st.DB().QueryRow(`SELECT COUNT(*) FROM auth_sessions`).Scan(&sessCount); err != nil {
		t.Fatal(err)
	}
	if sessCount != 0 {
		t.Fatalf("unmapped login created %d auth_sessions, want 0", sessCount)
	}

	// 4. Nonce mismatch is refused.
	badNonceJar, _ := cookiejar.New(nil)
	badNonceClient := &http.Client{Jar: badNonceJar}
	oidcSrv.setNextLogin("alice-oidc", "wrong-nonce")
	nonceResp, err := badNonceClient.Get(appSrv.URL + "/auth/login")
	if err != nil {
		t.Fatal(err)
	}
	nonceResp.Body.Close()
	if nonceResp.StatusCode != http.StatusBadRequest && nonceResp.StatusCode != http.StatusForbidden {
		t.Fatalf("nonce mismatch status = %d, want 400/403", nonceResp.StatusCode)
	}

	// 5. Valid OIDC login sets HTTP-only SameSite=Lax cookie and authenticates as alice.
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	oidcSrv.setNextLogin("alice-oidc", "")
	loginResp, err := client.Get(appSrv.URL + "/auth/login")
	if err != nil {
		t.Fatal(err)
	}
	loginResp.Body.Close()
	if loginResp.StatusCode != http.StatusOK {
		t.Fatalf("OIDC login final status = %d, want 200", loginResp.StatusCode)
	}

	u, _ := url.Parse(appSrv.URL)
	cookies := jar.Cookies(u)
	var sessCookie *http.Cookie
	for _, c := range cookies {
		if c.Name == auth.SessionCookieName {
			sessCookie = c
		}
	}
	if sessCookie == nil || sessCookie.Value == "" {
		t.Fatalf("expected %s cookie after login, got %+v", auth.SessionCookieName, cookies)
	}

	// Verify /api/v1/me returns alice via cookie.
	meResp, err := client.Get(appSrv.URL + "/api/v1/me")
	if err != nil {
		t.Fatal(err)
	}
	var me map[string]any
	_ = json.NewDecoder(meResp.Body).Decode(&me)
	meResp.Body.Close()
	if me["member"] != "alice" || me["auth_method"] != "cookie" {
		t.Fatalf("unexpected /api/v1/me after login: %+v", me)
	}

	// Verify Set-Cookie attributes on renewal: HttpOnly and SameSite=Lax.
	var foundSetCookie bool
	for _, c := range meResp.Cookies() {
		if c.Name == auth.SessionCookieName {
			foundSetCookie = true
			if !c.HttpOnly {
				t.Errorf("session cookie must be HttpOnly")
			}
			if c.SameSite != http.SameSiteLaxMode {
				t.Errorf("session cookie SameSite = %v, want Lax", c.SameSite)
			}
		}
	}
	if !foundSetCookie {
		t.Errorf("expected sliding session renewal Set-Cookie header")
	}

	// 6. Sliding 30-day renewal: advance 20 days -> still valid and extends expiry by another 30 days.
	advance(20 * 24 * time.Hour)
	r20, err := client.Get(appSrv.URL + "/api/v1/me")
	if err != nil {
		t.Fatal(err)
	}
	r20.Body.Close()
	if r20.StatusCode != http.StatusOK {
		t.Fatalf("at day 20 status = %d, want 200", r20.StatusCode)
	}

	// Advance another 20 days (day 40 total, only 20 since last use) -> STILL valid because of sliding renewal!
	advance(20 * 24 * time.Hour)
	r40, err := client.Get(appSrv.URL + "/api/v1/me")
	if err != nil {
		t.Fatal(err)
	}
	r40.Body.Close()
	if r40.StatusCode != http.StatusOK {
		t.Fatalf("at day 40 (20 since last seen) status = %d, want 200", r40.StatusCode)
	}

	// Advance 31 days without activity -> expired (401).
	advance(31 * 24 * time.Hour)
	rExpired, err := client.Get(appSrv.URL + "/api/v1/me")
	if err != nil {
		t.Fatal(err)
	}
	rExpired.Body.Close()
	if rExpired.StatusCode != http.StatusUnauthorized {
		t.Fatalf("after 31 days idle status = %d, want 401", rExpired.StatusCode)
	}

	// 7. Re-login and POST /auth/logout deletes session so old cookie no longer works.
	oidcSrv.setNextLogin("bob-oidc", "")
	rBob, err := client.Get(appSrv.URL + "/auth/login")
	if err != nil {
		t.Fatal(err)
	}
	rBob.Body.Close()
	var savedCookie string
	for _, c := range jar.Cookies(u) {
		if c.Name == auth.SessionCookieName {
			savedCookie = c.Value
		}
	}

	logoutResp, err := client.Post(appSrv.URL+"/auth/logout", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	logoutResp.Body.Close()

	// Replay the old cookie value directly -> must be 401.
	replayReq, _ := http.NewRequest(http.MethodGet, appSrv.URL+"/api/v1/me", nil)
	replayReq.AddCookie(&http.Cookie{Name: auth.SessionCookieName, Value: savedCookie})
	replayResp, err := http.DefaultClient.Do(replayReq)
	if err != nil {
		t.Fatal(err)
	}
	replayResp.Body.Close()
	if replayResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("replayed logged-out cookie status = %d, want 401", replayResp.StatusCode)
	}
}

func TestHAVoiceTokenIsolationAndSpeakerHeader(t *testing.T) {
	appSrv, _, _, authSvc := setupOIDCTestApp(t, time.Now)

	// HA voice token must be rejected on general web and /api/v1/* endpoints.
	for _, path := range []string{"/api/v1/me", "/"} {
		req, _ := http.NewRequest(http.MethodGet, appSrv.URL+path, nil)
		req.Header.Set("Authorization", "Bearer ha-voice-secret-token")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusForbidden && resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("HA voice token on %s status = %d, want 401/403", path, resp.StatusCode)
		}
	}

	// HA voice token accepted on voice endpoint, resolving X-Attache-Speaker or defaulting to household.
	cases := []struct {
		speakerHeader string
		wantSpeaker   string
	}{
		{"", "household"},
		{"Alice", "alice"},
		{"unknown-guest", "household"},
	}
	for _, tc := range cases {
		req, _ := http.NewRequest(http.MethodGet, appSrv.URL+"/api/v1/voice/status", nil)
		req.Header.Set("Authorization", "Bearer ha-voice-secret-token")
		if tc.speakerHeader != "" {
			req.Header.Set("X-Attache-Speaker", tc.speakerHeader)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var out map[string]string
		_ = json.NewDecoder(resp.Body).Decode(&out)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || out["speaker"] != tc.wantSpeaker {
			t.Fatalf("speakerHeader=%q -> status=%d speaker=%q, want 200 %q", tc.speakerHeader, resp.StatusCode, out["speaker"], tc.wantSpeaker)
		}
	}

	// Member API token must be rejected on voice endpoint.
	_, memberSecret, err := authSvc.CreateMemberToken(context.Background(), "alice", "cli")
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodGet, appSrv.URL+"/api/v1/voice/status", nil)
	req.Header.Set("Authorization", "Bearer "+memberSecret)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("member token on voice endpoint status = %d, want 401", resp.StatusCode)
	}
}

func TestStartsAndServesSignedInMembersWhileLoginServiceIsDown(t *testing.T) {
	oidcSrv := newMockOIDC(t, "attache-client", "oidc-secret-xyz")
	oidcSrv.setDiscoveryDown(true)
	appSrv, _, st, authSvc := setupOIDCTestAppWith(t, time.Now, oidcSrv)

	get := func(client *http.Client, path string, header http.Header) (*http.Response, string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, appSrv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		for name, values := range header {
			req.Header[name] = values
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp, string(body)
	}

	if !authSvc.OIDCEnabled() {
		t.Fatal("OIDCEnabled() = false while the login service is down, want true")
	}

	now := time.Now().UTC()
	if err := st.CreateAuthSession(context.Background(), auth.HashSecret("alice-session"), "alice", now, now, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	_, token, err := authSvc.CreateMemberToken(context.Background(), "alice", "phone")
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		path   string
		header http.Header
	}{
		"session cookie": {"/", http.Header{"Cookie": {auth.SessionCookieName + "=alice-session"}}},
		"member token":   {"/api/v1/me", http.Header{"Authorization": {"Bearer " + token}}},
		"voice token":    {"/api/v1/voice/status", http.Header{"Authorization": {"Bearer ha-voice-secret-token"}}},
	} {
		if resp, body := get(http.DefaultClient, tc.path, tc.header); resp.StatusCode != http.StatusOK {
			t.Errorf("%s: status = %d, body = %q, want 200", name, resp.StatusCode, body)
		}
	}

	oidcSrv.setDiscoveryDown(true)
	resp, body := get(http.DefaultClient, "/chats/42", nil)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("sign-in status = %d, want 503", resp.StatusCode)
	}
	if !strings.Contains(body, `href="/auth/login?next=%2Fchats%2F42"`) {
		t.Errorf("sign-in page has no link that returns to the requested page:\n%s", body)
	}
	if got := oidcSrv.discoveryCallCount(); got != 3 {
		t.Errorf("one sign-in contacted the login service %d times, want 3", got)
	}

	oidcSrv.setDiscoveryDown(false)
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	for range 2 {
		if resp, body := get(client, "/auth/login", nil); resp.StatusCode != http.StatusOK || body != "hello alice" {
			t.Fatalf("sign-in after recovery: status = %d, body = %q", resp.StatusCode, body)
		}
	}
	if got := oidcSrv.discoveryCallCount(); got != 1 {
		t.Errorf("two sign-ins looked up the login service %d times, want 1", got)
	}
}
