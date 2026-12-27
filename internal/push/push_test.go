package push_test

import (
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
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"unicode/utf8"

	"github.com/bowmanjd/attache/internal/events"
	"github.com/bowmanjd/attache/internal/push"
	"github.com/bowmanjd/attache/internal/store"
)

type testDevice struct {
	label      string
	path       string
	privKey    *ecdh.PrivateKey
	pubBytes   []byte
	authSecret []byte
	p256dhB64  string
	authB64    string
}

func newTestDevice(t *testing.T, label, path string) *testDevice {
	t.Helper()
	priv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	pubBytes := priv.PublicKey().Bytes()
	authSecret := make([]byte, 16)
	if _, err := rand.Read(authSecret); err != nil {
		t.Fatalf("rand auth: %v", err)
	}
	return &testDevice{
		label:      label,
		path:       path,
		privKey:    priv,
		pubBytes:   pubBytes,
		authSecret: authSecret,
		p256dhB64:  base64.RawURLEncoding.EncodeToString(pubBytes),
		authB64:    base64.RawURLEncoding.EncodeToString(authSecret),
	}
}

type capturedPush struct {
	Path            string
	Authorization   string
	ContentEncoding string
	TTL             string
	RawBody         []byte
	Payload         push.Payload
}

type mockPushServer struct {
	server   *httptest.Server
	mu       sync.Mutex
	devices  map[string]*testDevice
	statuses map[string]int
	received []capturedPush
	vapidPub string
}

func newMockPushServer(t *testing.T) *mockPushServer {
	t.Helper()
	m := &mockPushServer{
		devices:  make(map[string]*testDevice),
		statuses: make(map[string]int),
	}
	m.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read error", http.StatusBadRequest)
			return
		}
		m.mu.Lock()
		dev := m.devices[r.URL.Path]
		status := m.statuses[r.URL.Path]
		vapidPub := m.vapidPub
		m.mu.Unlock()

		if status == 0 {
			status = http.StatusCreated
		}

		capPush := capturedPush{
			Path:            r.URL.Path,
			Authorization:   r.Header.Get("Authorization"),
			ContentEncoding: r.Header.Get("Content-Encoding"),
			TTL:             r.Header.Get("TTL"),
			RawBody:         raw,
		}

		if dev != nil && status >= 200 && status < 300 {
			if vapidPub != "" {
				if err := verifyVAPIDHeader(capPush.Authorization, vapidPub, m.server.URL); err != nil {
					t.Errorf("verifyVAPIDHeader(%s): %v", r.URL.Path, err)
				}
			}
			plain, err := decryptAES128GCM(dev, raw)
			if err != nil {
				t.Errorf("decryptAES128GCM(%s): %v", r.URL.Path, err)
			} else if err := json.Unmarshal(plain, &capPush.Payload); err != nil {
				t.Errorf("unmarshal decrypted push payload (%q): %v", string(plain), err)
			}
		}

		m.mu.Lock()
		m.received = append(m.received, capPush)
		m.mu.Unlock()

		w.WriteHeader(status)
	}))
	t.Cleanup(m.server.Close)
	return m
}

func (m *mockPushServer) addDevice(dev *testDevice) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.devices[dev.path] = dev
	return m.server.URL + dev.path
}

func (m *mockPushServer) setStatus(path string, status int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.statuses[path] = status
}

func (m *mockPushServer) setVAPIDPublicKey(pub string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.vapidPub = pub
}

func (m *mockPushServer) take() []capturedPush {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := append([]capturedPush(nil), m.received...)
	m.received = nil
	return out
}

// decryptAES128GCM decrypts an RFC 8291 aes128gcm Web Push body for the test device.
func decryptAES128GCM(dev *testDevice, body []byte) ([]byte, error) {
	if len(body) < 21 {
		return nil, fmt.Errorf("body too short: %d", len(body))
	}
	salt := body[:16]
	_ = binary.BigEndian.Uint32(body[16:20]) // rs
	idLen := int(body[20])
	if len(body) < 21+idLen+16 {
		return nil, fmt.Errorf("body too short for server key and tag")
	}
	serverPubBytes := body[21 : 21+idLen]
	ciphertext := body[21+idLen:]

	serverPub, err := ecdh.P256().NewPublicKey(serverPubBytes)
	if err != nil {
		return nil, fmt.Errorf("parse server pub: %w", err)
	}
	sharedSecret, err := dev.privKey.ECDH(serverPub)
	if err != nil {
		return nil, fmt.Errorf("ecdh: %w", err)
	}

	var keyInfo bytes.Buffer
	keyInfo.WriteString("WebPush: info\x00")
	keyInfo.Write(dev.pubBytes)
	keyInfo.Write(serverPubBytes)

	ikm, err := hkdf.Key(sha256.New, sharedSecret, dev.authSecret, keyInfo.String(), 32)
	if err != nil {
		return nil, fmt.Errorf("hkdf ikm: %w", err)
	}
	cek, err := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: aes128gcm\x00", 16)
	if err != nil {
		return nil, fmt.Errorf("hkdf cek: %w", err)
	}
	nonce, err := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: nonce\x00", 12)
	if err != nil {
		return nil, fmt.Errorf("hkdf nonce: %w", err)
	}

	block, err := aes.NewCipher(cek)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	padded, err := gcm.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return nil, fmt.Errorf("gcm open: %w", err)
	}
	// Strip RFC 8188 trailing 0x00 padding and 0x02 delimiter.
	trimmed := bytes.TrimRight(padded, "\x00")
	if len(trimmed) == 0 || trimmed[len(trimmed)-1] != 0x02 {
		return nil, fmt.Errorf("missing RFC 8188 delimiter")
	}
	return trimmed[:len(trimmed)-1], nil
}

// verifyVAPIDHeader validates Authorization: vapid t=<jwt>, k=<pub> and its ES256 signature.
func verifyVAPIDHeader(authHeader, wantPub, wantAud string) error {
	if !strings.HasPrefix(authHeader, "vapid ") {
		return fmt.Errorf("missing vapid prefix: %q", authHeader)
	}
	rest := strings.TrimPrefix(authHeader, "vapid ")
	parts := strings.Split(rest, ",")
	var tokStr, kStr string
	for _, p := range parts {
		k, v, ok := strings.Cut(strings.TrimSpace(p), "=")
		if !ok {
			continue
		}
		switch k {
		case "t":
			tokStr = v
		case "k":
			kStr = v
		}
	}
	if tokStr == "" || kStr == "" {
		return fmt.Errorf("incomplete vapid header: %q", authHeader)
	}
	if kStr != wantPub {
		return fmt.Errorf("vapid k=%q, want %q", kStr, wantPub)
	}
	jwtParts := strings.Split(tokStr, ".")
	if len(jwtParts) != 3 {
		return fmt.Errorf("invalid jwt format")
	}
	claimsRaw, err := base64.RawURLEncoding.DecodeString(jwtParts[1])
	if err != nil {
		return fmt.Errorf("decode jwt claims: %w", err)
	}
	var claims struct {
		Aud string `json:"aud"`
		Sub string `json:"sub"`
		Exp int64  `json:"exp"`
	}
	if err := json.Unmarshal(claimsRaw, &claims); err != nil {
		return fmt.Errorf("unmarshal jwt claims: %w", err)
	}
	if claims.Aud != wantAud {
		return fmt.Errorf("jwt aud=%q, want %q", claims.Aud, wantAud)
	}
	if !strings.HasPrefix(claims.Sub, "mailto:") && !strings.HasPrefix(claims.Sub, "https:") {
		return fmt.Errorf("unexpected jwt sub=%q", claims.Sub)
	}
	if claims.Exp == 0 {
		return fmt.Errorf("missing jwt exp")
	}

	pubBytes, err := base64.RawURLEncoding.DecodeString(wantPub)
	if err != nil {
		return fmt.Errorf("decode vapid public key: %w", err)
	}
	if len(pubBytes) != 65 || pubBytes[0] != 0x04 {
		return fmt.Errorf("invalid uncompressed P-256 public key length %d", len(pubBytes))
	}
	pubKey := &ecdsa.PublicKey{
		Curve: elliptic.P256(),
		X:     new(big.Int).SetBytes(pubBytes[1:33]),
		Y:     new(big.Int).SetBytes(pubBytes[33:65]),
	}
	sigBytes, err := base64.RawURLEncoding.DecodeString(jwtParts[2])
	if err != nil || len(sigBytes) != 64 {
		return fmt.Errorf("invalid ES256 signature")
	}
	rInt := new(big.Int).SetBytes(sigBytes[:32])
	sInt := new(big.Int).SetBytes(sigBytes[32:])
	digest := sha256.Sum256([]byte(jwtParts[0] + "." + jwtParts[1]))
	if !ecdsa.Verify(pubKey, digest[:], rInt, sInt) {
		return fmt.Errorf("VAPID JWT signature verification failed")
	}
	return nil
}

func TestVAPIDKeypairGeneratedAndPersistedAcrossRestarts(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "attache.db")

	st1, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	svc1, err := push.New(ctx, push.Options{Store: st1})
	if err != nil {
		t.Fatalf("push.New(1) error = %v", err)
	}
	pub1 := svc1.PublicKey()
	if pub1 == "" {
		t.Fatal("expected non-empty VAPID public key")
	}
	_ = st1.Close()

	st2, err := store.Open(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	svc2, err := push.New(ctx, push.Options{Store: st2})
	if err != nil {
		t.Fatalf("push.New(2) error = %v", err)
	}
	if svc2.PublicKey() != pub1 {
		t.Fatalf("VAPID public key changed across restart: got %q, want %q", svc2.PublicKey(), pub1)
	}
}

func TestPushDeliveryTriggersEncryptionSuppressionMuteVoiceAndExpiry(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "attache.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	hub := events.NewHub(64)
	defer hub.Close()

	mock := newMockPushServer(t)
	svc, err := push.New(ctx, push.Options{
		Store:      st,
		Hub:        hub,
		HTTPClient: mock.server.Client(),
		Subscriber: "mailto:attache@example.com",
	})
	if err != nil {
		t.Fatalf("push.New error = %v", err)
	}
	mock.setVAPIDPublicKey(svc.PublicKey())

	aliceLaptopDev := newTestDevice(t, "Alice Laptop", "/alice/laptop")
	alicePhoneDev := newTestDevice(t, "Alice Phone", "/alice/phone")
	bobPhoneDev := newTestDevice(t, "Bob Phone", "/bob/phone")

	aliceLaptopSub, err := svc.Subscribe(ctx, "alice", push.SubscribeRequest{
		Label:    aliceLaptopDev.label,
		Endpoint: mock.addDevice(aliceLaptopDev),
		P256DH:   aliceLaptopDev.p256dhB64,
		Auth:     aliceLaptopDev.authB64,
	})
	if err != nil {
		t.Fatal(err)
	}
	alicePhoneSub, err := svc.Subscribe(ctx, "alice", push.SubscribeRequest{
		Label:    alicePhoneDev.label,
		Endpoint: mock.addDevice(alicePhoneDev),
		P256DH:   alicePhoneDev.p256dhB64,
		Auth:     alicePhoneDev.authB64,
	})
	if err != nil {
		t.Fatal(err)
	}
	bobPhoneSub, err := svc.Subscribe(ctx, "bob", push.SubscribeRequest{
		Label:    bobPhoneDev.label,
		Endpoint: mock.addDevice(bobPhoneDev),
		P256DH:   bobPhoneDev.p256dhB64,
		Auth:     bobPhoneDev.authB64,
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = alicePhoneSub
	_ = bobPhoneSub

	conv, err := st.CreateConversation(ctx, store.CreateConversationParams{
		Owner:        "alice",
		Title:        "Vacation Planning",
		Origin:       "web",
		Participants: []string{"alice", "bob"},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. Group message from Bob notifies Alice (both devices) and NEVER notifies Bob.
	longText := strings.Repeat("We should compare train schedules and hotel prices near the coast. ", 5)
	bobID := "bob"
	svc.NotifyGroupMessage(ctx, conv, store.Message{
		ConversationID:    conv.ID,
		SenderKind:        "member",
		SenderID:          &bobID,
		SenderDisplayName: "Bob",
		BodyMarkdown:      longText,
	})

	got := mock.take()
	if len(got) != 2 {
		t.Fatalf("expected 2 pushes for Alice's two devices, got %d", len(got))
	}
	for _, g := range got {
		if g.Path == "/bob/phone" {
			t.Fatal("sender Bob must never be notified for his own message")
		}
		if g.ContentEncoding != "aes128gcm" {
			t.Errorf("Content-Encoding = %q, want aes128gcm", g.ContentEncoding)
		}
		if bytes.Contains(g.RawBody, []byte("train schedules")) {
			t.Fatal("push body was not encrypted")
		}
		if g.Payload.Sender != "Bob" || g.Payload.ConversationTitle != "Vacation Planning" {
			t.Errorf("unexpected payload metadata: %+v", g.Payload)
		}
		if g.Payload.ConversationID != conv.ID || g.Payload.URL != "/c/"+conv.ID {
			t.Errorf("unexpected payload link fields: %+v", g.Payload)
		}
		if g.Payload.Tag != "attache-conv-"+conv.ID {
			t.Errorf("tag = %q, want %q", g.Payload.Tag, "attache-conv-"+conv.ID)
		}
		if rc := utf8.RuneCountInString(g.Payload.Body); rc == 0 || rc > 150 {
			t.Errorf("preview rune length = %d, want 1..150 (%q)", rc, g.Payload.Body)
		}
	}

	// 2. Active-tab suppression: Alice visibly viewing conv on laptop suppresses ONLY laptop, phone still gets it!
	streamCtx, streamCancel := context.WithCancel(ctx)
	laptopStream := hub.Subscribe(streamCtx, "alice", events.SubscribeOptions{
		PresenceConversationID: conv.ID,
		PushSubscriptionID:     aliceLaptopSub.ID,
		Visible:                true,
	})
	svc.NotifyGroupMessage(ctx, conv, store.Message{
		ConversationID:    conv.ID,
		SenderKind:        "member",
		SenderID:          &bobID,
		SenderDisplayName: "Bob",
		BodyMarkdown:      "How about July?",
	})
	got = mock.take()
	if len(got) != 1 || got[0].Path != "/alice/phone" {
		t.Fatalf("expected ONLY /alice/phone to receive push while laptop tab is visible, got %+v", pathsOf(got))
	}

	// Hiding laptop tab restores delivery to laptop as well.
	if err := hub.UpdatePresence(laptopStream.StreamID, "alice", conv.ID, false); err != nil {
		t.Fatal(err)
	}
	svc.NotifyAgentAnswer(ctx, conv, store.Message{
		ConversationID:    conv.ID,
		SenderKind:        "agent",
		SenderDisplayName: "Atty",
		BodyMarkdown:      "Here are three train options for July.",
	})
	got = mock.take()
	if len(got) != 3 {
		t.Fatalf("expected 3 pushes (alice laptop, alice phone, bob phone) on Atty answer, got %v", pathsOf(got))
	}
	streamCancel()
	laptopStream.Close()

	// 3. request_user_driven_browsing notifies Participants AND replaces that turn's Atty-answer notification.
	svc.NotifyBrowserHelpRequest(ctx, conv, store.Message{
		ConversationID:    conv.ID,
		SenderKind:        "system",
		SenderDisplayName: "Atty",
		BodyMarkdown:      "Atty needs you to sign in to railway.example.",
	})
	got = mock.take()
	if len(got) != 3 {
		t.Fatalf("expected 3 pushes for browser help request, got %v", pathsOf(got))
	}
	for _, g := range got {
		if g.Payload.Kind != push.KindBrowserHelpRequest {
			t.Errorf("kind = %q, want %q", g.Payload.Kind, push.KindBrowserHelpRequest)
		}
	}
	// Finishing that same turn must NOT send a duplicate Atty-answer push.
	svc.NotifyAgentAnswer(ctx, conv, store.Message{
		ConversationID:    conv.ID,
		SenderKind:        "agent",
		SenderDisplayName: "Atty",
		BodyMarkdown:      "Waiting for you to sign in.",
	})
	if got := mock.take(); len(got) != 0 {
		t.Fatalf("expected Atty-answer push to be suppressed after browser help request, got %v", pathsOf(got))
	}
	// Next turn's Atty answer delivers normally again.
	svc.NotifyAgentAnswer(ctx, conv, store.Message{
		ConversationID:    conv.ID,
		SenderKind:        "agent",
		SenderDisplayName: "Atty",
		BodyMarkdown:      "Thanks! Tickets are booked.",
	})
	if got := mock.take(); len(got) != 3 {
		t.Fatalf("expected 3 pushes on subsequent turn's Atty answer, got %v", pathsOf(got))
	}

	// 4. Being added to a Conversation notifies only newly added Members.
	svc.NotifyParticipantsAdded(ctx, conv, "alice", "Alice", []string{"bob"})
	got = mock.take()
	if len(got) != 1 || got[0].Path != "/bob/phone" {
		t.Fatalf("expected 1 push to /bob/phone on participant added, got %v", pathsOf(got))
	}
	if !strings.Contains(got[0].Payload.Body, "Alice") || !strings.Contains(got[0].Payload.Body, "Vacation Planning") {
		t.Errorf("unexpected participant-added body: %q", got[0].Payload.Body)
	}

	// 5. Mute silences ALL notifications (including browser help request) for muted Participant across all devices, without affecting others.
	if err := st.SetParticipantMuted(ctx, conv.ID, "alice", true); err != nil {
		t.Fatal(err)
	}
	svc.NotifyAgentAnswer(ctx, conv, store.Message{
		ConversationID:    conv.ID,
		SenderKind:        "agent",
		SenderDisplayName: "Atty",
		BodyMarkdown:      "Muted test answer.",
	})
	got = mock.take()
	if len(got) != 1 || got[0].Path != "/bob/phone" {
		t.Fatalf("expected only /bob/phone when Alice muted conv, got %v", pathsOf(got))
	}
	svc.NotifyBrowserHelpRequest(ctx, conv, store.Message{
		ConversationID:    conv.ID,
		SenderKind:        "system",
		SenderDisplayName: "Atty",
		BodyMarkdown:      "Atty needs you to sign in.",
	})
	got = mock.take()
	if len(got) != 1 || got[0].Path != "/bob/phone" {
		t.Fatalf("mute must also silence browser help request for Alice, got %v", pathsOf(got))
	}
	svc.ClearTurnSuppression(conv.ID)

	// 6. Voice-origin silence rules.
	for _, origin := range []string{"voice_delegation", "voice_live"} {
		hhVoice, err := st.CreateConversation(ctx, store.CreateConversationParams{
			Owner:        "household",
			Title:        "Kitchen Request",
			Origin:       origin,
			Participants: []string{"alice", "bob"},
		})
		if err != nil {
			t.Fatal(err)
		}
		svc.NotifyGroupMessage(ctx, hhVoice, store.Message{
			ConversationID:    hhVoice.ID,
			SenderKind:        "member",
			SenderID:          &bobID,
			SenderDisplayName: "Bob",
			BodyMarkdown:      "Follow up in web UI",
		})
		svc.NotifyAgentAnswer(ctx, hhVoice, store.Message{
			ConversationID:    hhVoice.ID,
			SenderKind:        "agent",
			SenderDisplayName: "Atty",
			BodyMarkdown:      "Voice answer",
		})
		svc.NotifyParticipantsAdded(ctx, hhVoice, "alice", "Alice", []string{"bob"})
		svc.NotifyBrowserHelpRequest(ctx, hhVoice, store.Message{
			ConversationID:    hhVoice.ID,
			SenderKind:        "system",
			SenderDisplayName: "Atty",
			BodyMarkdown:      "Household voice browser help",
		})
		if got := mock.take(); len(got) != 0 {
			t.Fatalf("household %s voice conversation must send 0 pushes, got %v", origin, pathsOf(got))
		}

		// Member-owned voice conversation is silent EXCEPT request_user_driven_browsing -> notifies owner only.
		memberVoice, err := st.CreateConversation(ctx, store.CreateConversationParams{
			Owner:        "alice",
			Title:        "Alice Voice Task",
			Origin:       origin,
			Participants: []string{"alice", "bob"},
		})
		if err != nil {
			t.Fatal(err)
		}
		svc.NotifyAgentAnswer(ctx, memberVoice, store.Message{
			ConversationID:    memberVoice.ID,
			SenderKind:        "agent",
			SenderDisplayName: "Atty",
			BodyMarkdown:      "Voice answer",
		})
		if got := mock.take(); len(got) != 0 {
			t.Fatalf("member-owned %s voice answer must send 0 pushes, got %v", origin, pathsOf(got))
		}
		svc.NotifyBrowserHelpRequest(ctx, memberVoice, store.Message{
			ConversationID:    memberVoice.ID,
			SenderKind:        "system",
			SenderDisplayName: "Atty",
			BodyMarkdown:      "Atty needs you to sign in to pharmacy.example.",
		})
		got = mock.take()
		if len(got) != 2 {
			t.Fatalf("member-owned %s browser help must notify owner Alice's 2 devices only, got %v", origin, pathsOf(got))
		}
		for _, g := range got {
			if g.Path == "/bob/phone" {
				t.Fatalf("member-owned %s browser help must not notify non-owner Bob", origin)
			}
		}
	}

	// 7. Automatic cleanup on HTTP 410 Gone and 404 Not Found (but NOT on 500).
	if err := st.SetParticipantMuted(ctx, conv.ID, "alice", false); err != nil {
		t.Fatal(err)
	}
	mock.setStatus("/alice/laptop", http.StatusGone)
	mock.setStatus("/alice/phone", http.StatusNotFound)
	mock.setStatus("/bob/phone", http.StatusInternalServerError)

	svc.NotifyAgentAnswer(ctx, conv, store.Message{
		ConversationID:    conv.ID,
		SenderKind:        "agent",
		SenderDisplayName: "Atty",
		BodyMarkdown:      "Trigger cleanup",
	})
	_ = mock.take()

	aliceSubs, err := svc.ListSubscriptions(ctx, "alice")
	if err != nil {
		t.Fatal(err)
	}
	if len(aliceSubs) != 0 {
		t.Fatalf("expected 410/404 subscriptions to be deleted automatically, got %+v", aliceSubs)
	}
	bobSubs, err := svc.ListSubscriptions(ctx, "bob")
	if err != nil {
		t.Fatal(err)
	}
	if len(bobSubs) != 1 {
		t.Fatalf("expected 500 subscription to be retained, got %+v", bobSubs)
	}
}

func pathsOf(in []capturedPush) []string {
	out := make([]string, len(in))
	for i, c := range in {
		out[i] = c.Path
	}
	return out
}

func TestDeliverBrowserHelpRequestDoesNotReArmSuppressionAfterFastTurnEnd(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(filepath.Join(t.TempDir(), "attache.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	hub := events.NewHub(16)
	defer hub.Close()

	mock := newMockPushServer(t)
	svc, err := push.New(ctx, push.Options{
		Store:      st,
		Hub:        hub,
		HTTPClient: mock.server.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}

	dev := newTestDevice(t, "Alice Phone", "/alice/phone")
	if _, err := svc.Subscribe(ctx, "alice", push.SubscribeRequest{
		Label:    dev.label,
		Endpoint: mock.addDevice(dev),
		P256DH:   dev.p256dhB64,
		Auth:     dev.authB64,
	}); err != nil {
		t.Fatal(err)
	}

	conv, err := st.CreateConversation(ctx, store.CreateConversationParams{
		Owner:        "alice",
		Title:        "Race Test",
		Origin:       "web",
		Participants: []string{"alice"},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Simulate chat.Service.NotifyBrowserHelpRequest marking suppression synchronously,
	// followed by a fast turn completion consuming suppression BEFORE the async goroutine
	// calls DeliverBrowserHelpRequest.
	svc.MarkBrowserHelpTurn(conv.ID)

	svc.NotifyAgentAnswer(ctx, conv, store.Message{
		ConversationID:    conv.ID,
		SenderKind:        "agent",
		SenderDisplayName: "Atty",
		BodyMarkdown:      "Waiting for you in the browser.",
	})
	if got := mock.take(); len(got) != 0 {
		t.Fatalf("expected turn-1 Atty answer to be suppressed, got %v", pathsOf(got))
	}

	// Async goroutine now delivers the browser-help push without re-setting suppression.
	svc.DeliverBrowserHelpRequest(ctx, conv, store.Message{
		ConversationID:    conv.ID,
		SenderKind:        "system",
		SenderDisplayName: "Atty",
		BodyMarkdown:      "Please complete sign-in.",
	})
	got := mock.take()
	if len(got) != 1 || got[0].Payload.Kind != push.KindBrowserHelpRequest {
		t.Fatalf("expected 1 browser_help_request push, got %+v", got)
	}

	// Turn 2 completes: its Atty answer must NOT be suppressed.
	svc.NotifyAgentAnswer(ctx, conv, store.Message{
		ConversationID:    conv.ID,
		SenderKind:        "agent",
		SenderDisplayName: "Atty",
		BodyMarkdown:      "All done after hand-back.",
	})
	got = mock.take()
	if len(got) != 1 || got[0].Payload.Kind != push.KindAgentAnswer {
		t.Fatalf("expected turn-2 Atty answer push to deliver normally, got %+v", got)
	}
}
