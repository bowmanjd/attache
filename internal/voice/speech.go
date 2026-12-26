package voice

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	// DefaultAnnouncementMaxChars caps spoken announcements cleanly in the 400-500 rune window.
	DefaultAnnouncementMaxChars = 480
	// AnnouncementSuffix is appended whenever persisted text exceeds the spoken announcement cap.
	AnnouncementSuffix = "The rest is in Attaché."
)

var (
	reHTMLComment   = regexp.MustCompile(`(?s)<!--.*?-->`)
	reHTMLTag       = regexp.MustCompile(`</?[a-zA-Z][a-zA-Z0-9-]*(?:\s+[^<>]*?)?/?>`)
	reRefDef        = regexp.MustCompile(`^\s*\[[^\]]+\]:\s*\S+.*$`)
	reHeading       = regexp.MustCompile(`^\s*#{1,6}\s+(.*?)(?:\s+#+\s*)?$`)
	reTaskList      = regexp.MustCompile(`^\s*[-*+]\s+\[[ xX]\]\s+`)
	reBulletList    = regexp.MustCompile(`^\s*[-*+]\s+`)
	reOrderedList   = regexp.MustCompile(`^\s*\d+[.)]\s+`)
	reBlockquote    = regexp.MustCompile(`^(?:\s*>\s*)+`)
	reTableSep      = regexp.MustCompile(`^\s*\|?\s*:?-{2,}:?\s*(?:\|\s*:?-{2,}:?\s*)+\|?\s*$`)
	reTableSingle   = regexp.MustCompile(`^\s*\|:?-+:?\|\s*$`)
	reImage         = regexp.MustCompile(`!\[([^\]]*)\]\([^)]*\)`)
	reImageRef      = regexp.MustCompile(`!\[([^\]]*)\]\[[^\]]*\]`)
	reLink          = regexp.MustCompile(`\[([^\]]+)\]\([^)]*\)`)
	reLinkRef       = regexp.MustCompile(`\[([^\]]+)\]\[[^\]]*\]`)
	reStrike        = regexp.MustCompile(`~~([^~]+)~~`)
	reBoldItalicAst = regexp.MustCompile(`\*\*\*(\S(?:.*?\S)?)\*\*\*`)
	reBoldAst       = regexp.MustCompile(`\*\*(\S(?:.*?\S)?)\*\*`)
	reItalicAst     = regexp.MustCompile(`\*([^\s*](?:[^*]*[^\s*])?)\*`)
	reBoldUnd       = regexp.MustCompile(`(^|[^\w])__(\S(?:.*?\S)?)__($|[^\w])`)
	reItalicUnd     = regexp.MustCompile(`(^|[^\w])_([^\s_](?:[^_]*[^\s_])?)_($|[^\w])`)
	reMultiSpace    = regexp.MustCompile(`[ \t]+`)
)

var knownAbbreviations = map[string]struct{}{
	"mr.":   {},
	"mrs.":  {},
	"ms.":   {},
	"dr.":   {},
	"prof.": {},
	"sr.":   {},
	"jr.":   {},
	"st.":   {},
	"vs.":   {},
	"etc.":  {},
	"e.g.":  {},
	"i.e.":  {},
	"a.m.":  {},
	"p.m.":  {},
	"no.":   {},
	"fig.":  {},
	"jan.":  {},
	"feb.":  {},
	"mar.":  {},
	"apr.":  {},
	"aug.":  {},
	"sep.":  {},
	"sept.": {},
	"oct.":  {},
	"nov.":  {},
	"dec.":  {},
}

// StripMarkdown converts Markdown text into clean plain spoken prose without
// mutating persisted chat text or transcripts.
func StripMarkdown(md string) string {
	if strings.TrimSpace(md) == "" {
		return ""
	}

	text := strings.ReplaceAll(md, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	text = reHTMLComment.ReplaceAllString(text, "")

	lines := strings.Split(text, "\n")

	var blocks []string
	var curPara []string
	flushPara := func() {
		if len(curPara) == 0 {
			return
		}
		joined := normalizeSpaces(strings.Join(curPara, " "))
		if joined != "" {
			blocks = append(blocks, joined)
		}
		curPara = curPara[:0]
	}

	inFence := false
	var fenceChar byte
	fenceLen := 0
	var fenceLines []string

	for _, rawLine := range lines {
		trimmed := strings.TrimSpace(rawLine)

		if inFence {
			if isClosingFence(trimmed, fenceChar, fenceLen) {
				inFence = false
				if len(fenceLines) > 0 {
					joined := normalizeSpaces(strings.Join(fenceLines, " "))
					if joined != "" {
						blocks = append(blocks, joined)
					}
					fenceLines = fenceLines[:0]
				}
				continue
			}
			if trimmed != "" {
				fenceLines = append(fenceLines, trimmed)
			}
			continue
		}

		if ch, n, ok := parseOpeningFence(trimmed); ok {
			flushPara()
			inFence = true
			fenceChar = ch
			fenceLen = n
			fenceLines = fenceLines[:0]
			continue
		}

		if trimmed == "" {
			flushPara()
			continue
		}

		if reRefDef.MatchString(rawLine) || isHorizRule(trimmed) {
			flushPara()
			continue
		}

		line := reBlockquote.ReplaceAllString(rawLine, "")
		lineTrim := strings.TrimSpace(line)
		if lineTrim == "" {
			flushPara()
			continue
		}

		if reTableSep.MatchString(lineTrim) || reTableSingle.MatchString(lineTrim) {
			flushPara()
			continue
		}

		if m := reHeading.FindStringSubmatch(line); m != nil {
			flushPara()
			cleaned := stripInlineMarkdown(m[1])
			if cleaned != "" {
				blocks = append(blocks, cleaned)
			}
			continue
		}

		if isTableRow(lineTrim) {
			flushPara()
			rowText := stripTableRow(lineTrim)
			if rowText != "" {
				blocks = append(blocks, rowText)
			}
			continue
		}

		if reTaskList.MatchString(line) {
			flushPara()
			cleaned := stripInlineMarkdown(reTaskList.ReplaceAllString(line, ""))
			if cleaned != "" {
				blocks = append(blocks, cleaned)
			}
			continue
		}
		if reBulletList.MatchString(line) {
			flushPara()
			cleaned := stripInlineMarkdown(reBulletList.ReplaceAllString(line, ""))
			if cleaned != "" {
				blocks = append(blocks, cleaned)
			}
			continue
		}
		if reOrderedList.MatchString(line) {
			flushPara()
			cleaned := stripInlineMarkdown(reOrderedList.ReplaceAllString(line, ""))
			if cleaned != "" {
				blocks = append(blocks, cleaned)
			}
			continue
		}

		cleaned := stripInlineMarkdown(line)
		if cleaned != "" {
			curPara = append(curPara, cleaned)
		}
	}

	if inFence && len(fenceLines) > 0 {
		joined := normalizeSpaces(strings.Join(fenceLines, " "))
		if joined != "" {
			blocks = append(blocks, joined)
		}
	}
	flushPara()

	if len(blocks) == 0 {
		return ""
	}

	var b strings.Builder
	for i, blk := range blocks {
		if i > 0 {
			prev := blocks[i-1]
			if endsWithBlockPunctuation(prev) {
				b.WriteByte(' ')
			} else {
				b.WriteString(". ")
			}
		}
		b.WriteString(blk)
	}
	return normalizeSpaces(b.String())
}

// ChunkSentences splits plain text into natural spoken sentence chunks.
func ChunkSentences(text string) []string {
	c := NewSentenceChunker()
	out := c.Push(text)
	out = append(out, c.Flush()...)
	if len(out) == 0 {
		return nil
	}
	return out
}

// SentenceChunker incrementally splits streaming text deltas into complete
// spoken sentences while waiting on ambiguous trailing periods.
type SentenceChunker struct {
	buf strings.Builder
}

func NewSentenceChunker() *SentenceChunker {
	return &SentenceChunker{}
}

// Push appends delta to the internal buffer and returns any newly completed sentences.
func (c *SentenceChunker) Push(delta string) []string {
	if delta == "" {
		return nil
	}
	c.buf.WriteString(delta)
	return c.extract(false)
}

// Flush emits any remaining buffered text as final sentence chunks and clears the buffer.
func (c *SentenceChunker) Flush() []string {
	return c.extract(true)
}

func (c *SentenceChunker) extract(final bool) []string {
	raw := c.buf.String()
	if raw == "" {
		return nil
	}

	var out []string
	start := 0
	n := len(raw)

	for i := 0; i < n; {
		r, size := utf8.DecodeRuneInString(raw[i:])
		if r == '.' || r == '!' || r == '?' {
			// Consume consecutive terminal punctuation (e.g. "...", "?!", "!!").
			punctStart := i
			end := i + size
			for end < n {
				nr, nsize := utf8.DecodeRuneInString(raw[end:])
				if nr == '.' || nr == '!' || nr == '?' {
					end += nsize
				} else {
					break
				}
			}
			// Consume closing quotes/brackets immediately attached to the punctuation.
			for end < n {
				nr, nsize := utf8.DecodeRuneInString(raw[end:])
				if nr == '"' || nr == '\'' || nr == ')' || nr == ']' || nr == '\u201d' || nr == '\u2019' {
					end += nsize
				} else {
					break
				}
			}

			if end >= n {
				if !final {
					// Wait for more text before deciding whether trailing punctuation ends a sentence.
					break
				}
				chunk := normalizeSpaces(raw[start:end])
				if chunk != "" {
					out = append(out, chunk)
				}
				start = end
				i = end
				continue
			}

			nextR, _ := utf8.DecodeRuneInString(raw[end:])
			if unicode.IsSpace(nextR) {
				if !isNonTerminalDot(raw, start, punctStart, end) {
					chunk := normalizeSpaces(raw[start:end])
					if chunk != "" {
						out = append(out, chunk)
					}
					// Advance past whitespace separating sentences.
					for end < n {
						wr, wsize := utf8.DecodeRuneInString(raw[end:])
						if unicode.IsSpace(wr) {
							end += wsize
						} else {
							break
						}
					}
					start = end
					i = end
					continue
				}
			}
			i = end
			continue
		}
		i += size
	}

	if final {
		rem := normalizeSpaces(raw[start:])
		if rem != "" {
			out = append(out, rem)
		}
		c.buf.Reset()
		return out
	}

	if start > 0 {
		remaining := raw[start:]
		c.buf.Reset()
		c.buf.WriteString(remaining)
	}
	return out
}

// CapAnnouncement strips Markdown and caps spoken announcement text at a clean
// sentence boundary within DefaultAnnouncementMaxChars, appending AnnouncementSuffix
// whenever the full text is longer.
func CapAnnouncement(text string) string {
	return CapAnnouncementLimit(text, DefaultAnnouncementMaxChars)
}

// CapAnnouncementLimit strips Markdown and caps spoken announcement text to at
// most maxChars runes, preferring a clean sentence boundary.
func CapAnnouncementLimit(text string, maxChars int) string {
	cleaned := StripMarkdown(text)
	if cleaned == "" {
		return ""
	}
	if maxChars <= 0 {
		maxChars = DefaultAnnouncementMaxChars
	}
	if utf8.RuneCountInString(cleaned) <= maxChars {
		return cleaned
	}

	suffixWithSpace := " " + AnnouncementSuffix
	suffixLen := utf8.RuneCountInString(suffixWithSpace)
	budget := maxChars - suffixLen
	if budget <= 0 {
		return AnnouncementSuffix
	}

	sentences := ChunkSentences(cleaned)
	var kept []string
	used := 0
	for _, s := range sentences {
		sLen := utf8.RuneCountInString(s)
		sep := 0
		if len(kept) > 0 {
			sep = 1
		}
		if used+sep+sLen <= budget {
			kept = append(kept, s)
			used += sep + sLen
		} else {
			break
		}
	}

	if len(kept) > 0 {
		return strings.Join(kept, " ") + suffixWithSpace
	}

	// Single sentence exceeded budget: trim cleanly at the last word boundary.
	wordBudget := budget - 3 // reserve room for "..."
	if wordBudget <= 0 {
		return AnnouncementSuffix
	}
	cut := truncateAtWordBoundary(cleaned, wordBudget)
	cut = strings.TrimRight(cut, " ,;:-")
	if cut == "" {
		return AnnouncementSuffix
	}
	return cut + "..." + suffixWithSpace
}

func truncateAtWordBoundary(s string, maxRunes int) string {
	runes := []rune(s)
	if len(runes) <= maxRunes {
		return s
	}
	slice := runes[:maxRunes]
	// If the next rune is whitespace, slice already ends on a full word.
	if unicode.IsSpace(runes[maxRunes]) {
		return strings.TrimSpace(string(slice))
	}
	lastSpace := -1
	for i := len(slice) - 1; i >= 0; i-- {
		if unicode.IsSpace(slice[i]) {
			lastSpace = i
			break
		}
	}
	if lastSpace > 0 {
		return strings.TrimSpace(string(slice[:lastSpace]))
	}
	return strings.TrimSpace(string(slice))
}

func isNonTerminalDot(raw string, segStart, punctStart, punctEnd int) bool {
	if raw[punctStart:punctEnd] != "." {
		return false
	}
	// Extract the token ending at punctEnd.
	tokStart := punctStart
	for tokStart > segStart {
		r, size := utf8.DecodeLastRuneInString(raw[:tokStart])
		if unicode.IsSpace(r) {
			break
		}
		tokStart -= size
	}
	tok := strings.TrimLeft(raw[tokStart:punctEnd], "\"'([{\u201c\u2018")
	lower := strings.ToLower(tok)
	if _, ok := knownAbbreviations[lower]; ok {
		return true
	}
	// Single-letter initials like "J." or dotted acronyms like "U.S."
	if len(lower) == 2 && lower[1] == '.' && lower[0] >= 'a' && lower[0] <= 'z' {
		return true
	}
	if strings.Count(lower, ".") >= 2 && strings.HasSuffix(lower, ".") {
		// Check if it looks like an abbreviation (e.g., "u.s.a.", "p.m.").
		parts := strings.Split(strings.TrimSuffix(lower, "."), ".")
		allShort := true
		for _, p := range parts {
			if len(p) == 0 || len(p) > 2 {
				allShort = false
				break
			}
		}
		if allShort {
			return true
		}
	}
	return false
}

func parseOpeningFence(trimmed string) (byte, int, bool) {
	if len(trimmed) < 3 {
		return 0, 0, false
	}
	ch := trimmed[0]
	if ch != '`' && ch != '~' {
		return 0, 0, false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == ch {
		n++
	}
	if n < 3 {
		return 0, 0, false
	}
	// Backtick info strings cannot contain backticks (CommonMark rule).
	if ch == '`' && strings.ContainsRune(trimmed[n:], '`') {
		return 0, 0, false
	}
	return ch, n, true
}

func isClosingFence(trimmed string, ch byte, minLen int) bool {
	if len(trimmed) < minLen {
		return false
	}
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] != ch {
			return false
		}
	}
	return true
}

func isHorizRule(trimmed string) bool {
	if len(trimmed) < 3 {
		return false
	}
	ch := trimmed[0]
	if ch != '-' && ch != '*' && ch != '_' {
		return false
	}
	count := 0
	for i := 0; i < len(trimmed); i++ {
		if trimmed[i] == ch {
			count++
		} else if trimmed[i] != ' ' && trimmed[i] != '\t' {
			return false
		}
	}
	return count >= 3
}

func isTableRow(trimmed string) bool {
	if !strings.Contains(trimmed, "|") {
		return false
	}
	return strings.HasPrefix(trimmed, "|") && strings.HasSuffix(trimmed, "|")
}

func stripTableRow(trimmed string) string {
	inner := strings.TrimPrefix(trimmed, "|")
	inner = strings.TrimSuffix(inner, "|")
	parts := strings.Split(inner, "|")
	var cells []string
	for _, p := range parts {
		c := stripInlineMarkdown(p)
		if c != "" {
			cells = append(cells, c)
		}
	}
	return strings.Join(cells, ", ")
}

func stripInlineMarkdown(s string) string {
	// Protect escaped Markdown punctuation and inline code spans before stripping emphasis.
	var saved []string
	protect := func(lit string) string {
		idx := len(saved)
		saved = append(saved, lit)
		return "\x00" + string(rune(0xE000+idx)) + "\x00"
	}

	// Remove any NUL bytes so sentinel tokens cannot collide.
	s = strings.ReplaceAll(s, "\x00", "")

	// Step 1: protect backslash-escaped ASCII punctuation.
	var escBuf strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) && isASCIIPunct(s[i+1]) {
			escBuf.WriteString(protect(string(s[i+1])))
			i++
			continue
		}
		escBuf.WriteByte(s[i])
	}
	s = escBuf.String()

	// Step 2: strip inline code backticks while protecting code contents from emphasis stripping.
	s = stripInlineCode(s, protect)

	// Step 3: strip HTML tags (keep inner text).
	s = reHTMLTag.ReplaceAllString(s, "")

	// Step 4: images and links (keep alt/link text).
	s = reImage.ReplaceAllString(s, "$1")
	s = reImageRef.ReplaceAllString(s, "$1")
	s = reLink.ReplaceAllString(s, "$1")
	s = reLinkRef.ReplaceAllString(s, "$1")

	// Step 5: strikethrough, bold, italic.
	s = reStrike.ReplaceAllString(s, "$1")
	s = reBoldItalicAst.ReplaceAllString(s, "$1")
	s = reBoldAst.ReplaceAllString(s, "$1")
	s = reItalicAst.ReplaceAllString(s, "$1")
	s = reBoldUnd.ReplaceAllString(s, "$1$2$3")
	s = reItalicUnd.ReplaceAllString(s, "$1$2$3")

	// Restore protected literals.
	for i, lit := range saved {
		s = strings.ReplaceAll(s, "\x00"+string(rune(0xE000+i))+"\x00", lit)
	}

	return normalizeSpaces(s)
}

func stripInlineCode(s string, protect func(string) string) string {
	var b strings.Builder
	i := 0
	for i < len(s) {
		if s[i] != '`' {
			b.WriteByte(s[i])
			i++
			continue
		}
		tickEnd := i
		for tickEnd < len(s) && s[tickEnd] == '`' {
			tickEnd++
		}
		ticks := s[i:tickEnd]
		closeIdx := strings.Index(s[tickEnd:], ticks)
		if closeIdx < 0 {
			// Unmatched backtick: drop it cleanly.
			i = tickEnd
			continue
		}
		content := strings.TrimSpace(s[tickEnd : tickEnd+closeIdx])
		if content != "" {
			b.WriteString(protect(content))
		}
		i = tickEnd + closeIdx + len(ticks)
	}
	return b.String()
}

func isASCIIPunct(b byte) bool {
	switch b {
	case '\\', '`', '*', '_', '{', '}', '[', ']', '(', ')', '#', '+', '-', '.', '!', '|', '~', '>':
		return true
	default:
		return false
	}
}

func endsWithBlockPunctuation(s string) bool {
	if s == "" {
		return false
	}
	r, _ := utf8.DecodeLastRuneInString(s)
	switch r {
	case '.', '!', '?', ':', ';', ',':
		return true
	default:
		return false
	}
}

func normalizeSpaces(s string) string {
	s = strings.ReplaceAll(s, "\n", " ")
	s = reMultiSpace.ReplaceAllString(s, " ")
	return strings.TrimSpace(s)
}
