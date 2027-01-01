// Package thinking defines the thinking levels used throughout Attaché.
package thinking

import (
	"slices"
	"strings"
)

const Default = "medium"

// Levels lists every valid level, from least to most thinking.
var Levels = []string{"off", "minimal", "low", "medium", "high", "xhigh", "max"}

// Standard lists the levels offered for a thinking model that declares no others.
var Standard = []string{"off", "low", "medium", "high"}

// Normalize returns level trimmed and lowercased, or Default when it is empty.
func Normalize(level string) string {
	norm := strings.ToLower(strings.TrimSpace(level))
	if norm == "" {
		return Default
	}
	return norm
}

// Label returns the name of a level as shown to people.
func Label(level string) string {
	switch level {
	case "":
		return ""
	case "xhigh":
		return "Extra high"
	}
	return strings.ToUpper(level[:1]) + level[1:]
}

// Nearest returns level if it is available, or else the closest available one.
// It prefers less thinking, but turns thinking off only when nothing else is left.
func Nearest(level string, available []string) string {
	if len(available) == 0 || slices.Contains(available, level) {
		return level
	}
	i := max(slices.Index(Levels, level), 0)
	candidates := slices.Clone(Levels[:i])
	slices.Reverse(candidates)
	candidates = slices.DeleteFunc(candidates, func(l string) bool { return l == "off" })
	candidates = append(candidates, Levels[i:]...)
	for _, l := range append(candidates, "off") {
		if slices.Contains(available, l) {
			return l
		}
	}
	return level
}

func Valid(level string) bool {
	return slices.Contains(Levels, level)
}
