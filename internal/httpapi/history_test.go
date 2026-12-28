package httpapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/bowmanjd/attache/internal/store"
)

func (e *liveVoiceTestEnv) callHistory(t *testing.T, token, action string, req map[string]any) (string, int) {
	t.Helper()
	body, _ := json.Marshal(req)
	r, _ := http.NewRequest(http.MethodPost, e.server.URL+"/internal/agent/history/"+action, bytes.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return string(raw), resp.StatusCode
}

// saveConversation adds a Conversation whose messages were all sent at noon,
// local time, some days ago. Messages alternate between the owner and Atty.
func (e *liveVoiceTestEnv) saveConversation(t *testing.T, owner, title string, daysAgo int, messages ...string) string {
	t.Helper()
	ctx := context.Background()
	conv, err := e.store.CreateConversation(ctx, store.CreateConversationParams{Owner: owner, Title: title, Origin: "web"})
	if err != nil {
		t.Fatal(err)
	}
	for i, body := range messages {
		kind, name := "member", owner
		if i%2 == 1 {
			kind, name = "agent", "Atty"
		}
		msg, err := e.store.CreateMessage(ctx, store.CreateMessageParams{
			ConversationID: conv.ID, SenderKind: kind, SenderDisplayName: name, BodyMarkdown: body, SentToAgent: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.DB().Exec(`UPDATE messages SET created_at = ? WHERE id = ?`,
			noon(daysAgo).UTC().Format(time.RFC3339), msg.ID); err != nil {
			t.Fatal(err)
		}
	}
	return conv.ID
}

func noon(daysAgo int) time.Time {
	now := time.Now()
	return time.Date(now.Year(), now.Month(), now.Day()-daysAgo, 12, 0, 0, 0, time.Local)
}

var resultID = regexp.MustCompile(`(?m)^id: (\S+)$`)

func TestAgentSearchesPastConversations(t *testing.T) {
	t.Parallel()
	env := newLiveVoiceTestEnv(t, 5*time.Second)
	otters := env.saveConversation(t, "alice", "Sea animals", 9,
		"Do otters hold paws?", "Yes, sea otters hold paws while they sleep, so they do not drift apart.")
	kelp := env.saveConversation(t, "bob", "Kelp", 5, "What eats the kelp?", "Sea urchins do.")
	porch := env.saveConversation(t, "household", "Porch light", 2, "Turn it on", "Done.")
	// The searching Conversation must not find itself.
	token := env.agentToken(t, "household", "voice_live")

	day := func(daysAgo int) string { return noon(daysAgo).Format(time.DateOnly) }
	for _, tc := range []struct {
		name string
		req  map[string]any
		want []string
		text string
	}{
		{"no words lists the newest first", map[string]any{}, []string{porch, kelp, otters}, "First message, from bob"},
		{"every member's messages", map[string]any{"words": "otter"}, []string{otters}, "sea otters hold paws while they sleep"},
		{"more matching words rank first", map[string]any{"words": "sea paws"}, []string{otters, kelp}, "Words not found in it: paws"},
		{"plural finds singular in a title", map[string]any{"words": "Lights!"}, []string{porch}, "Title: Porch light"},
		{"one day, both ends included", map[string]any{"from": day(5), "to": day(5)}, []string{kelp}, ""},
		{"words and dates", map[string]any{"words": "sea", "from": day(6)}, []string{kelp}, ""},
		{"dates apply to titles", map[string]any{"words": "porch", "to": day(3)}, nil, "No other saved conversations match"},
		{"limit", map[string]any{"limit": 1}, []string{porch}, "Found 3, newest first. Showing the first 1."},
		{"nothing", map[string]any{"words": "hello"}, nil, "No other saved conversations match"},
		{"search syntax is plain text", map[string]any{"words": `NOT "otter* (`}, []string{otters, kelp}, ""},
	} {
		text, status := env.callHistory(t, token, "search", tc.req)
		var got []string
		for _, m := range resultID.FindAllStringSubmatch(text, -1) {
			got = append(got, m[1])
		}
		if tc.name == "search syntax is plain text" {
			got, tc.want = got[:min(len(got), 1)], tc.want[:1]
		}
		if status != http.StatusOK || !slices.Equal(got, tc.want) || !strings.Contains(text, tc.text) {
			t.Errorf("%s: status %d, got %v, want %v with %q in:\n%s", tc.name, status, got, tc.want, tc.text, text)
		}
	}

	for _, req := range []map[string]any{{"from": "yesterday"}, {"words": "?!"}} {
		if text, status := env.callHistory(t, token, "search", req); status != http.StatusBadRequest {
			t.Errorf("search %v = %d %s, want 400", req, status, text)
		}
	}
	if _, status := env.callHistory(t, "wrong", "search", nil); status != http.StatusUnauthorized {
		t.Errorf("wrong token = %d, want 401", status)
	}
}

func TestAgentReadsPastConversation(t *testing.T) {
	t.Parallel()
	env := newLiveVoiceTestEnv(t, 5*time.Second)
	id := env.saveConversation(t, "alice", "Porch", 1, "Turn it off", "The porch light is off.")
	at := noon(1).UTC().Format("2006-01-02T15:04:05.100Z")
	session := filepath.Join(t.TempDir(), "session.jsonl")
	if err := os.WriteFile(session, []byte(strings.Join([]string{
		`{"type":"message","id":"e1","parentId":null,"timestamp":"` + at + `","message":{"role":"user","content":"Turn it off"}}`,
		`{"type":"message","id":"e2","parentId":"e1","timestamp":"` + at + `","message":{"role":"assistant","content":[{"type":"toolCall","id":"c1","name":"ha_call","arguments":{"entity":"light.porch"}}]}}`,
	}, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := env.store.SetConversationAgentFilePath(context.Background(), id, session); err != nil {
		t.Fatal(err)
	}
	token := env.agentToken(t, "bob", "web")

	text, status := env.callHistory(t, token, "read", map[string]any{"id": "https://attache.example/c/" + id})
	if status != http.StatusOK || !strings.Contains(text, "Turn it off") || !strings.Contains(text, "The porch light is off.") ||
		!strings.Contains(text, noon(1).Format("2006-01-02 15:04")) || strings.Contains(text, "ha_call") {
		t.Errorf("read = %d\n%s", status, text)
	}
	text, _ = env.callHistory(t, token, "read", map[string]any{"id": id, "include_steps": true})
	if call, answer := strings.Index(text, "light.porch"), strings.Index(text, "is off."); call < 0 || answer < call {
		t.Errorf("the tool call should come before the answer:\n%s", text)
	}
	if _, status := env.callHistory(t, token, "read", map[string]any{"id": "conv_missing"}); status != http.StatusNotFound {
		t.Errorf("unknown conversation = %d, want 404", status)
	}
	if _, status := env.callHistory(t, token, "read", map[string]any{"id": id, "start_at": 3}); status != http.StatusBadRequest {
		t.Errorf("start_at past the end = %d, want 400", status)
	}
}

func TestAgentReadsLongConversationInParts(t *testing.T) {
	t.Parallel()
	env := newLiveVoiceTestEnv(t, 5*time.Second)
	long := strings.Repeat("é", 14_000)
	id := env.saveConversation(t, "alice", "Long", 1, "one "+long, "two "+long, "three "+long, strings.Repeat("x", 25_000)+"four")
	token := env.agentToken(t, "alice", "web")

	first, _ := env.callHistory(t, token, "read", map[string]any{"id": id})
	if !strings.Contains(first, "two é") || strings.Contains(first, "three é") || !strings.Contains(first, "start_at 3. The end is 4.") {
		t.Errorf("first part ends with %q", first[max(0, len(first)-200):])
	}
	second, _ := env.callHistory(t, token, "read", map[string]any{"id": id, "start_at": 3})
	if strings.Contains(second, "two é") || !strings.Contains(second, "three é") || !strings.Contains(second, "start_at 4") {
		t.Errorf("second part ends with %q", second[max(0, len(second)-200):])
	}
	last, _ := env.callHistory(t, token, "read", map[string]any{"id": id, "start_at": 4})
	if !strings.Contains(last, "[5004 more characters]") || strings.Contains(last, "start_at") {
		t.Errorf("last part ends with %q", last[max(0, len(last)-200):])
	}
}
