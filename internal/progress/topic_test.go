package progress_test

import (
	"testing"

	"github.com/bowmanjd/attache/internal/progress"
	"github.com/bowmanjd/attache/internal/prompts"
)

func TestCleanTopic(t *testing.T) {
	for _, tc := range []struct{ raw, source, want string }{
		{"heat pump vs gas furnace costs", "would a heat pump save money", "heat pump vs gas furnace costs"},
		{" \"Library closing times.\"\n\nThe user", "the library site says 8 pm", "Library closing times"},
		{"dishwasher clogs</think>dishwasher", "Dishwasher not draining", "dishwasher clogs"},
		{"weather radar and 10-day forecast and storm watch", "Boston weather radar", "weather radar and 10-day forecast"},
		{"C is a knave", "So C must be a knave", ""},
		{"sky color explanation", "Let me think again. Try a different way.", ""},
		{"the gracchi and marius army reforms that led to a long civil war", "the Gracchi, Marius", ""},
		{"one two three four five six seven eight nine", "three", ""},
		{"", "anything", ""},
	} {
		if got := progress.CleanTopic(tc.raw, tc.source); got != tc.want {
			t.Errorf("CleanTopic(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func TestDefaultTopicPromptsAndPhrases(t *testing.T) {
	lib := prompts.New("")
	for _, name := range []string{"progress-thinking-topic", "progress-search-topic"} {
		instructions, examples := progress.ParseTopicPrompt(lib.Render(name, nil))
		if instructions == "" || len(examples) < 3 {
			t.Errorf("%s: instructions %q, %d examples", name, instructions, len(examples))
		}
		for _, ex := range examples {
			if ex.Text == "" || ex.Topic == "" {
				t.Errorf("%s: incomplete example %+v", name, ex)
			}
		}
	}
	p := progress.Parse(lib.Render("progress-phrases", nil))
	if got := p.WithTopic("thinking topic", "soup"); got != "I'm still thinking about soup." {
		t.Errorf("thinking topic = %q", got)
	}
	if got := p.WithTopic("attache web search found", "soup"); got != "I found results about soup." {
		t.Errorf("search topic = %q", got)
	}
	// "attache *" also matches this name, but has no place for a topic.
	if got := p.WithTopic("browser_click found", "soup"); got != "" {
		t.Errorf("browser topic = %q", got)
	}
}
