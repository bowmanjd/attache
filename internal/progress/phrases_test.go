package progress_test

import (
	"testing"

	"github.com/bowmanjd/attache/internal/progress"
	"github.com/bowmanjd/attache/internal/prompts"
)

func TestStatusUsesThePhraseForEachActivity(t *testing.T) {
	p := progress.Parse(prompts.New("").Render("progress-phrases", nil))
	for tool, want := range map[string]string{
		"":                 "I'm thinking about that now.",
		"web_search":       "I'm searching the web now.",
		"browser_click":    "I'm using the web browser now.",
		"switch_model":     "I'm working on that now.",
		"some_future_tool": "I'm working on that now.",
	} {
		if got := p.Status(tool, "fallback"); got != want {
			t.Errorf("Status(%q) = %q, want %q", tool, got, want)
		}
	}
	if got := progress.Parse("").Status("web_search", "Using web_search..."); got != "Using web_search..." {
		t.Errorf("with no phrases: %q", got)
	}
}
