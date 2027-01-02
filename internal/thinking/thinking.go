// Package thinking defines the thinking levels used throughout Attaché.
package thinking

import (
	"slices"
	"strings"
)

const Default = "medium"

// Levels lists every valid level, from least to most thinking.
var Levels = []string{"off", "minimal", "low", "medium", "high", "xhigh", "max"}

// Standard lists the levels offered for every configured model. The model server
// turns a level that the model lacks into one that it has.
var Standard = []string{"off", "low", "medium", "high", "xhigh"}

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

func Valid(level string) bool {
	return slices.Contains(Levels, level)
}
