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

func Valid(level string) bool {
	return slices.Contains(Levels, level)
}
