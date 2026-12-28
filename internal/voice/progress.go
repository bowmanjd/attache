package voice

import (
	"slices"
	"strings"
	"time"
)

const (
	firstProgressDelay = 4 * time.Second
	// A tool that finishes within this time is not mentioned.
	toolProgressDelay = time.Second
	// A tool is not mentioned when Atty said something this recently.
	recentSpeech = 3 * time.Second

	// Home Assistant starts speaking once a reply is longer than 60 characters, and
	// the speech server speaks a sentence only when more text follows it. Trailing
	// spaces satisfy both and are silent.
	speechPadding = "                                                            "
)

type progressSection struct {
	names   []string
	phrases []string
}

// parseProgressPhrases reads the voice-progress-phrases prompt: "- phrase" lines
// under headings that name one or more tools or activities.
func parseProgressPhrases(text string) []progressSection {
	var sections []progressSection
	for line := range strings.Lines(text) {
		line = strings.TrimSpace(line)
		if heading, ok := strings.CutPrefix(line, "#"); ok {
			var names []string
			for name := range strings.SplitSeq(strings.TrimLeft(heading, "#"), ",") {
				if name = strings.ToLower(strings.TrimSpace(name)); name != "" {
					names = append(names, name)
				}
			}
			sections = append(sections, progressSection{names: names})
			continue
		}
		phrase, ok := strings.CutPrefix(line, "- ")
		if phrase = strings.TrimSpace(phrase); ok && phrase != "" && len(sections) > 0 {
			last := &sections[len(sections)-1]
			last.phrases = append(last.phrases, phrase)
		}
	}
	return sections
}

func (p progressSection) matches(name string) bool {
	return slices.ContainsFunc(p.names, func(pattern string) bool {
		if prefix, ok := strings.CutSuffix(pattern, "*"); ok {
			return strings.HasPrefix(name, prefix)
		}
		return name == pattern
	})
}

// liveProgress decides what to say, and when, while a live turn has no answer yet.
type liveProgress struct {
	sections []progressSection
	interval time.Duration
	timer    *time.Timer

	usingTools bool
	pending    int // section of a tool to mention next, or -1
	mentioned  map[int]bool
	repeats    map[int]int
	lastSpeech time.Time
}

func newLiveProgress(sections []progressSection, interval time.Duration) *liveProgress {
	return &liveProgress{
		sections:  sections,
		interval:  interval,
		timer:     time.NewTimer(min(firstProgressDelay, interval)),
		pending:   -1,
		mentioned: map[int]bool{},
		repeats:   map[int]int{},
	}
}

func (p *liveProgress) section(name string) int {
	return slices.IndexFunc(p.sections, func(s progressSection) bool { return s.matches(name) })
}

func (p *liveProgress) thinkingStarted() {
	p.usingTools = false
}

func (p *liveProgress) toolStarted(tool string) {
	p.usingTools = true
	idx := p.section(strings.ToLower(tool))
	if idx < 0 {
		idx = p.section("other tools")
	}
	if idx < 0 || p.mentioned[idx] || len(p.sections[idx].phrases) == 0 {
		return
	}
	if !p.lastSpeech.IsZero() && time.Since(p.lastSpeech) < recentSpeech {
		p.mentioned[idx] = true
		return
	}
	p.pending = idx
	p.timer.Reset(min(toolProgressDelay, p.interval))
}

// answerArrived restarts the wait, since the listener is hearing the answer.
func (p *liveProgress) answerArrived() {
	p.lastSpeech = time.Now()
	p.pending = -1
	p.timer.Reset(p.interval)
}

// next returns the phrase to say now, or "", and starts the wait for another.
func (p *liveProgress) next(wait time.Duration) string {
	p.timer.Reset(wait)
	if idx := p.pending; idx >= 0 {
		p.pending = -1
		p.mentioned[idx] = true
		return p.sections[idx].phrases[0]
	}
	name := "thinking"
	if p.usingTools {
		name = "working"
	}
	idx := p.section(name)
	if idx < 0 || len(p.sections[idx].phrases) == 0 {
		return ""
	}
	phrases := p.sections[idx].phrases
	phrase := phrases[p.repeats[idx]%len(phrases)]
	p.repeats[idx]++
	return phrase
}
