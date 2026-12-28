package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/bowmanjd/attache/internal/config"
	"github.com/bowmanjd/attache/internal/store"
)

const (
	SessionCookieName  = "attache_session"
	oidcFlowCookieName = "attache_oidc_flow"
	SessionLifetime    = 30 * 24 * time.Hour
)

type PrincipalKind string

const (
	PrincipalMember PrincipalKind = "member"
	PrincipalBridge PrincipalKind = "bridge"
	PrincipalVoice  PrincipalKind = "voice"
)

type Principal struct {
	Kind          PrincipalKind
	MemberID      string
	Platform      string
	Speaker       string
	TokenID       string
	SessionIDHash string
	AuthMethod    string
}

type contextKey string

const principalContextKey contextKey = "attache_principal"

func WithPrincipal(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, principalContextKey, p)
}

func WithMember(ctx context.Context, memberID string) context.Context {
	return WithPrincipal(ctx, Principal{
		Kind:       PrincipalMember,
		MemberID:   memberID,
		AuthMethod: "dev",
	})
}

func PrincipalFromContext(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(principalContextKey).(Principal)
	return p, ok && p.Kind != ""
}

func MemberFromContext(ctx context.Context) (string, bool) {
	p, ok := PrincipalFromContext(ctx)
	if !ok || p.Kind != PrincipalMember || p.MemberID == "" {
		return "", false
	}
	return p.MemberID, true
}

type Options struct {
	Config       *config.Config
	Store        *store.Store
	Roster       *config.MemberRoster
	DevMember    string
	OIDCSecret   string
	HAVoiceToken string
	HTTPClient   *http.Client
	Now          func() time.Time
}

type Service struct {
	cfg          *config.Config
	store        *store.Store
	roster       *config.MemberRoster
	devMember    string
	haVoiceToken string
	now          func() time.Time
	httpClient   *http.Client
	flowHMACKey  []byte
	oidc         *oidcConnector
}

func New(ctx context.Context, opts Options) (*Service, error) {
	cfg := opts.Config
	if cfg == nil {
		cfg = config.Default()
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}

	haToken := strings.TrimSpace(opts.HAVoiceToken)
	if haToken == "" && strings.TrimSpace(cfg.Voice.TokenEnv) != "" {
		haToken = strings.TrimSpace(os.Getenv(cfg.Voice.TokenEnv))
	}

	hmacKey := make([]byte, 32)
	if _, err := rand.Read(hmacKey); err != nil {
		return nil, fmt.Errorf("generate flow hmac key: %w", err)
	}

	svc := &Service{
		cfg:          cfg,
		store:        opts.Store,
		roster:       opts.Roster,
		devMember:    strings.TrimSpace(opts.DevMember),
		haVoiceToken: haToken,
		now:          nowFn,
		httpClient:   opts.HTTPClient,
		flowHMACKey:  hmacKey,
	}

	if cfg.OIDC.IsConfigured() {
		if svc.devMember != "" {
			return nil, errors.New("--dev-member cannot be used when OIDC is configured")
		}
		if opts.Store == nil {
			return nil, errors.New("OIDC authentication requires SQLite store")
		}
		if opts.Roster == nil || len(opts.Roster.Members) == 0 {
			return nil, errors.New("OIDC authentication requires a configured private Member roster")
		}
		hasOIDCMapping := false
		for _, m := range opts.Roster.Members {
			if strings.TrimSpace(m.OIDCUsername) != "" {
				hasOIDCMapping = true
				break
			}
		}
		if !hasOIDCMapping {
			return nil, errors.New("OIDC authentication requires a private Member roster with oidc_username mappings")
		}
		oidcSecret := strings.TrimSpace(opts.OIDCSecret)
		if oidcSecret == "" && strings.TrimSpace(cfg.OIDC.ClientSecretEnv) != "" {
			oidcSecret = strings.TrimSpace(os.Getenv(cfg.OIDC.ClientSecretEnv))
		}
		connector, err := newOIDCConnector(cfg, oidcSecret, opts.HTTPClient)
		if err != nil {
			return nil, err
		}
		if _, err := connector.connect(ctx, 1); err != nil {
			slog.Warn("login service is unreachable; new sign-ins will retry it", "error", err)
		}
		svc.oidc = connector
	}

	return svc, nil
}

func (s *Service) OIDCEnabled() bool {
	return s != nil && s.oidc != nil
}

func (s *Service) Roster() *config.MemberRoster {
	if s == nil {
		return nil
	}
	return s.roster
}

func (s *Service) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /auth/login", s.handleOIDCLogin)
	mux.HandleFunc("GET /auth/callback", s.handleOIDCCallback)
	mux.HandleFunc("POST /auth/logout", s.handleLogout)
}

// Wrap enforces Attaché authentication on every non-public HTTP request.
// Proxy identity headers are never trusted; in --dev-member mode forwarding headers are rejected.
func (s *Service) Wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.devMember != "" {
			if hdr, bad := hasForbiddenDevProxyHeader(r.Header); bad {
				writeJSONError(w, http.StatusForbidden, "proxy_headers_forbidden",
					fmt.Sprintf("proxy forwarding header %q is rejected in --dev-member mode", hdr))
				return
			}
		}

		if isPublicPath(r.URL.Path) || isVoicePath(r.URL.Path) || isInternalAgentPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}

		// 1. Check Authorization: Bearer token when present.
		if bearer, hasAuth := parseBearerToken(r.Header.Get("Authorization")); hasAuth {
			if bearer == "" {
				s.writeAuthFailure(w, r, http.StatusUnauthorized, "unauthorized", "invalid authorization header")
				return
			}
			if s.matchesHAVoiceToken(bearer) {
				s.writeAuthFailure(w, r, http.StatusForbidden, "voice_token_forbidden",
					"Home Assistant voice bearer token is only accepted on voice endpoints")
				return
			}
			principal, ok := s.authenticateAPIToken(r.Context(), bearer)
			if !ok {
				s.writeAuthFailure(w, r, http.StatusUnauthorized, "unauthorized", "invalid or revoked API token")
				return
			}
			next.ServeHTTP(w, r.WithContext(WithPrincipal(r.Context(), principal)))
			return
		}

		// 2. Check HTTP-only Auth Session cookie backed by auth_sessions.
		if cookie, err := r.Cookie(SessionCookieName); err == nil && strings.TrimSpace(cookie.Value) != "" {
			if principal, ok := s.authenticateSessionCookie(r.Context(), w, r, cookie.Value); ok {
				next.ServeHTTP(w, r.WithContext(WithPrincipal(r.Context(), principal)))
				return
			}
		}

		// 3. Local development loopback fallback (--dev-member only).
		if s.devMember != "" {
			r = r.WithContext(WithPrincipal(r.Context(), Principal{
				Kind:       PrincipalMember,
				MemberID:   s.devMember,
				AuthMethod: "dev",
			}))
			next.ServeHTTP(w, r)
			return
		}

		// 4. Unauthenticated: reject API calls with 401; redirect browser GETs to /auth/login when OIDC is enabled.
		if !isAPIPath(r.URL.Path) && s.oidc != nil {
			if r.Header.Get("HX-Request") != "" {
				w.Header().Set("HX-Redirect", "/auth/login")
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if r.Method == http.MethodGet && r.URL.Path != "/ui/events" {
				target := "/auth/login"
				if nextPath := sanitizeNextPath(r.URL.RequestURI()); nextPath != "/" {
					target += "?next=" + url.QueryEscape(nextPath)
				}
				http.Redirect(w, r, target, http.StatusFound)
				return
			}
		}

		s.writeAuthFailure(w, r, http.StatusUnauthorized, "unauthorized", "authentication required")
	})
}

// RequireVoice protects voice delegation and OpenAI live speech routes so that
// only the configured ATTACHE_HA_VOICE_TOKEN bearer secret is accepted.
func (s *Service) RequireVoice(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bearer, ok := parseBearerToken(r.Header.Get("Authorization"))
		if !ok || !s.matchesHAVoiceToken(bearer) {
			writeJSONError(w, http.StatusUnauthorized, "unauthorized", "valid Home Assistant voice bearer token required")
			return
		}
		speaker := s.resolveVoiceSpeaker(r.Header.Get("X-Attache-Speaker"))
		p := Principal{
			Kind:       PrincipalVoice,
			Speaker:    speaker,
			AuthMethod: "ha_voice_token",
		}
		next.ServeHTTP(w, r.WithContext(WithPrincipal(r.Context(), p)))
	})
}

func (s *Service) resolveVoiceSpeaker(headerVal string) string {
	name := strings.TrimSpace(headerVal)
	if name == "" || strings.EqualFold(name, "household") {
		return "household"
	}
	if s.roster != nil {
		if entry, ok := s.roster.LookupMember(name); ok {
			return entry.Name
		}
	}
	return "household"
}

func (s *Service) matchesHAVoiceToken(candidate string) bool {
	if s.haVoiceToken == "" || candidate == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(candidate), []byte(s.haVoiceToken)) == 1
}

func (s *Service) authenticateAPIToken(ctx context.Context, secret string) (Principal, bool) {
	if s.store == nil {
		return Principal{}, false
	}
	tok, err := s.store.GetAPITokenByHash(ctx, HashSecret(secret))
	if err != nil || tok.RevokedAt != nil {
		return Principal{}, false
	}

	now := s.now().UTC()
	_ = s.store.TouchAPITokenLastUsed(ctx, tok.ID, now)

	switch tok.Kind {
	case "member":
		if tok.MemberID == nil || strings.TrimSpace(*tok.MemberID) == "" || strings.EqualFold(*tok.MemberID, "household") {
			return Principal{}, false
		}
		if s.roster != nil && len(s.roster.Members) > 0 && !s.roster.HasMember(*tok.MemberID) {
			return Principal{}, false
		}
		return Principal{
			Kind:       PrincipalMember,
			MemberID:   *tok.MemberID,
			TokenID:    tok.ID,
			AuthMethod: "member_token",
		}, true
	case "bridge":
		if tok.Platform == nil || strings.TrimSpace(*tok.Platform) == "" {
			return Principal{}, false
		}
		return Principal{
			Kind:       PrincipalBridge,
			Platform:   *tok.Platform,
			TokenID:    tok.ID,
			AuthMethod: "bridge_token",
		}, true
	default:
		return Principal{}, false
	}
}

func (s *Service) authenticateSessionCookie(ctx context.Context, w http.ResponseWriter, r *http.Request, rawCookie string) (Principal, bool) {
	if s.store == nil {
		return Principal{}, false
	}
	idHash := HashSecret(rawCookie)
	sess, err := s.store.GetAuthSession(ctx, idHash)
	if err != nil {
		return Principal{}, false
	}
	now := s.now().UTC()
	if !now.Before(sess.ExpiresAt) {
		_ = s.store.DeleteAuthSession(ctx, idHash)
		s.clearSessionCookie(w, r)
		return Principal{}, false
	}
	if strings.EqualFold(sess.MemberID, "household") {
		_ = s.store.DeleteAuthSession(ctx, idHash)
		s.clearSessionCookie(w, r)
		return Principal{}, false
	}
	if s.roster != nil && len(s.roster.Members) > 0 && !s.roster.HasMember(sess.MemberID) {
		_ = s.store.DeleteAuthSession(ctx, idHash)
		s.clearSessionCookie(w, r)
		return Principal{}, false
	}

	// Sliding 30-day renewal on use.
	newExpires := now.Add(SessionLifetime)
	_ = s.store.TouchAuthSession(ctx, idHash, now, newExpires)
	s.setSessionCookie(w, r, rawCookie)

	return Principal{
		Kind:          PrincipalMember,
		MemberID:      sess.MemberID,
		SessionIDHash: idHash,
		AuthMethod:    "cookie",
	}, true
}

func (s *Service) handleLogout(w http.ResponseWriter, r *http.Request) {
	if cookie, err := r.Cookie(SessionCookieName); err == nil && strings.TrimSpace(cookie.Value) != "" && s.store != nil {
		_ = s.store.DeleteAuthSession(r.Context(), HashSecret(cookie.Value))
	}
	s.clearSessionCookie(w, r)
	if r.Header.Get("HX-Request") != "" {
		w.Header().Set("HX-Redirect", "/auth/login")
		w.WriteHeader(http.StatusNoContent)
		return
	}
	http.Redirect(w, r, "/auth/login", http.StatusSeeOther)
}

func (s *Service) setSessionCookie(w http.ResponseWriter, r *http.Request, value string) {
	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookieName,
		Value:    value,
		Path:     "/",
		MaxAge:   int(SessionLifetime.Seconds()),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   s.isSecureRequest(r),
	})
}

func (s *Service) clearSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     SessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   s.isSecureRequest(r),
	})
}

func (s *Service) isSecureRequest(r *http.Request) bool {
	if r != nil && r.TLS != nil {
		return true
	}
	if s.cfg != nil && strings.HasPrefix(strings.ToLower(strings.TrimSpace(s.cfg.ExternalURL)), "https://") {
		return true
	}
	return false
}

func (s *Service) CreateMemberToken(ctx context.Context, memberID, name string) (store.APIToken, string, error) {
	return CreateMemberToken(ctx, s.store, memberID, name, s.now())
}

func (s *Service) ListMemberTokens(ctx context.Context, memberID string) ([]store.APIToken, error) {
	return s.store.ListMemberAPITokens(ctx, memberID)
}

func (s *Service) RevokeMemberToken(ctx context.Context, id, memberID string) error {
	return s.store.RevokeMemberAPIToken(ctx, id, memberID, s.now())
}

// CreateMemberToken creates a member API token and returns its plaintext secret once.
func CreateMemberToken(ctx context.Context, st *store.Store, memberID, name string, now time.Time) (store.APIToken, string, error) {
	memberID = strings.TrimSpace(memberID)
	name = strings.TrimSpace(name)
	if memberID == "" || strings.EqualFold(memberID, "household") {
		return store.APIToken{}, "", errors.New("valid member_id is required")
	}
	if name == "" {
		return store.APIToken{}, "", errors.New("token name is required")
	}
	secret, err := generateTokenSecret("att_m_")
	if err != nil {
		return store.APIToken{}, "", err
	}
	tok, err := st.CreateAPIToken(ctx, store.CreateAPITokenParams{
		TokenHash: HashSecret(secret),
		Name:      name,
		Kind:      "member",
		MemberID:  memberID,
		CreatedAt: now,
	})
	if err != nil {
		return store.APIToken{}, "", err
	}
	return tok, secret, nil
}

// CreateBridgeToken creates a platform-scoped bridge API token (CLI admin use only) and returns its plaintext secret once.
func CreateBridgeToken(ctx context.Context, st *store.Store, platform, name string, now time.Time) (store.APIToken, string, error) {
	platform = strings.TrimSpace(platform)
	name = strings.TrimSpace(name)
	if platform == "" {
		return store.APIToken{}, "", errors.New("bridge platform is required")
	}
	if name == "" {
		return store.APIToken{}, "", errors.New("token name is required")
	}
	secret, err := generateTokenSecret("att_b_")
	if err != nil {
		return store.APIToken{}, "", err
	}
	tok, err := st.CreateAPIToken(ctx, store.CreateAPITokenParams{
		TokenHash: HashSecret(secret),
		Name:      name,
		Kind:      "bridge",
		Platform:  platform,
		CreatedAt: now,
	})
	if err != nil {
		return store.APIToken{}, "", err
	}
	return tok, secret, nil
}

func HashSecret(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

func generateTokenSecret(prefix string) (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate token secret: %w", err)
	}
	return prefix + base64.RawURLEncoding.EncodeToString(b[:]), nil
}

func parseBearerToken(header string) (string, bool) {
	header = strings.TrimSpace(header)
	if header == "" {
		return "", false
	}
	parts := strings.SplitN(header, " ", 2)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return "", true
	}
	return strings.TrimSpace(parts[1]), true
}

func hasForbiddenDevProxyHeader(h http.Header) (string, bool) {
	for k := range h {
		lower := strings.ToLower(k)
		switch lower {
		case "forwarded", "x-forwarded-for", "x-forwarded-host", "x-forwarded-proto", "x-real-ip":
			return k, true
		}
		if strings.HasPrefix(lower, "x-authentik-") {
			return k, true
		}
	}
	return "", false
}

func isPublicPath(path string) bool {
	return strings.HasPrefix(path, "/static/") ||
		path == "/sw.js" ||
		path == "/auth/login" ||
		path == "/auth/callback" ||
		path == "/auth/logout"
}

func isVoicePath(path string) bool {
	return strings.HasPrefix(path, "/api/v1/voice/") ||
		path == "/v1/models" ||
		path == "/v1/chat/completions"
}

func isInternalAgentPath(path string) bool {
	return strings.HasPrefix(path, "/internal/agent/")
}

func isAPIPath(path string) bool {
	return strings.HasPrefix(path, "/api/") || strings.HasPrefix(path, "/v1/") || strings.HasPrefix(path, "/ws/")
}

func (s *Service) writeAuthFailure(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	if isAPIPath(r.URL.Path) {
		writeJSONError(w, status, code, message)
		return
	}
	http.Error(w, message, status)
}

func writeJSONError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{
			"code":    code,
			"message": message,
			"details": map[string]any{},
		},
	})
}

func sanitizeNextPath(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || !strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, "//") || strings.ContainsAny(trimmed, "\\\r\n") {
		return "/"
	}
	if strings.HasPrefix(trimmed, "/auth/") {
		return "/"
	}
	return trimmed
}
