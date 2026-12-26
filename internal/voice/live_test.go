package voice_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/bowmanjd/attache/internal/voice"
)

func TestParseLiveRequestMessagesExtractsMetadataAndNewestUserOnly(t *testing.T) {
	raw := `{
		"model": "attache",
		"stream": true,
		"messages": [
			{"role": "system", "content": "Placeholder local_openai system prompt to ignore."},
			{"role": "user", "content": "Earlier turn from House Voice Agent"},
			{"role": "assistant", "content": "Turned off the living room lamp."},
			{"role": "system", "content": "# Contextual information to assist with the following user request\nsatellite_id=assist_satellite.kitchen_dot\nhome_slot_entity=select.kitchen_dot_assistant\nhome_slot_state=Attaché Pipeline\narea=Kitchen\n"},
			{"role": "user", "content": "What is on the calendar tomorrow?"}
		]
	}`

	var req voice.ChatCompletionsRequest
	if err := json.Unmarshal([]byte(raw), &req); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	userMsg, meta, err := voice.ParseLiveRequestMessages(req.Messages)
	if err != nil {
		t.Fatalf("ParseLiveRequestMessages: %v", err)
	}
	if userMsg != "What is on the calendar tomorrow?" {
		t.Fatalf("userMsg = %q, want newest user message only", userMsg)
	}
	if meta.SatelliteID != "assist_satellite.kitchen_dot" {
		t.Errorf("SatelliteID = %q", meta.SatelliteID)
	}
	if meta.HomeSlotEntity != "select.kitchen_dot_assistant" {
		t.Errorf("HomeSlotEntity = %q", meta.HomeSlotEntity)
	}
	if meta.HomeSlotState != "Attaché Pipeline" {
		t.Errorf("HomeSlotState = %q", meta.HomeSlotState)
	}
	if meta.Area != "Kitchen" {
		t.Errorf("Area = %q", meta.Area)
	}
}

func TestParseLiveRequestMessagesSupportsArrayContent(t *testing.T) {
	raw := `{
		"model": "attache",
		"stream": false,
		"messages": [
			{"role": "user", "content": [{"type": "text", "text": "Hello from array content."}]}
		]
	}`

	var req voice.ChatCompletionsRequest
	if err := json.Unmarshal([]byte(raw), &req); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	userMsg, _, err := voice.ParseLiveRequestMessages(req.Messages)
	if err != nil {
		t.Fatalf("ParseLiveRequestMessages: %v", err)
	}
	if userMsg != "Hello from array content." {
		t.Fatalf("userMsg = %q, want %q", userMsg, "Hello from array content.")
	}
}

func TestLiveSpeechBufferStreamsEarlySentenceAndStripsSplitMarkdown(t *testing.T) {
	buf := voice.NewLiveSpeechBuffer()

	// Pre-tool 65+ character sentence should flush immediately once terminated by ". ".
	early := "Let me check the thermostat and kitchen lights right now, it will take just a second. "
	chunks := buf.Push(early)
	if len(chunks) != 1 || chunks[0] != strings.TrimSpace(early) {
		t.Fatalf("early sentence chunks = %#v, want 1 flushed sentence", chunks)
	}

	// Bold and link split across tiny deltas must not leak raw Markdown.
	var got []string
	for _, delta := range []string{
		"Check **this ",
		"great [guide](https://example.com)** now. ",
		"Here is `inline_code`.\n\n",
		"```go\nfmt.Println(1)\n```\n\n",
		"All done.",
	} {
		got = append(got, buf.Push(delta)...)
	}
	got = append(got, buf.Flush()...)

	joined := strings.Join(got, " ")
	for _, forbidden := range []string{"**", "```", "https://example.com", "`"} {
		if strings.Contains(joined, forbidden) {
			t.Errorf("spoken output contains raw Markdown %q: %q", forbidden, joined)
		}
	}
	for _, want := range []string{"Check this great guide now.", "Here is inline_code.", "fmt.Println(1)", "All done."} {
		if !strings.Contains(joined, want) {
			t.Errorf("spoken output missing %q: %q", want, joined)
		}
	}
}
