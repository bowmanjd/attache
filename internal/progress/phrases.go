// Package progress reads the phrases that tell people what Atty is doing.
package progress

import (
	"regexp"
	"slices"
	"strings"
)

// Headings in the progress-phrases prompt that are not tool names.
const (
	Thinking   = "thinking"
	Working    = "working"
	OtherTools = "other tools"
)

type Section struct {
	names   []string
	Phrases []string
}

type Phrases []Section

// Parse reads "- phrase" lines under headings that name one or more tools or activities.
func Parse(text string) Phrases {
	var sections Phrases
	for line := range strings.Lines(text) {
		line = strings.TrimSpace(line)
		if heading, ok := strings.CutPrefix(line, "#"); ok {
			var names []string
			for name := range strings.SplitSeq(strings.TrimLeft(heading, "#"), ",") {
				if name = strings.ToLower(strings.TrimSpace(name)); name != "" {
					names = append(names, name)
				}
			}
			sections = append(sections, Section{names: names})
			continue
		}
		phrase, ok := strings.CutPrefix(line, "- ")
		if phrase = strings.TrimSpace(phrase); ok && phrase != "" && len(sections) > 0 {
			last := &sections[len(sections)-1]
			last.Phrases = append(last.Phrases, phrase)
		}
	}
	return sections
}

var ownCommand = regexp.MustCompile(`\battache(?:\s+[a-z][a-z-]*){1,2}`)

// Activity names what a tool is doing. For a shell command that runs attache,
// that is the start of the command, such as "attache web search", and otherwise
// it is the tool's name.
func Activity(tool, command string) string {
	if tool == "bash" {
		if own := ownCommand.FindString(command); own != "" {
			return strings.Join(strings.Fields(own), " ")
		}
	}
	return tool
}

// Find returns the index of the first section for name, or -1. A heading that
// ends in "*" matches any name that starts the same way.
func (p Phrases) Find(name string) int {
	name = strings.ToLower(name)
	return slices.IndexFunc(p, func(s Section) bool {
		return slices.ContainsFunc(s.names, func(pattern string) bool {
			if prefix, ok := strings.CutSuffix(pattern, "*"); ok {
				return strings.HasPrefix(name, prefix)
			}
			return name == pattern
		})
	})
}

// FindTool is Find with the "other tools" section for tools that have none.
func (p Phrases) FindTool(tool string) int {
	if idx := p.Find(tool); idx >= 0 {
		return idx
	}
	return p.Find(OtherTools)
}

// Status returns the line to show on screen for a tool, or for thinking when tool
// is empty. Tools that are not spoken about use the "other tools" phrase.
func (p Phrases) Status(tool, fallback string) string {
	candidates := []int{p.Find(Thinking)}
	if tool != "" {
		candidates = []int{p.FindTool(tool), p.Find(OtherTools)}
	}
	for _, idx := range candidates {
		if idx >= 0 && len(p[idx].Phrases) > 0 {
			return p[idx].Phrases[0]
		}
	}
	return fallback
}
