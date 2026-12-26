package voice

import (
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestStripMarkdown(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "headings and paragraphs",
			in:   "# Kitchen Summary\n\nThe **oven** is *off* and the _lights_ are __dimmed__.",
			want: "Kitchen Summary. The oven is off and the lights are dimmed.",
		},
		{
			name: "single heading without spurious period",
			in:   "## Morning Forecast ##",
			want: "Morning Forecast",
		},
		{
			name: "links images and reference links",
			in:   "Check [the recipe](https://example.com/pie \"Apple Pie\") and ![diagram](https://example.com/a.png) or [notes][ref1].\n\n[ref1]: https://example.com/notes",
			want: "Check the recipe and diagram or notes.",
		},
		{
			name: "inline code and fenced code block",
			in:   "Run `attache status` next.\n\n```bash\necho hello\n```\n\nAll done.",
			want: "Run attache status next. echo hello. All done.",
		},
		{
			name: "bullet ordered and task lists",
			in:   "- Buy milk\n- [x] Pick up bread\n1. Preheat oven\n2) Bake for 20 minutes.",
			want: "Buy milk. Pick up bread. Preheat oven. Bake for 20 minutes.",
		},
		{
			name: "markdown table",
			in:   "| Room | Temp |\n| :--- | ---: |\n| Kitchen | 70 |\n| Porch | 54 |",
			want: "Room, Temp. Kitchen, 70. Porch, 54",
		},
		{
			name: "blockquote horizontal rule and strikethrough",
			in:   "> Note: ~~old~~ **new** schedule.\n\n---\n\nSee you at 6.",
			want: "Note: old new schedule. See you at 6.",
		},
		{
			name: "html tags stripped while preserving math comparisons",
			in:   "<p>Value is <strong>42</strong><!-- hidden --> and x < 50.</p>",
			want: "Value is 42 and x < 50.",
		},
		{
			name: "preserves snake_case and spaced multiplication",
			in:   "Use assist_satellite_kitchen and compute 2 * 3 * 4 = 24.",
			want: "Use assist_satellite_kitchen and compute 2 * 3 * 4 = 24.",
		},
		{
			name: "wrapped paragraph joins lines with space",
			in:   "The quick brown fox\njumps over the lazy dog.",
			want: "The quick brown fox jumps over the lazy dog.",
		},
		{
			name: "escaped punctuation",
			in:   `This is \*literal\* and \[kept\].`,
			want: "This is *literal* and [kept].",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := StripMarkdown(tc.in)
			if got != tc.want {
				t.Fatalf("StripMarkdown(%q)\n got: %q\nwant: %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestChunkSentences(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want []string
	}{
		{
			name: "basic punctuation",
			in:   "The door is locked. Is the stove off? Yes, it is! Great...",
			want: []string{
				"The door is locked.",
				"Is the stove off?",
				"Yes, it is!",
				"Great...",
			},
		},
		{
			name: "abbreviations decimals and versions do not split",
			in:   "Dr. Smith checked v1.19.0 at 7:30 a.m. and measured 72.5 degrees, e.g. in the kitchen. Everything looks good.",
			want: []string{
				"Dr. Smith checked v1.19.0 at 7:30 a.m. and measured 72.5 degrees, e.g. in the kitchen.",
				"Everything looks good.",
			},
		},
		{
			name: "closing quotes stay with sentence",
			in:   `She said "I will be home at six." Then she hung up.`,
			want: []string{
				`She said "I will be home at six."`,
				"Then she hung up.",
			},
		},
		{
			name: "empty and whitespace",
			in:   "   \n\t  ",
			want: nil,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ChunkSentences(tc.in)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("ChunkSentences(%q)\n got: %#v\nwant: %#v", tc.in, got, tc.want)
			}
		})
	}
}

func TestSentenceChunkerIncremental(t *testing.T) {
	text := "Dr. Patel measured 3.14 liters at 8 a.m. in the lab. Did the timer finish? Yes! All set."
	want := ChunkSentences(text)

	// Feed irregular token deltas including splitting right after periods and numbers.
	deltas := []string{
		"Dr.", " Patel measured 3.", "14 liters at 8 a.", "m. in the lab.",
		" Did the timer", " finish?", " Yes!", " All set.",
	}

	chunker := NewSentenceChunker()
	var got []string
	for _, d := range deltas {
		got = append(got, chunker.Push(d)...)
	}
	got = append(got, chunker.Flush()...)

	if !slices.Equal(got, want) {
		t.Fatalf("incremental chunks mismatch\n got: %#v\nwant: %#v", got, want)
	}

	// Verify incremental streaming emits sentences before Flush when followed by whitespace.
	c2 := NewSentenceChunker()
	if emitted := c2.Push("First sentence."); len(emitted) != 0 {
		t.Fatalf("expected wait for trailing space/EOF before emitting, got %#v", emitted)
	}
	emitted := c2.Push(" Second sentence.")
	if !slices.Equal(emitted, []string{"First sentence."}) {
		t.Fatalf("expected First sentence emitted once space arrived, got %#v", emitted)
	}
	if rest := c2.Flush(); !slices.Equal(rest, []string{"Second sentence."}) {
		t.Fatalf("expected Second sentence on Flush, got %#v", rest)
	}
}

func TestCapAnnouncement(t *testing.T) {
	t.Run("short text untouched", func(t *testing.T) {
		in := "The garage door is closed and all lights are off."
		got := CapAnnouncement(in)
		if got != in {
			t.Fatalf("got %q, want %q", got, in)
		}
		if strings.Contains(got, AnnouncementSuffix) {
			t.Fatalf("unexpected suffix on short text: %q", got)
		}
	})

	t.Run("markdown stripped without suffix when under cap", func(t *testing.T) {
		in := "**Done**: the [grocery list](https://example.com) has 3 items."
		got := CapAnnouncement(in)
		want := "Done: the grocery list has 3 items."
		if got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	})

	t.Run("long multi-sentence reply caps at clean sentence boundary with suffix", func(t *testing.T) {
		sentences := []string{
			"I checked the weekend forecast for your camping trip and Saturday looks bright and mild with highs near seventy.",
			"Sunday morning starts clear as well, though a light breeze picks up around noon along the ridge.",
			"Evening temperatures dip into the upper forties, so bringing warm layers and extra socks is a smart plan.",
			"The trailhead parking lot usually fills up before nine, which means leaving early avoids a long walk.",
			"There are no burn bans posted for the county park right now, and firewood is available near the ranger station.",
			"Here is the complete packing checklist with meal quantities and camp stove fuel estimates for four people.",
		}
		full := strings.Join(sentences, " ")
		if utf8.RuneCountInString(full) <= 500 {
			t.Fatalf("test fixture must exceed 500 runes, got %d", utf8.RuneCountInString(full))
		}

		got := CapAnnouncement(full)
		runes := utf8.RuneCountInString(got)
		if runes < 350 || runes > 500 {
			t.Fatalf("expected capped announcement length in [350, 500] runes, got %d: %q", runes, got)
		}
		if !strings.HasSuffix(got, " "+AnnouncementSuffix) {
			t.Fatalf("expected suffix %q, got %q", AnnouncementSuffix, got)
		}
		prefix := strings.TrimSuffix(got, " "+AnnouncementSuffix)
		// Verify it ended cleanly on one of the full original sentences.
		matchedBoundary := false
		for i := 1; i <= len(sentences); i++ {
			if prefix == strings.Join(sentences[:i], " ") {
				matchedBoundary = true
				break
			}
		}
		if !matchedBoundary {
			t.Fatalf("expected cut on clean sentence boundary, got prefix %q", prefix)
		}
	})

	t.Run("single giant sentence caps on word boundary with suffix", func(t *testing.T) {
		words := make([]string, 0, 120)
		for range 120 {
			words = append(words, "tomato")
		}
		full := strings.Join(words, " ")

		got := CapAnnouncement(full)
		runes := utf8.RuneCountInString(got)
		if runes > 500 {
			t.Fatalf("expected <= 500 runes, got %d: %q", runes, got)
		}
		if !strings.HasSuffix(got, " "+AnnouncementSuffix) {
			t.Fatalf("expected suffix %q, got %q", AnnouncementSuffix, got)
		}
		// Must not cut in the middle of the word "tomato".
		beforeSuffix := strings.TrimSuffix(got, " "+AnnouncementSuffix)
		beforeEllipsis := strings.TrimSuffix(beforeSuffix, "...")
		if !strings.HasSuffix(beforeEllipsis, "tomato") {
			t.Fatalf("expected word-boundary cut, got %q", beforeSuffix)
		}
	})
}
