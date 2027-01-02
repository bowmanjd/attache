package web_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bowmanjd/attache/internal/chat"
)

var thinkingInput = regexp.MustCompile(`name="thinking" value="([a-z]*)"`)

type thinkingEnv struct {
	t     *testing.T
	srv   *httptest.Server
	chat  *chat.Service
	proxy *webMockProxy
}

func newThinkingEnv(t *testing.T) *thinkingEnv {
	return newThinkingEnvWith(t, "")
}

func newThinkingEnvWith(t *testing.T, agentBinary string) *thinkingEnv {
	proxy := newWebMockProxy()
	proxy.agentBinary = agentBinary
	proxy.target = "medium"
	proxy.candidates = map[string]string{"medium": "loaded", "smart-pi": "unloaded"}
	srv, svc, cleanup := newWebModelsTestServer(t, proxy)
	t.Cleanup(cleanup)
	return &thinkingEnv{t, srv, svc, proxy}
}

// load changes the loaded model the way another program would.
func (e *thinkingEnv) load(preset string) {
	e.proxy.mu.Lock()
	defer e.proxy.mu.Unlock()
	for k := range e.proxy.candidates {
		e.proxy.candidates[k] = "unloaded"
	}
	e.proxy.target = preset
	e.proxy.candidates[preset] = "loaded"
}

func (e *thinkingEnv) do(method, path string, form url.Values) (*http.Response, string) {
	e.t.Helper()
	req, err := http.NewRequest(method, e.srv.URL+path, strings.NewReader(form.Encode()))
	if err != nil {
		e.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode >= 400 {
		e.t.Fatalf("%s %s = %d: %s", method, path, resp.StatusCode, body)
	}
	return resp, string(body)
}

func (e *thinkingEnv) newChatLevel() string {
	e.t.Helper()
	_, page := e.do(http.MethodGet, "/", nil)
	m := thinkingInput.FindStringSubmatch(page)
	if m == nil {
		e.t.Fatal("the new chat page has no thinking level")
	}
	return m[1]
}

func (e *thinkingEnv) startChat(level string) string {
	e.t.Helper()
	resp, body := e.do(http.MethodPost, "/ui/conversations", url.Values{"body": {"Hello"}, "thinking": {level}})
	id, ok := strings.CutPrefix(resp.Header.Get("HX-Redirect"), "/c/")
	if !ok {
		e.t.Fatalf("no redirect to the new chat: %s", body)
	}
	e.waitIdle(id)
	return id
}

func (e *thinkingEnv) send(id, body string) {
	e.t.Helper()
	e.do(http.MethodPost, "/ui/conversations/"+id+"/messages", url.Values{"body": {body}})
	e.waitIdle(id)
}

func (e *thinkingEnv) waitIdle(id string) {
	e.t.Helper()
	for deadline := time.Now().Add(20 * time.Second); e.chat.IsStreaming(id); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			e.t.Fatal("Atty is still answering")
		}
	}
}

func (e *thinkingEnv) level(id string) string {
	e.t.Helper()
	st, err := e.chat.ModelsState(context.Background(), "alice", id)
	if err != nil {
		e.t.Fatal(err)
	}
	return st.ThinkingLevel
}

func TestNewChatsStartWithTheLastUsedThinkingLevel(t *testing.T) {
	e := newThinkingEnv(t)
	if got := e.newChatLevel(); got != "medium" {
		t.Fatalf("first chat starts at %q, want medium", got)
	}
	first := e.startChat("high")
	if got := e.newChatLevel(); got != "high" {
		t.Errorf("after a chat at high, a new chat starts at %q", got)
	}
	e.do(http.MethodPost, "/ui/conversations/"+first+"/model", url.Values{"thinking": {"low"}})
	if got := e.newChatLevel(); got != "low" {
		t.Errorf("after choosing low in a chat, a new chat starts at %q", got)
	}
	e.send(first, "/thinking off")
	if got := e.newChatLevel(); got != "off" {
		t.Errorf("after /thinking off, a new chat starts at %q", got)
	}
	st, err := e.chat.ModelsStateForUI(context.Background(), "bob", "")
	if err != nil || st.ThinkingLevel != "medium" {
		t.Errorf("another Member starts at %q, %v; want medium", st.ThinkingLevel, err)
	}
}

func TestSettingsPageFixesTheThinkingLevelPerModel(t *testing.T) {
	e := newThinkingEnv(t)
	e.startChat("low")
	_, page := e.do(http.MethodGet, "/settings", nil)
	if !strings.Contains(page, `<select name="level:medium">`) || !strings.Contains(page, `<option value="" selected>Last used (Low)</option>`) {
		t.Fatalf("settings page lacks the Medium model's level:\n%s", page)
	}
	for _, model := range []string{"smart-pi", "fast"} {
		if !strings.Contains(page, `<select name="level:`+model+`">`) {
			t.Errorf("settings page lacks %s", model)
		}
	}
	if strings.Count(page, `<option value="" selected>Last used (none yet, starts at Medium)</option>`) != 2 {
		t.Error("settings page does not say which models have no last used level")
	}

	_, saved := e.do(http.MethodPost, "/ui/thinking-settings", url.Values{"level:medium": {"high"}})
	if !strings.Contains(saved, "Saved.") || !strings.Contains(saved, `<option value="high" selected>High</option>`) {
		t.Fatalf("saving returned:\n%s", saved)
	}
	id := e.startChat("off")
	if got := e.newChatLevel(); got != "high" {
		t.Errorf("new chat starts at %q, want the fixed level high", got)
	}
	if got := e.level(id); got != "off" {
		t.Errorf("the chat itself is at %q, want off", got)
	}
	if _, body := e.do(http.MethodPost, "/ui/thinking-settings", url.Values{"level:medium": {"max"}}); !strings.Contains(body, `role="alert"`) {
		t.Error("an unavailable level was accepted")
	}
	e.do(http.MethodPost, "/ui/thinking-settings", url.Values{"level:medium": {""}})
	if got := e.newChatLevel(); got != "off" {
		t.Errorf("back on last used, a new chat starts at %q, want off", got)
	}
}

func TestChatKeepsItsThinkingLevelOnlyWhileTheModelStays(t *testing.T) {
	e := newThinkingEnv(t)
	old := e.startChat("high")
	e.startChat("low")
	if got := e.level(old); got != "high" {
		t.Fatalf("a level used elsewhere changed this chat to %q", got)
	}

	// A model that came and went between two messages changes nothing.
	e.load("smart-pi")
	if got := e.level(old); got != "medium" {
		t.Errorf("with another model, the chat shows %q, want that model's default medium", got)
	}
	e.load("medium")
	e.send(old, "Still there?")
	if got := e.level(old); got != "high" {
		t.Errorf("the chat went from high to %q although its model is the same", got)
	}

	// After a message to another model, the chat uses the default of the next one.
	e.load("smart-pi")
	e.send(old, "Hello, other model")
	e.load("medium")
	e.send(old, "And back")
	if got := e.level(old); got != "low" {
		t.Errorf("after changing models the chat is at %q, want the last used level low", got)
	}
	log, err := os.ReadFile(e.proxy.agentLog)
	if err != nil {
		t.Fatal(err)
	}
	var levels []string
	for _, m := range regexp.MustCompile(`(?:--thinking|set_thinking_level\S*) (\w+)`).FindAllStringSubmatch(string(log), -1) {
		levels = append(levels, m[1])
	}
	if want := []string{"high", "low", "medium", "low"}; !slices.Equal(levels, want) {
		t.Errorf("agents were given levels %v, want %v in:\n%s", levels, want, log)
	}
	if got := e.newChatLevel(); got != "low" {
		t.Errorf("changing models changed the last used level to %q", got)
	}
}

func TestModelMenuMarksTheLoadedModel(t *testing.T) {
	e := newThinkingEnv(t)
	const mark = ` <small data-variant="loaded">● Loaded</small></button>`
	_, page := e.do(http.MethodGet, "/", nil)
	if !strings.Contains(page, ">Medium"+mark) || strings.Count(page, mark) != 1 || !strings.Contains(page, `aria-label="Model: Medium.`) {
		t.Errorf("new chat does not select and mark the loaded model:\n%s", page)
	}
	e.load("smart-pi")
	if _, page = e.do(http.MethodGet, "/", nil); !strings.Contains(page, ">Smart-no-think"+mark) || strings.Contains(page, ">Medium"+mark) {
		t.Error("the mark did not follow the loaded model")
	}
}
