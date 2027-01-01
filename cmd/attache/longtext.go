package main

import (
	"fmt"
	"io"
	"strings"
	"unicode/utf8"
)

// The agent keeps only the last 2000 lines of a command's output.
const maxPartLines = 1_500

const maxLineBytes = 4_000

// printPart prints as many lines of text as fit, from line start, and says how
// to see the rest. With all, it prints everything.
func printPart(w io.Writer, text string, start int, all bool, maxBytes int, command string) error {
	text = strings.TrimSuffix(text, "\n")
	if all {
		_, err := fmt.Fprintln(w, text)
		return err
	}
	var lines []string
	for line := range strings.SplitSeq(text, "\n") {
		lines = append(lines, splitLong(line)...)
	}
	if start < 1 || start > len(lines) {
		return fmt.Errorf("the page has lines 1 to %d", len(lines))
	}
	end, size := start-1, 0
	for end < len(lines) && end-start+1 < maxPartLines && (size == 0 || size+len(lines[end]) < maxBytes) {
		size += len(lines[end]) + 1
		end++
	}
	if _, err := fmt.Fprintln(w, strings.Join(lines[start-1:end], "\n")); err != nil {
		return err
	}
	if end == len(lines) {
		return nil
	}
	_, err := fmt.Fprintf(w, "\n[Lines %d to %d of %d. To continue, add --start %d. To search the whole page, use %s with --all and pipe it to grep -i WORD.]\n",
		start, end, len(lines), end+1, command)
	return err
}

// splitLong breaks a line that could fill a whole part by itself.
func splitLong(line string) []string {
	var pieces []string
	for len(line) > maxLineBytes {
		cut := maxLineBytes
		if space := strings.LastIndexByte(line[:cut], ' '); space > cut/2 {
			cut = space + 1
		}
		for cut > 0 && !utf8.RuneStart(line[cut]) {
			cut--
		}
		pieces = append(pieces, line[:cut])
		line = line[cut:]
	}
	return append(pieces, line)
}
