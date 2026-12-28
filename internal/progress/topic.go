package progress

import (
	"regexp"
	"slices"
	"strings"
	"unicode"
)

const topicPlaceholder = "{topic}"

// WithTopic returns the first phrase in the named section with topic filled in,
// or "" when that section has no phrase for one.
func (p Phrases) WithTopic(name, topic string) string {
	if idx := p.Find(name); idx >= 0 && topic != "" {
		for _, phrase := range p[idx].Phrases {
			if strings.Contains(phrase, topicPlaceholder) {
				return strings.ReplaceAll(phrase, topicPlaceholder, topic)
			}
		}
	}
	return ""
}

// Example is one worked example in a topic prompt.
type Example struct {
	Text  string
	Topic string
}

// ParseTopicPrompt splits a topic prompt into its instructions and the examples
// under its "# Text" and "# Topic" headings.
func ParseTopicPrompt(prompt string) (instructions string, examples []Example) {
	var intro strings.Builder
	target := &intro
	var parts []*strings.Builder
	for line := range strings.Lines(prompt) {
		switch strings.ToLower(strings.TrimSpace(line)) {
		case "# text", "# topic":
			target = &strings.Builder{}
			parts = append(parts, target)
		default:
			target.WriteString(line)
		}
	}
	for i := 0; i+1 < len(parts); i += 2 {
		examples = append(examples, Example{
			Text:  strings.TrimSpace(parts[i].String()),
			Topic: strings.TrimSpace(parts[i+1].String()),
		})
	}
	return strings.TrimSpace(intro.String()), examples
}

const maxTopicWords = 8

var (
	topicEnd = regexp.MustCompile(`[\n<(;:?]`)
	// These mark a sentence, or a note about the request, rather than a subject.
	notInTopics = []string{"is", "are", "was", "were", "i", "we", "user", "prompt", "system", "assistant"}
)

// CleanTopic returns a small model's topic when it is fit to say aloud, or "".
// source is the text the topic was made from.
func CleanTopic(raw, source string) string {
	topic := topicEnd.Split(strings.TrimSpace(raw), 2)[0]
	subjects := strings.Split(topic, " and ")
	topic = strings.Join(subjects[:min(2, len(subjects))], " and ")
	topic = strings.Trim(strings.Join(strings.Fields(topic), " "), " .,!\"'`*-")

	words := topicWords(topic)
	if len(words) == 0 || len(strings.Fields(topic)) > maxTopicWords {
		return ""
	}
	if slices.ContainsFunc(words, func(w string) bool { return slices.Contains(notInTopics, w) }) {
		return ""
	}
	// Without a word in common, the model has made the topic up.
	sourceWords := topicWords(source)
	if !slices.ContainsFunc(words, func(w string) bool { return len(w) >= 4 && slices.Contains(sourceWords, w) }) {
		return ""
	}
	return topic
}

func topicWords(text string) []string {
	return strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
}
