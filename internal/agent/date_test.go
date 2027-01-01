package agent

import (
	"testing"
	"time"
)

func TestWithDate(t *testing.T) {
	now := time.Date(2027, 1, 1, 9, 0, 0, 0, time.UTC)
	for message, want := range map[string]string{
		"What is today?":        "[Friday, January 1, 2027]\nWhat is today?",
		"/skill:web otters":     "/skill:web otters",
		"[Alice]: dinner at 6?": "[Friday, January 1, 2027]\n[Alice]: dinner at 6?",
	} {
		if got := withDate(message, now); got != want {
			t.Errorf("withDate(%q) = %q, want %q", message, got, want)
		}
	}
}
