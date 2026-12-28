package httpapi_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/bowmanjd/attache/internal/config"
)

func livePayload(text string) map[string]any {
	return map[string]any{
		"model":  "attache",
		"stream": true,
		"messages": []map[string]any{
			{"role": "system", "content": "satellite_id=assist_satellite.kitchen_dot"},
			{"role": "user", "content": text},
		},
	}
}

func TestLiveProgressIsSpokenButNeverStoredOrSentToTheAgent(t *testing.T) {
	env := newLiveVoiceTestEnv(t, 5*time.Second)
	env.cfg.Voice.ProgressInterval = config.Duration{Duration: 200 * time.Millisecond}
	headers := map[string]string{"X-HA-Conversation-Id": "ha-progress"}

	resp, err := env.postChatCompletions(context.Background(), env.haSecret, headers, livePayload("LIVE_SEARCH please"))
	if err != nil {
		t.Fatal(err)
	}
	chunks, done, _ := readOpenAISSE(t, resp)
	if !done || len(chunks) < 4 {
		t.Fatalf("done = %v, chunks = %q", done, chunks)
	}
	// The sentence before the tool arrives on its own, padded so that it is spoken at once.
	if got := chunks[0]; strings.TrimSpace(got) != "Let me look that up for you." || len(got) <= 60 {
		t.Errorf("first chunk = %q", got)
	}
	for _, got := range chunks[1 : len(chunks)-1] {
		if !strings.Contains(got, "still") && !strings.Contains(got, "a little while") {
			t.Errorf("expected a status phrase, got %q", got)
		}
	}
	if got := chunks[len(chunks)-1]; strings.TrimSpace(got) != "The search found your answer." {
		t.Errorf("last chunk = %q", got)
	}

	// The fake agent echoes its whole prompt, which must hold only the new sentence.
	resp, err = env.postChatCompletions(context.Background(), env.haSecret, headers, livePayload("Next request"))
	if err != nil {
		t.Fatal(err)
	}
	chunks, _, _ = readOpenAISSE(t, resp)
	if got := strings.TrimSpace(strings.Join(chunks, "")); got != "Echo: Next request" {
		t.Errorf("second reply = %q", got)
	}

	binding, err := env.store.GetVoiceBinding(context.Background(), "ha-progress")
	if err != nil {
		t.Fatal(err)
	}
	msgs, err := env.store.ListAllMessages(context.Background(), binding.ConversationID)
	if err != nil {
		t.Fatal(err)
	}
	all := ""
	for _, m := range msgs {
		all += "\n" + m.BodyMarkdown
	}
	for _, phrase := range []string{"still working", "a little while"} {
		if strings.Contains(all, phrase) {
			t.Errorf("status phrase %q was stored", phrase)
		}
	}
}

func TestLiveProgressAfterHandoverIsAnnouncedOnlyWhenIdle(t *testing.T) {
	for _, state := range []string{"idle", "listening"} {
		t.Run(state, func(t *testing.T) {
			t.Parallel()
			env := newLiveVoiceTestEnv(t, 150*time.Millisecond)
			env.satState = state
			env.cfg.Voice.ProgressInterval = config.Duration{Duration: 100 * time.Millisecond}
			env.cfg.Voice.AnnouncedProgressInterval = config.Duration{Duration: 200 * time.Millisecond}

			resp, err := env.postChatCompletions(context.Background(), env.haSecret,
				map[string]string{"X-HA-Conversation-Id": "ha-handover"}, livePayload("LIVE_SEARCH please"))
			if err != nil {
				t.Fatal(err)
			}
			readOpenAISSE(t, resp)

			progress := 0
			timeout := time.After(5 * time.Second)
			for {
				select {
				case ann := <-env.announceCh:
					if strings.Contains(ann.Message, "found your answer") {
						if !ann.Preannounce {
							t.Error("the result should be announced with a chime")
						}
						if (progress > 0) != (state == "idle") {
							t.Errorf("%d status phrases announced while %s", progress, state)
						}
						return
					}
					if ann.Preannounce {
						t.Errorf("status phrase %q was announced with a chime", ann.Message)
					}
					progress++
				case <-timeout:
					t.Fatal("the result was never announced")
				}
			}
		})
	}
}

// newTopicServer stands in for the title model, which names topics.
func newTopicServer(t *testing.T, thinking, search string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct{ Content string }
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		reply := thinking
		if len(req.Messages) > 0 && strings.Contains(req.Messages[0].Content, "search results") {
			reply = search
			if last := req.Messages[len(req.Messages)-1].Content; last != "Roasted parsnips - Example Kitchen\nRosemary oil" {
				t.Errorf("search topic text = %q, want only result titles", last)
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []map[string]any{{"message": map[string]any{"content": reply}, "finish_reason": "stop"}},
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestLiveProgressNamesTopics(t *testing.T) {
	for _, tc := range []struct {
		name, thinking, search string
		want, refuse           []string
	}{
		{"usable", "parsnip soup", "roasted parsnips and rosemary",
			[]string{"I'm still thinking about parsnip soup.", "I found results about roasted parsnips and rosemary."}, nil},
		{"unusable", "parsnip soup is easy to make", "something unrelated",
			[]string{"thinking"}, []string{"easy", "unrelated", "results about"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			env := newLiveVoiceTestEnv(t, 5*time.Second)
			env.cfg.Models.TitleModel = "fast"
			env.cfg.Models.TitleURL = newTopicServer(t, tc.thinking, tc.search).URL
			env.cfg.Voice.ProgressInterval = config.Duration{Duration: 300 * time.Millisecond}

			resp, err := env.postChatCompletions(context.Background(), env.haSecret,
				map[string]string{"X-HA-Conversation-Id": "ha-topic"}, livePayload("PONDER dinner"))
			if err != nil {
				t.Fatal(err)
			}
			chunks, _, _ := readOpenAISSE(t, resp)
			spoken := strings.Join(chunks, "")
			for _, want := range append(tc.want, "Roast the parsnips first.") {
				if !strings.Contains(spoken, want) {
					t.Errorf("%q was not spoken in %q", want, chunks)
				}
			}
			for _, refuse := range tc.refuse {
				if strings.Contains(spoken, refuse) {
					t.Errorf("%q was spoken in %q", refuse, chunks)
				}
			}
			if last := strings.TrimSpace(chunks[len(chunks)-1]); last != "Roast the parsnips first." {
				t.Errorf("a phrase followed the answer: %q", last)
			}
		})
	}
}
