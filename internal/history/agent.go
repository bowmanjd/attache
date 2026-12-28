package history

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/bowmanjd/attache/internal/agent"
	"github.com/bowmanjd/attache/internal/chat"
	"github.com/bowmanjd/attache/internal/store"
)

const (
	defaultResults = 10
	maxResults     = 50
	maxWords       = 32

	maxPageRunes    = 30_000
	maxMessageRunes = 20_000
	maxToolRunes    = 1500
	maxPreviewRunes = 200
)

// Service answers the agent's search_conversations and read_conversation tools.
type Service struct {
	store *store.Store
}

func New(st *store.Store) *Service {
	return &Service{store: st}
}

type SearchRequest struct {
	Words string `json:"words"`
	// From and To are local dates (YYYY-MM-DD). Both days are included.
	From  string `json:"from"`
	To    string `json:"to"`
	Limit int    `json:"limit"`
}

type ReadRequest struct {
	ID           string `json:"id"`
	IncludeSteps bool   `json:"include_steps"`
	// StartAt is the entry to start from, taken from the end of an earlier page.
	StartAt int `json:"start_at"`
}

// result is a Conversation found by Search.
type result struct {
	id        string
	score     float64
	messageID int64 // the best matching Message, or 0
	missing   []string
}

// Search finds Conversations by words, dates, or both, and returns text for the
// agent. Without words it lists the most recent. The Conversation that asks is left out.
func (s *Service) Search(ctx context.Context, scope agent.CallbackScope, req SearchRequest) (string, error) {
	from, err := localDay(req.From, 0)
	if err != nil {
		return "", err
	}
	to, err := localDay(req.To, 1)
	if err != nil {
		return "", err
	}
	limit := req.Limit
	if limit <= 0 {
		limit = defaultResults
	}
	limit = min(limit, maxResults)

	words := splitWords(req.Words)
	if len(words) == 0 && strings.TrimSpace(req.Words) != "" {
		return "", fmt.Errorf("%w: words must contain letters or digits", chat.ErrInvalidInput)
	}
	if len(words) > maxWords {
		return "", fmt.Errorf("%w: use at most %d words", chat.ErrInvalidInput, maxWords)
	}

	recent, err := s.store.ListConversationsWithMessages(ctx, scope.ConversationID, from, to)
	if err != nil {
		return "", err
	}
	var found []result
	if len(words) == 0 {
		for _, id := range recent {
			found = append(found, result{id: id})
		}
	} else if found, err = s.match(ctx, words, recent, from, to); err != nil {
		return "", err
	}

	var b strings.Builder
	fmt.Fprintf(&b, "It is now %s.\n", time.Now().Format("Monday 2006-01-02 15:04"))
	if len(found) == 0 {
		b.WriteString("No other saved conversations match.\n")
		return b.String(), nil
	}
	order := "newest first"
	if len(words) > 0 {
		order = "best match first"
	}
	fmt.Fprintf(&b, "Found %d, %s.", len(found), order)
	if len(found) > limit {
		fmt.Fprintf(&b, " Showing the first %d.", limit)
		found = found[:limit]
	}
	b.WriteString("\n")
	for _, r := range found {
		if err := s.writeResult(ctx, &b, r, words); err != nil {
			return "", err
		}
	}
	return b.String(), nil
}

// match ranks Conversations by which words they contain. Words found in few
// Conversations count for more. Equal scores keep the order of recent.
func (s *Service) match(ctx context.Context, words, recent []string, from, to string) ([]result, error) {
	position := make(map[string]int, len(recent))
	for i, id := range recent {
		position[id] = i
	}
	byID := make(map[string]*result)
	messageScores := make(map[string]map[int64]float64)

	for i, word := range words {
		hits, err := s.store.FindWord(ctx, ftsWord(word), from, to)
		if err != nil {
			return nil, err
		}
		matched := make(map[string]bool)
		for _, hit := range hits {
			if _, ok := position[hit.ConversationID]; ok {
				matched[hit.ConversationID] = true
			}
		}
		weight := math.Log(1 + float64(len(recent))/float64(max(len(matched), 1)))
		for id := range matched {
			r := byID[id]
			if r == nil {
				r = &result{id: id, missing: slices.Clone(words[:i])}
				byID[id] = r
				messageScores[id] = make(map[int64]float64)
			}
			r.score += weight
		}
		for id, r := range byID {
			if !matched[id] {
				r.missing = append(r.missing, word)
			}
		}
		for _, hit := range hits {
			if matched[hit.ConversationID] && hit.MessageID != 0 {
				messageScores[hit.ConversationID][hit.MessageID] += weight
			}
		}
	}

	found := make([]result, 0, len(byID))
	for id, r := range byID {
		var best float64
		for _, messageID := range slices.Sorted(maps.Keys(messageScores[id])) {
			if score := messageScores[id][messageID]; score >= best {
				best, r.messageID = score, messageID
			}
		}
		found = append(found, *r)
	}
	slices.SortFunc(found, func(a, b result) int {
		// Sums of the same weights can differ in the last digits.
		if math.Abs(a.score-b.score) > 1e-9 {
			return cmp.Compare(b.score, a.score)
		}
		return cmp.Compare(position[a.id], position[b.id])
	})
	return found, nil
}

func (s *Service) writeResult(ctx context.Context, b *strings.Builder, r result, words []string) error {
	conv, err := s.store.GetConversation(ctx, r.id)
	if errors.Is(err, store.ErrNotFound) {
		return nil // deleted a moment ago
	}
	if err != nil {
		return err
	}
	b.WriteString("\n")
	writeConversation(b, conv)
	if len(r.missing) > 0 {
		fmt.Fprintf(b, "Words not found in it: %s\n", strings.Join(r.missing, ", "))
	}

	label := "First message"
	var msg store.Message
	if r.messageID != 0 {
		label = "Best match"
		msg, err = s.store.GetMessageExcerpt(ctx, r.messageID, ftsAny(words))
	} else {
		msg, err = s.store.GetFirstMessage(ctx, r.id)
		if runes := []rune(msg.BodyMarkdown); len(runes) > maxPreviewRunes {
			msg.BodyMarkdown = string(runes[:maxPreviewRunes]) + "…"
		}
	}
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(b, "%s, from %s at %s: %s\n", label, msg.SenderDisplayName, localTime(msg.CreatedAt),
		strings.Join(strings.Fields(msg.BodyMarkdown), " "))
	return nil
}

// Read returns a Conversation as text for the agent, a page at a time.
func (s *Service) Read(ctx context.Context, _ agent.CallbackScope, req ReadRequest) (string, error) {
	if strings.TrimSpace(req.ID) == "" {
		return "", fmt.Errorf("%w: id is required", chat.ErrInvalidInput)
	}
	conv, err := Find(ctx, s.store, req.ID)
	if errors.Is(err, store.ErrNotFound) {
		return "", fmt.Errorf("%w: no conversation has that id; use search_conversations to find it", chat.ErrNotFound)
	}
	if err != nil {
		return "", err
	}
	h, err := Load(ctx, s.store, conv)
	if err != nil {
		return "", err
	}
	entries := h.Entries
	if !req.IncludeSteps {
		entries = slices.DeleteFunc(entries, func(e Entry) bool { return e.Message == nil })
	}
	start := max(req.StartAt, 1)
	if start > 1 && start > len(entries) {
		return "", fmt.Errorf("%w: start_at is past the end, which is %d", chat.ErrInvalidInput, len(entries))
	}

	var b strings.Builder
	writeConversation(&b, conv)
	if req.IncludeSteps && h.StepsError != "" {
		fmt.Fprintf(&b, "Thinking and tool calls are missing: %s\n", h.StepsError)
	}
	if len(entries) == 0 {
		b.WriteString("It has no messages.\n")
		return b.String(), nil
	}
	format := Format{MaxText: maxMessageRunes, MaxTool: maxToolRunes, Time: localTime}
	written := 0
	for i := start - 1; i < len(entries); i++ {
		var one strings.Builder
		format.Write(&one, entries[i])
		size := utf8.RuneCountInString(one.String())
		if written > 0 && written+size > maxPageRunes {
			fmt.Fprintf(&b, "\n[There is more. To continue, read it again with start_at %d. The end is %d.]\n", i+1, len(entries))
			break
		}
		b.WriteString(one.String())
		written += size
	}
	return b.String(), nil
}

func writeConversation(b *strings.Builder, conv store.Conversation) {
	fmt.Fprintf(b, "Title: %s\n", conv.Title)
	fmt.Fprintf(b, "id: %s\n", conv.ID)
	fmt.Fprintf(b, "Whose: %s\n", conv.Owner)
	fmt.Fprintf(b, "Started: %s (%s)\n", localTime(conv.CreatedAt), conv.Origin)
	fmt.Fprintf(b, "Last active: %s\n", localTime(conv.UpdatedAt))
}

func localTime(s string) string {
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return s
	}
	return t.Local().Format("Mon 2006-01-02 15:04")
}

// localDay returns when a local date starts, addDays later, as saved in the
// database. An empty date gives an empty string.
func localDay(date string, addDays int) (string, error) {
	date = strings.TrimSpace(date)
	if date == "" {
		return "", nil
	}
	day, err := time.ParseInLocation(time.DateOnly, date, time.Local)
	if err != nil {
		return "", fmt.Errorf("%w: %q is not a date like 2026-01-31", chat.ErrInvalidInput, date)
	}
	return day.AddDate(0, 0, addDays).UTC().Format(time.RFC3339), nil
}

func splitWords(s string) []string {
	var words []string
	for _, word := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		if !slices.Contains(words, word) {
			words = append(words, word)
		}
	}
	return words
}

// ftsWord makes a full-text query for words that start with word. It leaves off
// a plural "s", so "lights" also finds "light". Very short words match whole.
func ftsWord(word string) string {
	n := utf8.RuneCountInString(word)
	if n < 3 {
		return `"` + word + `"`
	}
	if n > 3 && strings.HasSuffix(word, "s") && !strings.HasSuffix(word, "ss") {
		word = strings.TrimSuffix(word, "s")
	}
	return `"` + word + `"*`
}

func ftsAny(words []string) string {
	queries := make([]string, len(words))
	for i, word := range words {
		queries[i] = ftsWord(word)
	}
	return strings.Join(queries, " OR ")
}
