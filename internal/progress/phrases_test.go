package progress_test

import (
	"testing"

	"github.com/bowmanjd/attache/internal/progress"
	"github.com/bowmanjd/attache/internal/prompts"
)

func TestActivityNamesAttachesOwnCommands(t *testing.T) {
	for _, tc := range []struct{ tool, command, want string }{
		{"bash", "attache browser open https://example.org && attache browser snapshot", "attache browser open"},
		{"bash", "cd /tmp\nattache  history search soup", "attache history search"},
		{"bash", "attache browse --task-id task_0123456789abcdef 'Go on'", "attache browse"},
		{"bash", "attache research --help", "attache research"},
		{"bash", "ls /var/lib/attache | head", "bash"},
		{"bash", "", "bash"},
		{"read", "attache browser", "read"},
	} {
		if got := progress.Activity(tc.tool, tc.command); got != tc.want {
			t.Errorf("Activity(%q, %q) = %q, want %q", tc.tool, tc.command, got, tc.want)
		}
	}
}

func TestStatusUsesThePhraseForEachActivity(t *testing.T) {
	p := progress.Parse(prompts.New("").Render("progress-phrases", nil))
	for tool, want := range map[string]string{
		"":                      "I'm thinking about that now.",
		"attache web search":    "I'm searching the web now.",
		"attache browser click": "I'm using the web browser now.",
		"attache browse":        "I'm using the web browser now.",
		"switch_model":          "I'm working on that now.",
		"some_future_tool":      "I'm working on that now.",
	} {
		if got := p.Status(tool, "fallback"); got != want {
			t.Errorf("Status(%q) = %q, want %q", tool, got, want)
		}
	}
	if got := progress.Parse("").Status("web_search", "Using web_search..."); got != "Using web_search..." {
		t.Errorf("with no phrases: %q", got)
	}
}
