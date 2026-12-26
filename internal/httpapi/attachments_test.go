package httpapi_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/bowmanjd/attache/internal/agent"
	"github.com/bowmanjd/attache/internal/agent/fakepi"
	"github.com/bowmanjd/attache/internal/chat"
	"github.com/bowmanjd/attache/internal/config"
	"github.com/bowmanjd/attache/internal/events"
	"github.com/bowmanjd/attache/internal/httpapi"
	"github.com/bowmanjd/attache/internal/store"
)

func makeTestPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: uint8((x * 17) % 256), G: uint8((y * 29) % 256), B: 180, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func makeTestJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{R: 200, G: 80, B: 40, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	return buf.Bytes()
}

type uploadAttachmentResponse struct {
	ID        string `json:"id"`
	MimeType  string `json:"mime_type"`
	SizeBytes int64  `json:"size_bytes"`
}

func uploadMultipartAttachment(t *testing.T, baseURL, filename string, data []byte) *http.Response {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	part, err := mw.CreateFormFile("file", filename)
	if err != nil {
		t.Fatalf("CreateFormFile: %v", err)
	}
	if _, err := part.Write(data); err != nil {
		t.Fatalf("part.Write: %v", err)
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("mw.Close: %v", err)
	}
	req, err := http.NewRequest(http.MethodPost, baseURL+"/api/v1/attachments", &body)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /api/v1/attachments multipart: %v", err)
	}
	return resp
}

func uploadRawAttachment(t *testing.T, baseURL, contentType string, data []byte) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, baseURL+"/api/v1/attachments", bytes.NewReader(data))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /api/v1/attachments raw: %v", err)
	}
	return resp
}

func TestAttachmentUploadMultipartRawSizeLimitAndValidation(t *testing.T) {
	pngBytes := makeTestPNG(t, 8, 8)
	jpegBytes := makeTestJPEG(t, 8, 8)

	maxBytes := int64(max(len(pngBytes), len(jpegBytes)) + 128)
	env := newTestEnv(t, 32, func(c *config.Config) {
		c.Attachments.MaxBytes = maxBytes
	})

	// 1. Multipart upload succeeds and stores exact bytes under <state-dir>/attachments/<id>.
	resp := uploadMultipartAttachment(t, env.server.URL, "receipt.png", pngBytes)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("multipart upload status = %d, want 201; body = %s", resp.StatusCode, string(raw))
	}
	var mpOut uploadAttachmentResponse
	if err := json.NewDecoder(resp.Body).Decode(&mpOut); err != nil {
		t.Fatalf("decode multipart upload response: %v", err)
	}
	if mpOut.ID == "" || mpOut.MimeType != "image/png" || mpOut.SizeBytes != int64(len(pngBytes)) {
		t.Fatalf("unexpected multipart upload response: %+v", mpOut)
	}
	diskPath := filepath.Join(env.cfg.AttachmentsDir(), mpOut.ID)
	diskBytes, err := os.ReadFile(diskPath)
	if err != nil {
		t.Fatalf("read stored attachment %s: %v", diskPath, err)
	}
	if !bytes.Equal(diskBytes, pngBytes) {
		t.Fatalf("stored attachment bytes differ from uploaded PNG")
	}

	// 2. Raw binary upload succeeds and stores exact bytes under <state-dir>/attachments/<id>.
	rawResp := uploadRawAttachment(t, env.server.URL, "image/jpeg", jpegBytes)
	defer rawResp.Body.Close()
	if rawResp.StatusCode != http.StatusCreated {
		raw, _ := io.ReadAll(rawResp.Body)
		t.Fatalf("raw upload status = %d, want 201; body = %s", rawResp.StatusCode, string(raw))
	}
	var rawOut uploadAttachmentResponse
	if err := json.NewDecoder(rawResp.Body).Decode(&rawOut); err != nil {
		t.Fatalf("decode raw upload response: %v", err)
	}
	if rawOut.ID == "" || rawOut.MimeType != "image/jpeg" || rawOut.SizeBytes != int64(len(jpegBytes)) {
		t.Fatalf("unexpected raw upload response: %+v", rawOut)
	}
	diskJPEG, err := os.ReadFile(filepath.Join(env.cfg.AttachmentsDir(), rawOut.ID))
	if err != nil {
		t.Fatalf("read stored jpeg: %v", err)
	}
	if !bytes.Equal(diskJPEG, jpegBytes) {
		t.Fatalf("stored jpeg bytes differ from uploaded JPEG")
	}

	// 3. Oversize raw upload and multipart upload are rejected with 413 in standard error envelope.
	oversize := bytes.Repeat(pngBytes, int(maxBytes/int64(len(pngBytes)))+3)
	for _, tc := range []struct {
		name string
		resp *http.Response
	}{
		{"raw", uploadRawAttachment(t, env.server.URL, "image/png", oversize)},
		{"multipart", uploadMultipartAttachment(t, env.server.URL, "huge.png", oversize)},
	} {
		t.Run("oversize_"+tc.name, func(t *testing.T) {
			defer tc.resp.Body.Close()
			if tc.resp.StatusCode != http.StatusRequestEntityTooLarge {
				raw, _ := io.ReadAll(tc.resp.Body)
				t.Fatalf("oversize %s status = %d, want 413; body = %s", tc.name, tc.resp.StatusCode, string(raw))
			}
			var errEnv struct {
				Error struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := json.NewDecoder(tc.resp.Body).Decode(&errEnv); err != nil {
				t.Fatalf("decode 413 error envelope: %v", err)
			}
			if errEnv.Error.Code == "" || errEnv.Error.Message == "" {
				t.Fatalf("incomplete 413 error envelope: %+v", errEnv)
			}
		})
	}

	// 4. Non-image uploads (plain text, spoofed image/png header with HTML, SVG, empty) return 400.
	for _, tc := range []struct {
		name string
		resp *http.Response
	}{
		{"plain_text", uploadRawAttachment(t, env.server.URL, "text/plain", []byte("hello world"))},
		{"spoofed_html", uploadRawAttachment(t, env.server.URL, "image/png", []byte("<html><script>alert(1)</script></html>"))},
		{"svg", uploadRawAttachment(t, env.server.URL, "image/svg+xml", []byte(`<svg xmlns="http://www.w3.org/2000/svg"></svg>`))},
		{"empty", uploadRawAttachment(t, env.server.URL, "image/png", nil)},
		{"multipart_text", uploadMultipartAttachment(t, env.server.URL, "notes.txt", []byte("not an image"))},
	} {
		t.Run("non_image_"+tc.name, func(t *testing.T) {
			defer tc.resp.Body.Close()
			if tc.resp.StatusCode != http.StatusBadRequest {
				raw, _ := io.ReadAll(tc.resp.Body)
				t.Fatalf("non-image %s status = %d, want 400; body = %s", tc.name, tc.resp.StatusCode, string(raw))
			}
			var errEnv struct {
				Error struct {
					Code    string `json:"code"`
					Message string `json:"message"`
				} `json:"error"`
			}
			if err := json.NewDecoder(tc.resp.Body).Decode(&errEnv); err != nil {
				t.Fatalf("decode 400 error envelope: %v", err)
			}
			if errEnv.Error.Code == "" || !strings.Contains(strings.ToLower(errEnv.Error.Message), "image") {
				t.Fatalf("expected image error message, got %+v", errEnv)
			}
		})
	}

	// Ensure only the 2 valid files remain in attachments dir.
	entries, err := os.ReadDir(env.cfg.AttachmentsDir())
	if err != nil {
		t.Fatalf("ReadDir attachments: %v", err)
	}
	if len(entries) != 2 {
		t.Fatalf("expected 2 stored attachment files, found %d", len(entries))
	}
}

func TestMessageAttachmentLinkingAndAuthenticatedServing(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Default()
	cfg.StateDir = dir
	logPath := filepath.Join(dir, "fake-pi.log")

	st, err := store.Open(cfg.DBPath())
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	hub := events.NewHub(64)
	chatSvc := chat.NewService(cfg, st, nil, hub)

	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	mgr := agent.NewManager(agent.ManagerConfig{
		Binary:        exe,
		SessionsDir:   cfg.SessionsDir(),
		IdleTimeout:   5 * time.Minute,
		ShutdownGrace: 2 * time.Second,
		ExtraEnv: []string{
			fakepi.EnvHelperMode + "=1",
			"FAKE_PI_LOG=" + logPath,
		},
		OnEvent: chatSvc.HandleAgentEvent,
	})
	chatSvc.SetAgentManager(mgr)

	api := httpapi.New(httpapi.Options{Chat: chatSvc, Hub: hub, AgentCallbacks: mgr})
	mux := http.NewServeMux()
	api.Register(mux)

	// Test auth middleware: X-Test-Member sets authenticated Member; omitting it tests unauthenticated 401.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if m := r.Header.Get("X-Test-Member"); m != "" {
			r = r.WithContext(httpapi.WithMember(r.Context(), m))
		}
		mux.ServeHTTP(w, r)
	}))
	t.Cleanup(func() {
		srv.Close()
		chatSvc.Close()
		_ = mgr.Shutdown(context.Background())
		_ = st.Close()
	})

	doAs := func(member, method, path, contentType string, body io.Reader) *http.Response {
		req, err := http.NewRequest(method, srv.URL+path, body)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		if member != "" {
			req.Header.Set("X-Test-Member", member)
		}
		if contentType != "" {
			req.Header.Set("Content-Type", contentType)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		return resp
	}

	// Create two conversations for alice and one for bob.
	createConv := func(member string) string {
		r := doAs(member, http.MethodPost, "/api/v1/conversations", "application/json", strings.NewReader(`{}`))
		defer r.Body.Close()
		if r.StatusCode != http.StatusCreated {
			t.Fatalf("createConv(%s) status = %d", member, r.StatusCode)
		}
		var c store.Conversation
		if err := json.NewDecoder(r.Body).Decode(&c); err != nil {
			t.Fatalf("decode conv: %v", err)
		}
		return c.ID
	}
	convA1 := createConv("alice")
	convA2 := createConv("alice")
	convB := createConv("bob")

	// Upload PNG as alice.
	pngBytes := makeTestPNG(t, 12, 10)
	upResp := doAs("alice", http.MethodPost, "/api/v1/attachments", "image/png", bytes.NewReader(pngBytes))
	defer upResp.Body.Close()
	if upResp.StatusCode != http.StatusCreated {
		raw, _ := io.ReadAll(upResp.Body)
		t.Fatalf("upload status = %d body = %s", upResp.StatusCode, string(raw))
	}
	var att1 uploadAttachmentResponse
	if err := json.NewDecoder(upResp.Body).Decode(&att1); err != nil {
		t.Fatalf("decode att1: %v", err)
	}

	// Unattached image cannot be fetched via conversation attachment route yet.
	unattachedResp := doAs("alice", http.MethodGet, "/api/v1/conversations/"+convA1+"/attachments/"+att1.ID, "", nil)
	unattachedResp.Body.Close()
	if unattachedResp.StatusCode != http.StatusNotFound {
		t.Fatalf("unattached GET status = %d, want 404", unattachedResp.StatusCode)
	}

	// Bob cannot attach Alice's uploaded image to his conversation.
	bobSteal := doAs("bob", http.MethodPost, "/api/v1/conversations/"+convB+"/messages", "application/json",
		strings.NewReader(`{"body":"steal","attachment_ids":["`+att1.ID+`"]}`))
	bobSteal.Body.Close()
	if bobSteal.StatusCode != http.StatusForbidden {
		t.Fatalf("bob attaching alice's upload status = %d, want 403", bobSteal.StatusCode)
	}

	// Nonexistent attachment ID returns 400.
	badIDResp := doAs("alice", http.MethodPost, "/api/v1/conversations/"+convA1+"/messages", "application/json",
		strings.NewReader(`{"body":"missing","attachment_ids":["att_doesnotexist"]}`))
	badIDResp.Body.Close()
	if badIDResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("nonexistent attachment status = %d, want 400", badIDResp.StatusCode)
	}

	// Alice sends a message with att1.
	msgResp := doAs("alice", http.MethodPost, "/api/v1/conversations/"+convA1+"/messages", "application/json",
		strings.NewReader(`{"body":"Describe this image","attachment_ids":["`+att1.ID+`"]}`))
	defer msgResp.Body.Close()
	if msgResp.StatusCode != http.StatusCreated {
		raw, _ := io.ReadAll(msgResp.Body)
		t.Fatalf("send message with attachment status = %d body = %s", msgResp.StatusCode, string(raw))
	}
	var sendOut struct {
		Action  string        `json:"action"`
		Message store.Message `json:"message"`
	}
	if err := json.NewDecoder(msgResp.Body).Decode(&sendOut); err != nil {
		t.Fatalf("decode send message response: %v", err)
	}
	if len(sendOut.Message.Attachments) != 1 || sendOut.Message.Attachments[0].ID != att1.ID || sendOut.Message.Attachments[0].MimeType != "image/png" {
		t.Fatalf("expected attached metadata on message response, got %+v", sendOut.Message.Attachments)
	}

	// Re-attaching an already-attached ID returns 400.
	reuseResp := doAs("alice", http.MethodPost, "/api/v1/conversations/"+convA1+"/messages", "application/json",
		strings.NewReader(`{"body":"reuse","attachment_ids":["`+att1.ID+`"]}`))
	reuseResp.Body.Close()
	if reuseResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("reusing attached ID status = %d, want 400", reuseResp.StatusCode)
	}

	// GET messages includes attachments metadata.
	listResp := doAs("alice", http.MethodGet, "/api/v1/conversations/"+convA1+"/messages", "", nil)
	defer listResp.Body.Close()
	var listOut struct {
		Messages []store.Message `json:"messages"`
	}
	if err := json.NewDecoder(listResp.Body).Decode(&listOut); err != nil {
		t.Fatalf("decode list messages: %v", err)
	}
	if len(listOut.Messages) == 0 || len(listOut.Messages[0].Attachments) != 1 || listOut.Messages[0].Attachments[0].ID != att1.ID {
		t.Fatalf("expected attachment metadata in GET messages, got %+v", listOut.Messages)
	}

	// Authenticated, Participant-checked serving with caching headers.
	attPath := "/api/v1/conversations/" + convA1 + "/attachments/" + att1.ID

	// Unauthenticated -> 401.
	noAuthResp := doAs("", http.MethodGet, attPath, "", nil)
	noAuthResp.Body.Close()
	if noAuthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET attachment status = %d, want 401", noAuthResp.StatusCode)
	}

	// Non-participant bob -> 404.
	bobGetResp := doAs("bob", http.MethodGet, attPath, "", nil)
	bobGetResp.Body.Close()
	if bobGetResp.StatusCode != http.StatusNotFound {
		t.Fatalf("non-participant GET attachment status = %d, want 404", bobGetResp.StatusCode)
	}

	// Wrong conversation -> 404.
	wrongConvResp := doAs("alice", http.MethodGet, "/api/v1/conversations/"+convA2+"/attachments/"+att1.ID, "", nil)
	wrongConvResp.Body.Close()
	if wrongConvResp.StatusCode != http.StatusNotFound {
		t.Fatalf("wrong conversation GET attachment status = %d, want 404", wrongConvResp.StatusCode)
	}

	// Valid participant -> 200 with exact bytes, Content-Type, Cache-Control, ETag.
	getResp := doAs("alice", http.MethodGet, attPath, "", nil)
	defer getResp.Body.Close()
	if getResp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(getResp.Body)
		t.Fatalf("GET attachment status = %d body = %s", getResp.StatusCode, string(raw))
	}
	gotBytes, err := io.ReadAll(getResp.Body)
	if err != nil {
		t.Fatalf("read attachment body: %v", err)
	}
	if !bytes.Equal(gotBytes, pngBytes) {
		t.Fatalf("served attachment bytes differ from uploaded PNG")
	}
	if ct := getResp.Header.Get("Content-Type"); ct != "image/png" {
		t.Errorf("Content-Type = %q, want image/png", ct)
	}
	if cc := getResp.Header.Get("Cache-Control"); cc != "private, max-age=31536000, immutable" {
		t.Errorf("Cache-Control = %q, want private, max-age=31536000, immutable", cc)
	}
	if nosniff := getResp.Header.Get("X-Content-Type-Options"); nosniff != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q, want nosniff", nosniff)
	}
	etag := getResp.Header.Get("ETag")
	if etag == "" {
		t.Fatalf("expected non-empty ETag header")
	}

	// Conditional GET with If-None-Match -> 304 Not Modified.
	condReq, _ := http.NewRequest(http.MethodGet, srv.URL+attPath, nil)
	condReq.Header.Set("X-Test-Member", "alice")
	condReq.Header.Set("If-None-Match", etag)
	condResp, err := http.DefaultClient.Do(condReq)
	if err != nil {
		t.Fatalf("conditional GET: %v", err)
	}
	condResp.Body.Close()
	if condResp.StatusCode != http.StatusNotModified {
		t.Fatalf("conditional GET status = %d, want 304", condResp.StatusCode)
	}

	// Image-only message (empty body, valid attachment_ids) succeeds.
	upResp2 := doAs("alice", http.MethodPost, "/api/v1/attachments", "image/png", bytes.NewReader(pngBytes))
	var att2 uploadAttachmentResponse
	_ = json.NewDecoder(upResp2.Body).Decode(&att2)
	upResp2.Body.Close()

	imgOnlyResp := doAs("alice", http.MethodPost, "/api/v1/conversations/"+convA2+"/messages", "application/json",
		strings.NewReader(`{"body":"","attachment_ids":["`+att2.ID+`"]}`))
	defer imgOnlyResp.Body.Close()
	if imgOnlyResp.StatusCode != http.StatusCreated {
		raw, _ := io.ReadAll(imgOnlyResp.Body)
		t.Fatalf("image-only message status = %d body = %s", imgOnlyResp.StatusCode, string(raw))
	}
}

func TestAttachmentBase64DeliveryToFakePiSubprocess(t *testing.T) {
	env := newTestEnv(t, 64)

	// Create a conversation.
	convResp, err := http.Post(env.server.URL+"/api/v1/conversations", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatalf("create conversation: %v", err)
	}
	var conv store.Conversation
	_ = json.NewDecoder(convResp.Body).Decode(&conv)
	convResp.Body.Close()

	// Upload a PNG and a JPEG.
	pngBytes := makeTestPNG(t, 10, 10)
	jpegBytes := makeTestJPEG(t, 12, 8)

	r1 := uploadMultipartAttachment(t, env.server.URL, "one.png", pngBytes)
	var att1 uploadAttachmentResponse
	_ = json.NewDecoder(r1.Body).Decode(&att1)
	r1.Body.Close()

	r2 := uploadRawAttachment(t, env.server.URL, "image/jpeg", jpegBytes)
	var att2 uploadAttachmentResponse
	_ = json.NewDecoder(r2.Body).Decode(&att2)
	r2.Body.Close()

	// Send message attaching both images.
	payload := `{"body":"Compare these two photos","attachment_ids":["` + att1.ID + `","` + att2.ID + `"]}`
	msgResp, err := http.Post(env.server.URL+"/api/v1/conversations/"+conv.ID+"/messages", "application/json", strings.NewReader(payload))
	if err != nil {
		t.Fatalf("send message: %v", err)
	}
	msgResp.Body.Close()
	if msgResp.StatusCode != http.StatusCreated {
		t.Fatalf("send message status = %d, want 201", msgResp.StatusCode)
	}

	// Wait for assistant reply so fake-pi has definitely processed the prompt command.
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		msgs, err := env.store.ListAllMessages(context.Background(), conv.ID)
		if err == nil && len(msgs) >= 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	logBytes, err := os.ReadFile(env.logPath)
	if err != nil {
		t.Fatalf("read fake-pi log: %v", err)
	}

	var imagesJSON string
	for _, line := range strings.Split(string(logBytes), "\n") {
		if strings.HasPrefix(line, "images ") {
			imagesJSON = strings.TrimPrefix(line, "images ")
			break
		}
	}
	if imagesJSON == "" {
		t.Fatalf("fake-pi did not receive any images payload; log:\n%s", string(logBytes))
	}

	var gotImages []struct {
		Type     string `json:"type"`
		Data     string `json:"data"`
		MimeType string `json:"mimeType"`
	}
	if err := json.Unmarshal([]byte(imagesJSON), &gotImages); err != nil {
		t.Fatalf("unmarshal images JSON: %v (raw=%s)", err, imagesJSON)
	}
	if len(gotImages) != 2 {
		t.Fatalf("len(images) = %d, want 2", len(gotImages))
	}

	wantPNG := base64.StdEncoding.EncodeToString(pngBytes)
	wantJPEG := base64.StdEncoding.EncodeToString(jpegBytes)
	if gotImages[0].Type != "image" || gotImages[0].MimeType != "image/png" || gotImages[0].Data != wantPNG {
		t.Fatalf("image[0] mismatch: type=%q mimeType=%q dataMatch=%v", gotImages[0].Type, gotImages[0].MimeType, gotImages[0].Data == wantPNG)
	}
	if gotImages[1].Type != "image" || gotImages[1].MimeType != "image/jpeg" || gotImages[1].Data != wantJPEG {
		t.Fatalf("image[1] mismatch: type=%q mimeType=%q dataMatch=%v", gotImages[1].Type, gotImages[1].MimeType, gotImages[1].Data == wantJPEG)
	}
}

func TestConversationHardDeleteRemovesAttachmentFilesEndToEnd(t *testing.T) {
	env := newTestEnv(t, 64)

	createConv := func() string {
		r, err := http.Post(env.server.URL+"/api/v1/conversations", "application/json", strings.NewReader(`{}`))
		if err != nil {
			t.Fatalf("create conversation: %v", err)
		}
		defer r.Body.Close()
		var c store.Conversation
		_ = json.NewDecoder(r.Body).Decode(&c)
		return c.ID
	}
	upload := func() string {
		r := uploadRawAttachment(t, env.server.URL, "image/png", makeTestPNG(t, 6, 6))
		defer r.Body.Close()
		var out uploadAttachmentResponse
		_ = json.NewDecoder(r.Body).Decode(&out)
		return out.ID
	}

	conv1 := createConv()
	conv2 := createConv()
	att1 := upload()
	att2 := upload()
	attOrphan := upload()

	// Attach att1 to conv1 and att2 to conv2.
	for _, pair := range [][2]string{{conv1, att1}, {conv2, att2}} {
		resp, err := http.Post(env.server.URL+"/api/v1/conversations/"+pair[0]+"/messages",
			"application/json", strings.NewReader(`{"body":"photo","attachment_ids":["`+pair[1]+`"]}`))
		if err != nil {
			t.Fatalf("post message: %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("post message status = %d, want 201", resp.StatusCode)
		}
	}

	path1 := filepath.Join(env.cfg.AttachmentsDir(), att1)
	path2 := filepath.Join(env.cfg.AttachmentsDir(), att2)
	pathOrphan := filepath.Join(env.cfg.AttachmentsDir(), attOrphan)
	for _, p := range []string{path1, path2, pathOrphan} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("expected attachment file %s before delete: %v", p, err)
		}
	}

	// Hard-delete conv1.
	delReq, _ := http.NewRequest(http.MethodDelete, env.server.URL+"/api/v1/conversations/"+conv1, nil)
	delResp, err := http.DefaultClient.Do(delReq)
	if err != nil {
		t.Fatalf("DELETE conv1: %v", err)
	}
	delResp.Body.Close()
	if delResp.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE conv1 status = %d, want 204", delResp.StatusCode)
	}

	// att1 must be deleted from disk and SQLite.
	if _, err := os.Stat(path1); !os.IsNotExist(err) {
		t.Fatalf("expected %s to be deleted after hard delete, stat err = %v", path1, err)
	}
	if _, err := env.store.GetAttachment(context.Background(), att1); err != store.ErrNotFound {
		t.Fatalf("expected att1 SQLite row removed, got err = %v", err)
	}

	// att2 and attOrphan must remain intact.
	for _, p := range []string{path2, pathOrphan} {
		if _, err := os.Stat(p); err != nil {
			t.Fatalf("expected unrelated attachment %s to survive: %v", p, err)
		}
	}
}

func TestOrphanAttachmentPurge24HourAndBackgroundWorker(t *testing.T) {
	t.Run("24_hour_default_cutoff", func(t *testing.T) {
		env := newTestEnv(t, 32)

		convResp, _ := http.Post(env.server.URL+"/api/v1/conversations", "application/json", strings.NewReader(`{}`))
		var conv store.Conversation
		_ = json.NewDecoder(convResp.Body).Decode(&conv)
		convResp.Body.Close()

		r1 := uploadRawAttachment(t, env.server.URL, "image/png", makeTestPNG(t, 6, 6))
		var attAttached uploadAttachmentResponse
		_ = json.NewDecoder(r1.Body).Decode(&attAttached)
		r1.Body.Close()

		r2 := uploadRawAttachment(t, env.server.URL, "image/png", makeTestPNG(t, 6, 6))
		var attOrphan uploadAttachmentResponse
		_ = json.NewDecoder(r2.Body).Decode(&attOrphan)
		r2.Body.Close()

		msgResp, _ := http.Post(env.server.URL+"/api/v1/conversations/"+conv.ID+"/messages",
			"application/json", strings.NewReader(`{"body":"keep this","attachment_ids":["`+attAttached.ID+`"]}`))
		msgResp.Body.Close()

		ctx := context.Background()

		// At +23 hours, nothing should be purged (default purge age is 24h).
		purged, err := env.chat.PurgeOrphanAttachments(ctx, time.Now().UTC().Add(23*time.Hour))
		if err != nil {
			t.Fatalf("PurgeOrphanAttachments(+23h): %v", err)
		}
		if purged != 0 {
			t.Fatalf("purged at +23h = %d, want 0", purged)
		}

		// At +25 hours, the unattached upload must be purged from both disk and SQLite,
		// while the attached file stays untouched.
		purged, err = env.chat.PurgeOrphanAttachments(ctx, time.Now().UTC().Add(25*time.Hour))
		if err != nil {
			t.Fatalf("PurgeOrphanAttachments(+25h): %v", err)
		}
		if purged != 1 {
			t.Fatalf("purged at +25h = %d, want 1", purged)
		}

		orphanPath := filepath.Join(env.cfg.AttachmentsDir(), attOrphan.ID)
		if _, err := os.Stat(orphanPath); !os.IsNotExist(err) {
			t.Fatalf("expected orphan file %s removed, stat err = %v", orphanPath, err)
		}
		if _, err := env.store.GetAttachment(ctx, attOrphan.ID); err != store.ErrNotFound {
			t.Fatalf("expected orphan DB row removed, err = %v", err)
		}

		// Attached image must still be served with 200 OK.
		getResp, err := http.Get(env.server.URL + "/api/v1/conversations/" + conv.ID + "/attachments/" + attAttached.ID)
		if err != nil {
			t.Fatalf("GET attached image: %v", err)
		}
		getResp.Body.Close()
		if getResp.StatusCode != http.StatusOK {
			t.Fatalf("GET attached image after orphan purge status = %d, want 200", getResp.StatusCode)
		}
	})

	t.Run("background_cleanup_worker", func(t *testing.T) {
		env := newTestEnv(t, 32, func(c *config.Config) {
			c.Attachments.PurgeAge = config.Duration{Duration: 40 * time.Millisecond}
		})
		env.chat.StartAttachmentCleanup(15 * time.Millisecond)

		convResp, _ := http.Post(env.server.URL+"/api/v1/conversations", "application/json", strings.NewReader(`{}`))
		var conv store.Conversation
		_ = json.NewDecoder(convResp.Body).Decode(&conv)
		convResp.Body.Close()

		rAttached := uploadRawAttachment(t, env.server.URL, "image/png", makeTestPNG(t, 6, 6))
		var attAttached uploadAttachmentResponse
		_ = json.NewDecoder(rAttached.Body).Decode(&attAttached)
		rAttached.Body.Close()

		msgResp, _ := http.Post(env.server.URL+"/api/v1/conversations/"+conv.ID+"/messages",
			"application/json", strings.NewReader(`{"body":"attached","attachment_ids":["`+attAttached.ID+`"]}`))
		msgResp.Body.Close()

		rOrphan := uploadRawAttachment(t, env.server.URL, "image/png", makeTestPNG(t, 6, 6))
		var attOrphan uploadAttachmentResponse
		_ = json.NewDecoder(rOrphan.Body).Decode(&attOrphan)
		rOrphan.Body.Close()

		orphanPath := filepath.Join(env.cfg.AttachmentsDir(), attOrphan.ID)
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			_, statErr := os.Stat(orphanPath)
			_, dbErr := env.store.GetAttachment(context.Background(), attOrphan.ID)
			if os.IsNotExist(statErr) && dbErr == store.ErrNotFound {
				break
			}
			time.Sleep(15 * time.Millisecond)
		}

		if _, err := os.Stat(orphanPath); !os.IsNotExist(err) {
			t.Fatalf("background worker did not remove orphan file %s (stat err = %v)", orphanPath, err)
		}
		if _, err := env.store.GetAttachment(context.Background(), attOrphan.ID); err != store.ErrNotFound {
			t.Fatalf("background worker did not remove orphan DB row (err = %v)", err)
		}
		if _, err := os.Stat(filepath.Join(env.cfg.AttachmentsDir(), attAttached.ID)); err != nil {
			t.Fatalf("background worker erroneously deleted attached file: %v", err)
		}
	})
}
