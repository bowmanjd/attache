package voice

import (
	"strings"
	"unicode"
)

type stopAction int

const (
	notStop stopAction = iota
	// stopWork cancels running work and closes the microphone.
	stopWork
	// stopListening closes the microphone and leaves running work alone.
	stopListening
)

type stopPhrases struct {
	beforePause [][]string
	beforeAny   [][]string
	alone       map[string]bool
	goodbye     map[string]bool
	unlessAsked map[string]bool
}

// parseStopPhrases reads the voice-stop-phrases prompt: "- phrase" lines under
// four headings, which are told apart by their opening words.
func parseStopPhrases(text string) stopPhrases {
	p := stopPhrases{alone: map[string]bool{}, goodbye: map[string]bool{}, unlessAsked: map[string]bool{}}
	section := ""
	for line := range strings.Lines(text) {
		line = strings.TrimSpace(line)
		if heading, ok := strings.CutPrefix(line, "#"); ok {
			section = strings.ToLower(strings.TrimSpace(heading))
			continue
		}
		phrase, ok := strings.CutPrefix(line, "- ")
		if !ok {
			continue
		}
		phrase, anyAfter := strings.CutSuffix(strings.TrimSpace(phrase), "...")
		words := speechWords(phrase)
		if len(words) == 0 {
			continue
		}
		key := strings.Join(words, " ")
		switch {
		case strings.HasPrefix(section, "stop, even"):
			if anyAfter {
				p.beforeAny = append(p.beforeAny, words)
			} else {
				p.beforePause = append(p.beforePause, words)
			}
		case strings.HasPrefix(section, "stop, only"):
			p.alone[key] = true
		case strings.HasPrefix(section, "goodbye, only"):
			p.goodbye[key] = true
		case strings.HasPrefix(section, "goodbye, unless"):
			p.unlessAsked[key] = true
		}
	}
	return p
}

// Words people put before or after a stop phrase that do not change its meaning.
var (
	leadingFillers  = wordSet("oh uh um er ah well hey hi okay ok no yeah yes please just now so and alright jarvis alexa atty")
	trailingFillers = wordSet("please now okay ok jarvis alexa atty")
)

func wordSet(s string) map[string]bool {
	set := map[string]bool{}
	for _, w := range strings.Fields(s) {
		set[w] = true
	}
	return set
}

// match decides what spoken text asks for. asked says the last reply was a question.
func (p stopPhrases) match(text string, asked bool) stopAction {
	clauses := speechClauses(text)
	if len(clauses) == 0 {
		return notStop
	}

	var all []string
	for _, c := range clauses {
		all = append(all, c...)
	}
	whole := strings.Join(all, " ")
	trimmed := strings.Join(trimFillers(all), " ")
	if p.alone[whole] || p.alone[trimmed] {
		return stopWork
	}
	// After a question, "yes, thank you" is an answer, so fillers count.
	if p.goodbye[whole] || (!asked && (p.goodbye[trimmed] || p.unlessAsked[whole] || p.unlessAsked[trimmed])) {
		return stopListening
	}

	// The first clause that is more than filler, then the last one: "What time is it? Oh, never mind."
	first := clauses[0]
	for _, c := range clauses {
		if len(trimFillers(c)) > 0 {
			first = c
			break
		}
	}
	if p.opensWithStop(first) || p.isStop(clauses[len(clauses)-1]) {
		return stopWork
	}
	return notStop
}

func (p stopPhrases) isStop(clause []string) bool {
	said := strings.Join(trimFillers(clause), " ")
	for _, list := range [][][]string{p.beforePause, p.beforeAny} {
		for _, phrase := range list {
			if said == strings.Join(phrase, " ") {
				return true
			}
		}
	}
	return false
}

func (p stopPhrases) opensWithStop(clause []string) bool {
	if p.isStop(clause) || p.isRepeatedStop(clause) {
		return true
	}
	words := trimFillers(clause)
	for _, phrase := range p.beforeAny {
		if len(words) >= len(phrase) && strings.Join(words[:len(phrase)], " ") == strings.Join(phrase, " ") {
			return true
		}
	}
	return false
}

// isRepeatedStop matches "stop stop stop" written without punctuation.
func (p stopPhrases) isRepeatedStop(clause []string) bool {
	words := trimFillers(clause)
	for _, phrase := range p.beforePause {
		if len(words) <= len(phrase) || len(words)%len(phrase) != 0 {
			continue
		}
		repeated := true
		for i, w := range words {
			if w != phrase[i%len(phrase)] {
				repeated = false
				break
			}
		}
		if repeated {
			return true
		}
	}
	return false
}

func trimFillers(words []string) []string {
	for len(words) > 0 && leadingFillers[words[0]] {
		words = words[1:]
	}
	for len(words) > 0 && trailingFillers[words[len(words)-1]] {
		words = words[:len(words)-1]
	}
	return words
}

// speechClauses splits text at punctuation into lists of normalized words.
func speechClauses(text string) [][]string {
	var out [][]string
	for _, part := range strings.FieldsFunc(text, func(r rune) bool { return strings.ContainsRune(".,!?;:—–…\n", r) }) {
		if words := speechWords(part); len(words) > 0 {
			out = append(out, words)
		}
	}
	return out
}

// speechWords lowercases text and drops everything but letters and digits, so
// "That's" and "thats" are the same word.
func speechWords(text string) []string {
	var out []string
	for _, field := range strings.Fields(strings.ToLower(text)) {
		word := strings.Map(func(r rune) rune {
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				return r
			}
			return -1
		}, field)
		if word != "" {
			out = append(out, word)
		}
	}
	return out
}
