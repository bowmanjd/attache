package voice

import (
	"time"

	"github.com/bowmanjd/attache/internal/progress"
)

const (
	firstProgressDelay = 4 * time.Second
	// A tool that finishes within this time is not mentioned.
	toolProgressDelay = time.Second
	// A tool is not mentioned when Atty said something this recently.
	recentSpeech = 3 * time.Second
	// Time for one phrase to be spoken before the next.
	phraseGap = 3 * time.Second

	// Home Assistant starts speaking once a reply is longer than 60 characters, and
	// the speech server speaks a sentence only when more text follows it. Trailing
	// spaces satisfy both and are silent.
	speechPadding = "                                                            "
)

// liveProgress decides what to say, and when, while a live turn has no answer yet.
type liveProgress struct {
	sections progress.Phrases
	interval time.Duration
	timer    *time.Timer

	usingTools bool
	pending    int // section of a tool to mention next, or -1
	mentioned  map[int]bool
	repeats    map[int]int
	lastSpeech time.Time

	topic      string // phrase that names what the model is thinking about
	found      string // phrase that says what a search found
	lastFound  time.Time
	lastPhrase time.Time
}

func newLiveProgress(sections progress.Phrases, interval time.Duration) *liveProgress {
	return &liveProgress{
		sections:  sections,
		interval:  interval,
		timer:     time.NewTimer(min(firstProgressDelay, interval)),
		pending:   -1,
		mentioned: map[int]bool{},
		repeats:   map[int]int{},
	}
}

func (p *liveProgress) thinkingStarted() {
	p.usingTools = false
	p.topic = ""
}

// topicNamed replaces the next plain thinking phrase.
func (p *liveProgress) topicNamed(phrase string) {
	p.topic = phrase
}

// resultsFound says what a search found, unless another search was just described.
func (p *liveProgress) resultsFound(phrase string) {
	if !p.lastFound.IsZero() && time.Since(p.lastFound) < p.interval {
		return
	}
	p.lastFound = time.Now()
	p.found = phrase
	p.timer.Reset(p.soon())
}

// soon is a short wait that lets a quick answer, or the phrase being spoken, finish first.
func (p *liveProgress) soon() time.Duration {
	return min(p.interval, max(toolProgressDelay, phraseGap-time.Since(p.lastPhrase)))
}

func (p *liveProgress) toolStarted(tool string) {
	p.usingTools = true
	p.topic = ""
	idx := p.sections.FindTool(tool)
	if idx < 0 || p.mentioned[idx] || len(p.sections[idx].Phrases) == 0 {
		return
	}
	if !p.lastSpeech.IsZero() && time.Since(p.lastSpeech) < recentSpeech {
		p.mentioned[idx] = true
		return
	}
	p.pending = idx
	p.timer.Reset(p.soon())
}

// answerArrived restarts the wait, since the listener is hearing the answer.
func (p *liveProgress) answerArrived() {
	p.lastSpeech = time.Now()
	p.pending = -1
	p.found = ""
	p.timer.Reset(p.interval)
}

// next returns the phrase to say now, or "", and starts the wait for another.
func (p *liveProgress) next(wait time.Duration) string {
	p.timer.Reset(wait)
	p.lastPhrase = time.Now()
	if phrase := p.found; phrase != "" {
		p.found = ""
		p.pending = -1
		return phrase
	}
	if idx := p.pending; idx >= 0 {
		p.pending = -1
		p.mentioned[idx] = true
		return p.sections[idx].Phrases[0]
	}
	if phrase := p.topic; phrase != "" && !p.usingTools {
		p.topic = ""
		return phrase
	}
	name := progress.Thinking
	if p.usingTools {
		name = progress.Working
	}
	idx := p.sections.Find(name)
	if idx < 0 || len(p.sections[idx].Phrases) == 0 {
		return ""
	}
	phrases := p.sections[idx].Phrases
	phrase := phrases[p.repeats[idx]%len(phrases)]
	p.repeats[idx]++
	return phrase
}
