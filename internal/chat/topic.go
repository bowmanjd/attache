package chat

import (
	"context"
	"log/slog"
	"regexp"
	"strings"
	"time"

	"github.com/bowmanjd/attache/internal/events"
	"github.com/bowmanjd/attache/internal/progress"
)

const (
	// Values of "detail" in an answer_status event whose text names a topic.
	StatusDetailThinking = "thinking"
	StatusDetailFound    = "found"

	topicMinChars  = 200
	topicMaxChars  = 1500
	topicInterval  = 8 * time.Second
	topicTimeout   = 4 * time.Second
	foundShownTime = 3 * time.Second
)

// streamActivity tracks what a running turn is doing. streamMu guards it.
type streamActivity struct {
	step     int // changes when thinking, a tool, or an answer starts
	answer   int // changes when an answer starts
	thinking string
	asking   bool
	askedAt  time.Time
	foundAt  time.Time
}

func (s *Service) activityLocked(convID string) *streamActivity {
	act := s.activity[convID]
	if act == nil {
		act = &streamActivity{}
		s.activity[convID] = act
	}
	return act
}

// noteThinking collects thinking text and now and then asks the title model what
// it is about, so people waiting can be told.
func (s *Service) noteThinking(convID, delta string) {
	s.streamMu.Lock()
	defer s.streamMu.Unlock()
	act := s.activityLocked(convID)
	act.thinking += delta
	if over := len(act.thinking) - topicMaxChars; over > 0 {
		act.thinking = strings.ToValidUTF8(act.thinking[over:], "")
	}
	if act.asking || len(act.thinking) < topicMinChars || time.Since(act.askedAt) < topicInterval {
		return
	}
	act.asking = true
	act.askedAt = time.Now()
	text, step := act.thinking, act.step
	s.announceTopic(convID, "progress-thinking-topic", "thinking topic", StatusDetailThinking, text, func(now *streamActivity) bool {
		now.asking = false
		return now.step == step
	})
}

var searchResultTitle = regexp.MustCompile(`(?m)^\d+\. (.+)$`)

// noteToolResult tells people what a finished search found.
func (s *Service) noteToolResult(convID, tool, output string) {
	var titles []string
	for _, m := range searchResultTitle.FindAllStringSubmatch(output, 6) {
		titles = append(titles, m[1])
	}
	if len(titles) == 0 {
		return
	}
	s.streamMu.Lock()
	defer s.streamMu.Unlock()
	answer := s.activityLocked(convID).answer
	s.announceTopic(convID, "progress-search-topic", tool+" found", StatusDetailFound, strings.Join(titles, "\n"), func(now *streamActivity) bool {
		if now.answer != answer {
			return false
		}
		now.foundAt = time.Now()
		return true
	})
}

// announceTopic asks for a topic in the background and publishes it as the
// Conversation's status if current, called with streamMu held, still allows it.
func (s *Service) announceTopic(convID, prompt, section, detail, text string, current func(*streamActivity) bool) {
	phrases := progress.Parse(s.prompts.Render("progress-phrases", nil))
	endpoint := s.cfg.TitleEndpointURL()
	if endpoint == "" || phrases.WithTopic(section, "x") == "" {
		return
	}
	started := s.activity[convID]
	s.bgWG.Add(1)
	go func() {
		defer s.bgWG.Done()
		status := phrases.WithTopic(section, s.requestTopic(endpoint, prompt, text))
		conv, err := s.store.GetConversation(s.bgCtx, convID)

		// Holding the lock while publishing keeps a late topic from following the answer.
		s.streamMu.Lock()
		defer s.streamMu.Unlock()
		act := s.activity[convID]
		if act == nil || act != started || !current(act) || status == "" || err != nil {
			return
		}
		s.streamStatus[convID] = status
		s.publishConvEvent(s.bgCtx, events.TypeAnswerStatus, convID, conv.Participants, map[string]any{"status": status, "tool": "", "detail": detail})
	}()
}

func (s *Service) requestTopic(endpoint, prompt, text string) string {
	ctx, cancel := context.WithTimeout(s.bgCtx, topicTimeout)
	defer cancel()
	instructions, examples := progress.ParseTopicPrompt(s.prompts.Render(prompt, nil))
	messages := []map[string]string{{"role": "system", "content": instructions}}
	for _, ex := range examples {
		messages = append(messages,
			map[string]string{"role": "user", "content": ex.Text},
			map[string]string{"role": "assistant", "content": ex.Topic})
	}
	messages = append(messages, map[string]string{"role": "user", "content": text})
	reply, truncated, err := s.askTitleModel(ctx, endpoint, map[string]any{
		"model":       strings.TrimSpace(s.cfg.Models.TitleModel),
		"temperature": 0,
		"max_tokens":  24,
		"stop":        []string{"\n", "<"},
		"messages":    messages,
	})
	if err != nil {
		slog.Debug("could not name a topic", "error", err)
		return ""
	}
	if truncated {
		return ""
	}
	return progress.CleanTopic(reply, text)
}
