package web

import (
	"strings"
)

// SplitMarkdownBlocks partitions streaming Markdown into completed top-level
// blocks (which are flushed once and never mutated again) and one trailing
// growing block (which updates at ~10 Hz).
func SplitMarkdownBlocks(md string) (finished []string, trailing string) {
	if md == "" {
		return nil, ""
	}
	normalized := strings.ReplaceAll(md, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")

	var blocks []string
	var cur []string
	var fenceChar byte
	var fenceLen int

	flushCurrent := func() {
		joined := strings.TrimSpace(strings.Join(cur, "\n"))
		if joined != "" {
			blocks = append(blocks, joined)
		}
		cur = cur[:0]
	}

	for i, line := range lines {
		isLastLine := i == len(lines)-1
		trimmed := strings.TrimLeft(line, " \t")

		if fenceChar == 0 {
			if ch, n := parseFencePrefix(trimmed); n >= 3 {
				fenceChar = ch
				fenceLen = n
				cur = append(cur, line)
				continue
			}
			if strings.TrimSpace(line) == "" {
				// Blank line ends the preceding top-level block when outside a fence.
				if len(cur) > 0 {
					flushCurrent()
				}
				continue
			}
			cur = append(cur, line)
		} else {
			cur = append(cur, line)
			if isClosingFence(trimmed, fenceChar, fenceLen) && !isLastLine {
				fenceChar = 0
				fenceLen = 0
			}
		}
	}

	// Any lines still in cur form the trailing growing block.
	if len(cur) > 0 {
		return blocks, strings.Join(cur, "\n")
	}

	// If input ended with blank line(s), everything parsed so far is finished.
	return blocks, ""
}

func parseFencePrefix(s string) (byte, int) {
	if len(s) < 3 {
		return 0, 0
	}
	ch := s[0]
	if ch != '`' && ch != '~' {
		return 0, 0
	}
	n := 0
	for n < len(s) && s[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0
	}
	// Backtick info strings cannot contain backticks per CommonMark.
	if ch == '`' && strings.ContainsRune(s[n:], '`') {
		return 0, 0
	}
	return ch, n
}

func isClosingFence(s string, fenceChar byte, minLen int) bool {
	if len(s) < minLen || s[0] != fenceChar {
		return false
	}
	n := 0
	for n < len(s) && s[n] == fenceChar {
		n++
	}
	if n < minLen {
		return false
	}
	return strings.TrimSpace(s[n:]) == ""
}
