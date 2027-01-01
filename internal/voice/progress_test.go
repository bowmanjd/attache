package voice

import (
	"strings"
	"testing"
	"time"

	"github.com/bowmanjd/attache/internal/progress"
	"github.com/bowmanjd/attache/internal/prompts"
)

func defaultProgressSections() progress.Phrases {
	return progress.Parse(prompts.New("").Render("progress-phrases", nil))
}

func TestDefaultProgressPhrasesAreLongEnoughToBeSpoken(t *testing.T) {
	count := 0
	for _, section := range defaultProgressSections() {
		for _, phrase := range section.Phrases {
			count++
			if len(strings.Fields(phrase)) < 5 {
				t.Errorf("%q has fewer than five words", phrase)
			}
			if strings.HasSuffix(phrase, "?") {
				t.Errorf("%q would reopen the microphone", phrase)
			}
		}
	}
	if count == 0 {
		t.Fatal("no phrases")
	}
}

func TestProgressMentionsEachToolOnceThenRepeats(t *testing.T) {
	p := newLiveProgress(defaultProgressSections(), time.Hour)
	defer p.timer.Stop()

	if got := p.next(time.Hour); got != "I'm thinking about that now." {
		t.Errorf("before any tool: %q", got)
	}
	p.toolStarted("attache web search")
	if got := p.next(time.Hour); got != "I'm searching the web now." {
		t.Errorf("first search: %q", got)
	}
	p.toolStarted("attache web search")
	if got := p.next(time.Hour); got != "I'm still working on that." {
		t.Errorf("second search: %q", got)
	}
	p.toolStarted("attache browser click")
	if got := p.next(time.Hour); got != "I'm using the web browser now." {
		t.Errorf("tool matched by prefix: %q", got)
	}
	p.toolStarted("end_conversation")
	if p.pending >= 0 {
		t.Error("end_conversation should not be mentioned")
	}
	p.thinkingStarted()
	if got := p.next(time.Hour); got != "I'm still thinking about it." {
		t.Errorf("thinking again: %q", got)
	}
}

func TestProgressDoesNotRepeatWhatAttyJustSaid(t *testing.T) {
	p := newLiveProgress(defaultProgressSections(), time.Hour)
	defer p.timer.Stop()
	p.answerArrived()
	p.toolStarted("attache web search")
	if got := p.next(time.Hour); got != "I'm still working on that." {
		t.Errorf("after Atty spoke: %q", got)
	}
}
