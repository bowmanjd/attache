package httpapi_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bowmanjd/attache/internal/agent"
	"github.com/bowmanjd/attache/internal/agent/fakepi"
	"github.com/bowmanjd/attache/internal/auth"
	"github.com/bowmanjd/attache/internal/chat"
	"github.com/bowmanjd/attache/internal/config"
	"github.com/bowmanjd/attache/internal/events"
	"github.com/bowmanjd/attache/internal/httpapi"
	"github.com/bowmanjd/attache/internal/push"
	"github.com/bowmanjd/attache/internal/store"
)

type apiPushDevice struct {
	label      string
	path       string
	privKey    *ecdh.PrivateKey
	pubBytes   []byte
	authSecret []byte
	p256dhB64  string
	authB64    string
}

func newAPIPushDevice(t *testing.T, label, path string) *apiPushDevice {
	t.Helper()
	priv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	authSecret := make([]byte, 16)
	if _, err := rand.Read(authSecret); err != nil {
		t.Fatal(err)
	}
	pubBytes := priv.PublicKey().Bytes()
	return &apiPushDevice{
		label:      label,
		path:       path,
		privKey:    priv,
		pubBytes:   pubBytes,
		authSecret: authSecret,
		p256dhB64:  base64.RawURLEncoding.EncodeToString(pubBytes),
		authB64:    base64.RawURLEncoding.EncodeToString(authSecret),
	}
}

type apiCapturedPush struct {
	Path            string
	Authorization   string
	ContentEncoding string
	Payload         push.Payload
}

type apiMockPushServer struct {
	server   *httptest.Server
	mu       sync.Mutex
	devices  map[string]*apiPushDevice
	statuses map[string]int
	vapidPub string
	ch       chan apiCapturedPush
}

func newAPIMockPushServer(t *testing.T) *apiMockPushServer {
	t.Helper()
	m := &apiMockPushServer{
		devices:  make(map[string]*apiPushDevice),
		statuses: make(map[string]int),
		ch:       make(chan apiCapturedPush, 64),
	}
	m.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		m.mu.Lock()
		dev := m.devices[r.URL.Path]
		status := m.statuses[r.URL.Path]
		vapidPub := m.vapidPub
		m.mu.Unlock()
		if status == 0 {
			status = http.StatusCreated
		}

		cp := apiCapturedPush{
			Path:            r.URL.Path,
			Authorization:   r.Header.Get("Authorization"),
			ContentEncoding: r.Header.Get("Content-Encoding"),
		}
		if dev != nil && status >= 200 && status < 300 {
			if err := verifyTestVAPID(cp.Authorization, vapidPub, m.server.URL); err != nil {
				t.Errorf("VAPID header check failed for %s: %v", r.URL.Path, err)
			}
			plain, err := decryptTestPushBody(dev, raw)
			if err != nil {
				t.Errorf("decrypt push body failed for %s: %v", r.URL.Path, err)
			} else if err := json.Unmarshal(plain, &cp.Payload); err != nil {
				t.Errorf("unmarshal push payload failed: %v", err)
			}
		}
		w.WriteHeader(status)
		m.ch <- cp
	}))
	t.Cleanup(m.server.Close)
	return m
}

func (m *apiMockPushServer) addDevice(dev *apiPushDevice) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.devices[dev.path] = dev
	return m.server.URL + dev.path
}

func (m *apiMockPushServer) setStatus(path string, status int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.statuses[path] = status
}

func (m *apiMockPushServer) setVAPID(pub string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.vapidPub = pub
}

func (m *apiMockPushServer) expectCount(t *testing.T, n int) []apiCapturedPush {
	t.Helper()
	out := make([]apiCapturedPush, 0, n)
	deadline := time.After(4 * time.Second)
	for len(out) < n {
		select {
		case item := <-m.ch:
			out = append(out, item)
		case <-deadline:
			t.Fatalf("timed out waiting for %d push notifications, got %d (%+v)", n, len(out), out)
		}
	}
	return out
}

func (m *apiMockPushServer) expectNone(t *testing.T, wait time.Duration) {
	t.Helper()
	select {
	case item := <-m.ch:
		t.Fatalf("expected no push notification, got %+v", item)
	case <-time.After(wait):
	}
}

func TestPushHTTPAPIAndEndToEndDelivery(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.StateDir = dir

	rosterPath := filepath.Join(dir, "members.json")
	rawRoster, _ := json.Marshal(map[string]any{
		"members": []map[string]any{
			{"name": "alice", "oidc_username": "alice", "display_name": "Alice"},
			{"name": "bob", "oidc_username": "bob", "display_name": "Bob"},
		},
	})
	if err := os.WriteFile(rosterPath, rawRoster, 0o600); err != nil {
		t.Fatal(err)
	}
	roster, err := config.LoadMemberRosterFile(rosterPath)
	if err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	hub := events.NewHub(128)
	mockPush := newAPIMockPushServer(t)
	pushSvc, err := push.New(context.Background(), push.Options{
		Store:      st,
		Hub:        hub,
		HTTPClient: mockPush.server.Client(),
		Subscriber: "attache@example.com",
	})
	if err != nil {
		t.Fatalf("push.New: %v", err)
	}

	chatSvc := chat.NewService(cfg, st, nil, hub)
	chatSvc.SetRoster(roster)
	chatSvc.SetPushService(pushSvc)

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	mgr := agent.NewManager(agent.ManagerConfig{
		Binary:        exe,
		SessionsDir:   cfg.SessionsDir(),
		IdleTimeout:   5 * time.Minute,
		ShutdownGrace: 2 * time.Second,
		ExtraEnv:      []string{fakepi.EnvHelperMode + "=1"},
		OnEvent:       chatSvc.HandleAgentEvent,
	})
	chatSvc.SetAgentManager(mgr)

	authSvc, err := auth.New(context.Background(), auth.Options{
		Config: cfg,
		Store:  st,
		Roster: roster,
	})
	if err != nil {
		t.Fatal(err)
	}
	_, aliceTok, err := authSvc.CreateMemberToken(context.Background(), "alice", "alice-cli")
	if err != nil {
		t.Fatal(err)
	}
	_, bobTok, err := authSvc.CreateMemberToken(context.Background(), "bob", "bob-cli")
	if err != nil {
		t.Fatal(err)
	}

	api := httpapi.New(httpapi.Options{
		Auth:           authSvc,
		Chat:           chatSvc,
		Hub:            hub,
		Push:           pushSvc,
		AgentCallbacks: mgr,
	})
	mux := http.NewServeMux()
	authSvc.Register(mux)
	api.Register(mux)
	srv := httptest.NewServer(api.Wrap(mux))

	t.Cleanup(func() {
		srv.Close()
		hub.Close()
		chatSvc.Close()
		_ = mgr.Shutdown(context.Background())
		_ = st.Close()
	})

	doJSON := func(tok, method, path string, payload any) (int, []byte) {
		t.Helper()
		var body io.Reader
		if payload != nil {
			b, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			body = bytes.NewReader(b)
		}
		req, err := http.NewRequest(method, srv.URL+path, body)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, raw
	}

	// 1. Fetch VAPID public key.
	code, raw := doJSON(aliceTok, http.MethodGet, "/api/v1/push/vapid-key", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/v1/push/vapid-key = %d %s", code, string(raw))
	}
	var vapidResp struct {
		PublicKey string `json:"public_key"`
	}
	if err := json.Unmarshal(raw, &vapidResp); err != nil || vapidResp.PublicKey == "" {
		t.Fatalf("invalid vapid-key response: %s", string(raw))
	}
	mockPush.setVAPID(vapidResp.PublicKey)

	// 2. Register subscriptions for Alice (laptop + phone) and Bob (phone).
	aliceLaptop := newAPIPushDevice(t, "Alice Laptop", "/alice/laptop")
	alicePhone := newAPIPushDevice(t, "Alice Phone", "/alice/phone")
	bobPhone := newAPIPushDevice(t, "Bob Phone", "/bob/phone")

	registerSub := func(tok string, dev *apiPushDevice) store.PushSubscription {
		t.Helper()
		c, b := doJSON(tok, http.MethodPost, "/api/v1/push/subscriptions", map[string]any{
			"label":    dev.label,
			"endpoint": mockPush.addDevice(dev),
			"p256dh":   dev.p256dhB64,
			"auth":     dev.authB64,
		})
		if c != http.StatusCreated {
			t.Fatalf("POST /api/v1/push/subscriptions = %d %s", c, string(b))
		}
		var sub store.PushSubscription
		if err := json.Unmarshal(b, &sub); err != nil || sub.ID == "" {
			t.Fatalf("decode subscription: %s", string(b))
		}
		return sub
	}

	aliceLaptopSub := registerSub(aliceTok, aliceLaptop)
	alicePhoneSub := registerSub(aliceTok, alicePhone)
	bobPhoneSub := registerSub(bobTok, bobPhone)
	_ = alicePhoneSub

	// List subscriptions is scoped to caller.
	code, raw = doJSON(aliceTok, http.MethodGet, "/api/v1/push/subscriptions", nil)
	if code != http.StatusOK {
		t.Fatalf("GET /api/v1/push/subscriptions = %d %s", code, string(raw))
	}
	var listResp struct {
		Subscriptions []store.PushSubscription `json:"subscriptions"`
	}
	if err := json.Unmarshal(raw, &listResp); err != nil || len(listResp.Subscriptions) != 2 {
		t.Fatalf("alice subscriptions = %s", string(raw))
	}
	// Bob cannot delete Alice's subscription.
	code, _ = doJSON(bobTok, http.MethodDelete, "/api/v1/push/subscriptions/"+aliceLaptopSub.ID, nil)
	if code != http.StatusNotFound {
		t.Fatalf("bob deleting alice subscription = %d, want 404", code)
	}

	// 3. Create Conversation and add Bob -> Bob receives participant-added push.
	code, raw = doJSON(aliceTok, http.MethodPost, "/api/v1/conversations", map[string]any{
		"title": "Weekend Plans",
	})
	if code != http.StatusCreated {
		t.Fatalf("create conv = %d %s", code, string(raw))
	}
	var conv store.Conversation
	_ = json.Unmarshal(raw, &conv)

	code, raw = doJSON(aliceTok, http.MethodPost, "/api/v1/conversations/"+conv.ID+"/participants", map[string]any{
		"members": []string{"bob"},
	})
	if code != http.StatusOK {
		t.Fatalf("add participant = %d %s", code, string(raw))
	}
	pushes := mockPush.expectCount(t, 1)
	if pushes[0].Path != "/bob/phone" || pushes[0].Payload.Kind != push.KindParticipantAdded {
		t.Fatalf("unexpected participant added push: %+v", pushes[0])
	}

	// 4. Open SSE stream for Alice's laptop visibly viewing conv -> active-tab suppression skips laptop only!
	sseCtx, sseCancel := context.WithCancel(context.Background())
	sseReq, err := http.NewRequestWithContext(sseCtx, http.MethodGet, srv.URL+"/api/v1/events?conversation_id="+conv.ID+"&visible=1", nil)
	if err != nil {
		t.Fatal(err)
	}
	sseReq.Header.Set("Authorization", "Bearer "+aliceTok)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatal(err)
	}
	streamID := readConnectedStreamID(t, sseResp.Body)

	// Bind push_subscription_id via POST /api/v1/presence without reconnecting SSE.
	code, raw = doJSON(aliceTok, http.MethodPost, "/api/v1/presence", map[string]any{
		"stream_id":            streamID,
		"conversation_id":      conv.ID,
		"visible":              true,
		"push_subscription_id": aliceLaptopSub.ID,
	})
	if code != http.StatusOK {
		t.Fatalf("POST /api/v1/presence = %d %s", code, string(raw))
	}

	// Bob sends a quiet group message -> Alice's phone gets it, Alice's laptop is suppressed, Bob never gets his own message.
	code, raw = doJSON(bobTok, http.MethodPost, "/api/v1/conversations/"+conv.ID+"/messages", map[string]any{
		"body":    "Let's hike on Saturday morning!",
		"trigger": "never",
	})
	if code != http.StatusCreated {
		t.Fatalf("bob send message = %d %s", code, string(raw))
	}
	pushes = mockPush.expectCount(t, 1)
	if pushes[0].Path != "/alice/phone" || pushes[0].Payload.Sender != "Bob" {
		t.Fatalf("expected ONLY /alice/phone to receive Bob's group message, got %+v", pushes[0])
	}
	mockPush.expectNone(t, 150*time.Millisecond)

	// Close Alice's laptop SSE stream.
	sseCancel()
	_ = sseResp.Body.Close()

	// 5. Alice mutes the Conversation via PUT /api/v1/conversations/{id}/mute.
	code, raw = doJSON(aliceTok, http.MethodPut, "/api/v1/conversations/"+conv.ID+"/mute", map[string]any{
		"muted": true,
	})
	if code != http.StatusOK || !strings.Contains(string(raw), `"muted":true`) {
		t.Fatalf("PUT mute = %d %s", code, string(raw))
	}
	// Bob sends a message triggering Atty -> Alice receives 0 pushes (muted), Bob receives Atty's answer push, Alice's unread count still increments!
	code, raw = doJSON(bobTok, http.MethodPost, "/api/v1/conversations/"+conv.ID+"/messages", map[string]any{
		"body":    "@atty check weather for Saturday",
		"trigger": "always",
	})
	if code != http.StatusCreated {
		t.Fatalf("bob trigger atty = %d %s", code, string(raw))
	}
	pushes = mockPush.expectCount(t, 1)
	if pushes[0].Path != "/bob/phone" || pushes[0].Payload.Kind != push.KindAgentAnswer || pushes[0].Payload.Sender != "Atty" {
		t.Fatalf("expected ONLY /bob/phone Atty answer while Alice is muted, got %+v", pushes[0])
	}
	mockPush.expectNone(t, 150*time.Millisecond)

	// Verify Alice's unread count was unaffected by mute.
	code, raw = doJSON(aliceTok, http.MethodGet, "/api/v1/conversations/"+conv.ID, nil)
	if code != http.StatusOK {
		t.Fatalf("GET conv = %d %s", code, string(raw))
	}
	var aliceConv store.Conversation
	_ = json.Unmarshal(raw, &aliceConv)
	if !aliceConv.Muted || aliceConv.UnreadCount < 2 {
		t.Fatalf("expected muted=true and unread>=2, got muted=%v unread=%d", aliceConv.Muted, aliceConv.UnreadCount)
	}

	// 6. HTTP 410 Gone cleans up Bob's subscription automatically.
	mockPush.setStatus("/bob/phone", http.StatusGone)
	_, err = chatSvc.NotifyBrowserHelpRequest(context.Background(), conv.ID, "Atty needs you to sign in to trails.example.")
	if err != nil {
		t.Fatalf("NotifyBrowserHelpRequest: %v", err)
	}
	_ = mockPush.expectCount(t, 1)

	// Poll briefly until the background cleanup completes.
	deadline := time.Now().Add(2 * time.Second)
	for {
		code, raw = doJSON(bobTok, http.MethodGet, "/api/v1/push/subscriptions", nil)
		if code == http.StatusOK && strings.Contains(string(raw), `"subscriptions":[]`) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("expected 410 subscription %s to be cleaned up, got %s", bobPhoneSub.ID, string(raw))
		}
		time.Sleep(25 * time.Millisecond)
	}
}

func TestPushVoiceSilenceAndValidationOverHTTP(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.StateDir = dir
	roster, err := config.NewStaticMemberRoster([]string{"alice", "bob"})
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(cfg.DBPath())
	if err != nil {
		t.Fatal(err)
	}
	hub := events.NewHub(64)
	mockPush := newAPIMockPushServer(t)
	pushSvc, err := push.New(context.Background(), push.Options{
		Store:      st,
		Hub:        hub,
		HTTPClient: mockPush.server.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	mockPush.setVAPID(pushSvc.PublicKey())

	chatSvc := chat.NewService(cfg, st, nil, hub)
	chatSvc.SetRoster(roster)
	chatSvc.SetPushService(pushSvc)

	authSvc, err := auth.New(context.Background(), auth.Options{
		Config:       cfg,
		Store:        st,
		Roster:       roster,
		HAVoiceToken: "ha-secret-token",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, aliceTok, _ := authSvc.CreateMemberToken(context.Background(), "alice", "alice")
	_, bobTok, _ := authSvc.CreateMemberToken(context.Background(), "bob", "bob")
	_, bridgeTok, _ := auth.CreateBridgeToken(context.Background(), st, "discord", "bridge", time.Now())

	api := httpapi.New(httpapi.Options{Auth: authSvc, Chat: chatSvc, Hub: hub, Push: pushSvc})
	mux := http.NewServeMux()
	authSvc.Register(mux)
	api.Register(mux)
	srv := httptest.NewServer(api.Wrap(mux))
	t.Cleanup(func() {
		srv.Close()
		hub.Close()
		chatSvc.Close()
		_ = st.Close()
	})

	doReq := func(tok, method, path string, body string) int {
		t.Helper()
		req, err := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		return resp.StatusCode
	}

	// Bridge and HA voice tokens cannot access push endpoints.
	for _, tok := range []string{bridgeTok, "ha-secret-token"} {
		if code := doReq(tok, http.MethodGet, "/api/v1/push/vapid-key", ""); code != http.StatusForbidden {
			t.Fatalf("GET vapid-key with non-member token = %d, want 403", code)
		}
		if code := doReq(tok, http.MethodGet, "/api/v1/push/subscriptions", ""); code != http.StatusForbidden {
			t.Fatalf("GET subscriptions with non-member token = %d, want 403", code)
		}
	}

	// Invalid push subscription payload returns 400.
	if code := doReq(aliceTok, http.MethodPost, "/api/v1/push/subscriptions", `{"endpoint":"ftp://bad","p256dh":"x","auth":"y"}`); code != http.StatusBadRequest {
		t.Fatalf("invalid endpoint = %d, want 400", code)
	}
	if code := doReq(aliceTok, http.MethodPost, "/api/v1/push/subscriptions", `{"endpoint":"https://ok.example/sub"}`); code != http.StatusBadRequest {
		t.Fatalf("missing keys = %d, want 400", code)
	}

	// Register devices for Alice and Bob.
	aliceDev := newAPIPushDevice(t, "Alice Phone", "/alice/vphone")
	bobDev := newAPIPushDevice(t, "Bob Phone", "/bob/vphone")
	for _, pair := range []struct {
		tok string
		dev *apiPushDevice
	}{{aliceTok, aliceDev}, {bobTok, bobDev}} {
		payload, _ := json.Marshal(map[string]any{
			"label":    pair.dev.label,
			"endpoint": mockPush.addDevice(pair.dev),
			"keys": map[string]string{
				"p256dh": pair.dev.p256dhB64,
				"auth":   pair.dev.authB64,
			},
		})
		if code := doReq(pair.tok, http.MethodPost, "/api/v1/push/subscriptions", string(payload)); code != http.StatusCreated {
			t.Fatalf("nested keys subscribe = %d, want 201", code)
		}
	}

	// Create voice_live household and member-owned Conversations.
	hhVoice, err := st.CreateConversation(context.Background(), store.CreateConversationParams{
		Owner:        "household",
		Title:        "Kitchen Live",
		Origin:       "voice_live",
		Participants: []string{"alice", "bob"},
	})
	if err != nil {
		t.Fatal(err)
	}
	memberVoice, err := st.CreateConversation(context.Background(), store.CreateConversationParams{
		Owner:        "alice",
		Title:        "Alice Delegation",
		Origin:       "voice_delegation",
		Participants: []string{"alice", "bob"},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Continuing to chat in web/API inside a voice Conversation sends zero notifications.
	if code := doReq(bobTok, http.MethodPost, "/api/v1/conversations/"+memberVoice.ID+"/messages", `{"body":"typing from web","trigger":"never"}`); code != http.StatusCreated {
		t.Fatalf("voice follow-up message = %d, want 201", code)
	}
	if _, err := chatSvc.NotifyBrowserHelpRequest(context.Background(), hhVoice.ID, "Household sign in"); err != nil {
		t.Fatal(err)
	}
	mockPush.expectNone(t, 150*time.Millisecond)

	// Member-owned voice Conversation browser help notifies ONLY Alice.
	if _, err := chatSvc.NotifyBrowserHelpRequest(context.Background(), memberVoice.ID, "Atty needs you to sign in to library.example."); err != nil {
		t.Fatal(err)
	}
	got := mockPush.expectCount(t, 1)
	if got[0].Path != "/alice/vphone" || got[0].Payload.Kind != push.KindBrowserHelpRequest {
		t.Fatalf("member voice browser help = %+v, want /alice/vphone", got[0])
	}
	mockPush.expectNone(t, 150*time.Millisecond)

	// Missing muted field on PUT mute returns 400.
	if code := doReq(aliceTok, http.MethodPut, "/api/v1/conversations/"+memberVoice.ID+"/mute", `{}`); code != http.StatusBadRequest {
		t.Fatalf("missing muted field = %d, want 400", code)
	}
}

func readConnectedStreamID(t *testing.T, r io.Reader) string {
	t.Helper()
	br := bufio.NewReader(r)
	var eventName string
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatalf("read SSE connected: %v", err)
		}
		line = strings.TrimRight(line, "\r\n")
		if strings.HasPrefix(line, "event:") {
			eventName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		} else if strings.HasPrefix(line, "data:") && eventName == "connected" {
			dataStr := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			var payload struct {
				StreamID string `json:"stream_id"`
			}
			if err := json.Unmarshal([]byte(dataStr), &payload); err != nil {
				t.Fatalf("parse connected data %q: %v", dataStr, err)
			}
			return payload.StreamID
		}
	}
}

func decryptTestPushBody(dev *apiPushDevice, body []byte) ([]byte, error) {
	if len(body) < 21 {
		return nil, fmt.Errorf("body too short: %d", len(body))
	}
	salt := body[:16]
	_ = binary.BigEndian.Uint32(body[16:20])
	idLen := int(body[20])
	serverPubBytes := body[21 : 21+idLen]
	ciphertext := body[21+idLen:]

	serverPub, err := ecdh.P256().NewPublicKey(serverPubBytes)
	if err != nil {
		return nil, err
	}
	shared, err := dev.privKey.ECDH(serverPub)
	if err != nil {
		return nil, err
	}
	var info bytes.Buffer
	info.WriteString("WebPush: info\x00")
	info.Write(dev.pubBytes)
	info.Write(serverPubBytes)

	ikm, err := hkdf.Key(sha256.New, shared, dev.authSecret, info.String(), 32)
	if err != nil {
		return nil, err
	}
	cek, err := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: aes128gcm\x00", 16)
	if err != nil {
		return nil, err
	}
	nonce, err := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: nonce\x00", 12)
	if err != nil {
		return nil, err
	}
	blk, err := aes.NewCipher(cek)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(blk)
	if err != nil {
		return nil, err
	}
	padded, err := gcm.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return nil, err
	}
	trimmed := bytes.TrimRight(padded, "\x00")
	if len(trimmed) == 0 || trimmed[len(trimmed)-1] != 0x02 {
		return nil, fmt.Errorf("missing delimiter")
	}
	return trimmed[:len(trimmed)-1], nil
}

func verifyTestVAPID(authHeader, wantPub, wantAud string) error {
	if !strings.HasPrefix(authHeader, "vapid ") {
		return fmt.Errorf("missing vapid prefix: %q", authHeader)
	}
	var tokStr, kStr string
	for _, p := range strings.Split(strings.TrimPrefix(authHeader, "vapid "), ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(p), "=")
		if !ok {
			continue
		}
		if k == "t" {
			tokStr = v
		} else if k == "k" {
			kStr = v
		}
	}
	if kStr != wantPub {
		return fmt.Errorf("k=%q want %q", kStr, wantPub)
	}
	parts := strings.Split(tokStr, ".")
	if len(parts) != 3 {
		return fmt.Errorf("bad jwt")
	}
	claimsRaw, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return err
	}
	var claims struct {
		Aud string `json:"aud"`
		Sub string `json:"sub"`
	}
	if err := json.Unmarshal(claimsRaw, &claims); err != nil {
		return err
	}
	if claims.Aud != wantAud {
		return fmt.Errorf("aud=%q want %q", claims.Aud, wantAud)
	}
	pubBytes, err := base64.RawURLEncoding.DecodeString(wantPub)
	if err != nil || len(pubBytes) != 65 {
		return fmt.Errorf("bad vapid pub")
	}
	pubKey := &ecdsa.PublicKey{
		Curve: elliptic.P256(),
		X:     new(big.Int).SetBytes(pubBytes[1:33]),
		Y:     new(big.Int).SetBytes(pubBytes[33:65]),
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil || len(sig) != 64 {
		return fmt.Errorf("bad es256 sig")
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if !ecdsa.Verify(pubKey, digest[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		return fmt.Errorf("invalid es256 signature")
	}
	return nil
}
