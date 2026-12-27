package voice

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/bowmanjd/attache/internal/agent"
)

const (
	stopWorkTimeout     = 10 * time.Second
	endListeningTimeout = 2 * time.Minute
)

type StopRequest struct {
	SatelliteID string `json:"satellite_id"`
}

type StopResponse struct {
	Stopped int `json:"stopped"`
}

type EndConversationResponse struct {
	Message string `json:"message"`
}

// StopLive handles POST /api/v1/voice/stop, for a satellite's button or stop word.
func (s *Service) StopLive(req StopRequest) StopResponse {
	return StopResponse{Stopped: s.stopLiveTurns(s.satelliteOrDefault(req.SatelliteID), "")}
}

// EndConversation handles the agent's end_conversation tool.
func (s *Service) EndConversation(scope agent.CallbackScope) EndConversationResponse {
	s.liveMu.Lock()
	satID := s.liveContexts[scope.ConversationID].SatelliteID
	s.liveMu.Unlock()
	if satID == "" {
		satID = scope.VoiceSatelliteID
	}
	s.endListening(s.satelliteOrDefault(satID))
	return EndConversationResponse{Message: s.prompts.Render("voice-conversation-ended", nil)}
}

// handleStopPhrase answers a spoken stop phrase without involving the model.
func (s *Service) handleStopPhrase(haConvID, satelliteID, userText string, onChunk func(string) error) (LiveChatOutcome, bool) {
	convID := ""
	if binding, err := s.store.GetVoiceBinding(s.bgCtx, haConvID); err == nil {
		convID = binding.ConversationID
		if satelliteID == "" && binding.SatelliteID != nil {
			satelliteID = *binding.SatelliteID
		}
	}

	phrases := parseStopPhrases(s.prompts.Render("voice-stop-phrases", nil))
	action := phrases.match(userText, s.lastReplyAsked(convID))
	if action == notStop {
		return LiveChatOutcome{}, false
	}

	satID := s.satelliteOrDefault(satelliteID)
	s.endListening(satID)
	if action == stopWork {
		s.stopLiveTurns(satID, haConvID)
	}

	reply := s.prompts.Render("voice-stopped", nil)
	if convID != "" {
		if err := s.chat.RecordVoiceStop(s.bgCtx, convID, userText, reply); err != nil {
			slog.Warn("could not save spoken stop", "conversation_id", convID, "error", err)
		}
	}
	if err := onChunk(reply); err != nil {
		return LiveChatOutcome{ClientDropped: true}, true
	}
	return LiveChatOutcome{Completed: true}, true
}

// stopLiveTurns cancels running live turns on a satellite or Home Assistant
// conversation and returns how many there were. They are not announced.
func (s *Service) stopLiveTurns(satelliteID, haConvID string) int {
	var convIDs []string
	s.liveMu.Lock()
	for _, turn := range s.activeTurns {
		turn.mu.Lock()
		if !turn.finished && (turn.satelliteID == satelliteID || turn.haConversationID == haConvID) {
			turn.stopped = true
			convIDs = append(convIDs, turn.conversationID)
		}
		turn.mu.Unlock()
	}
	s.liveMu.Unlock()

	for _, convID := range convIDs {
		ctx, cancel := context.WithTimeout(s.bgCtx, stopWorkTimeout)
		if err := s.chat.StopVoiceConversation(ctx, convID); err != nil {
			slog.Warn("could not stop voice work", "conversation_id", convID, "error", err)
		}
		cancel()
	}
	return len(convIDs)
}

// endListening asks Home Assistant to keep the microphone closed after the
// current reply. The script runs until the reply ends, so nothing waits for it.
func (s *Service) endListening(satelliteID string) {
	script := strings.TrimPrefix(strings.TrimSpace(s.cfg.Voice.EndListeningScript), "script.")
	if script == "" || s.announcer == nil {
		return
	}
	s.bgWG.Add(1)
	go func() {
		defer s.bgWG.Done()
		ctx, cancel := context.WithTimeout(s.bgCtx, endListeningTimeout)
		defer cancel()
		if err := s.announcer.CallService(ctx, "script", script, map[string]any{"satellite_id": satelliteID}); err != nil {
			slog.Warn("could not close the satellite microphone", "satellite_id", satelliteID, "error", err)
		}
	}()
}

func (s *Service) lastReplyAsked(convID string) bool {
	if convID == "" {
		return false
	}
	msgs, err := s.store.ListAllMessages(s.bgCtx, convID)
	if err != nil {
		return false
	}
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].SenderKind == "agent" {
			return strings.HasSuffix(StripMarkdown(msgs[i].BodyMarkdown), "?")
		}
	}
	return false
}

func (s *Service) satelliteOrDefault(satelliteID string) string {
	satelliteID = strings.TrimSpace(satelliteID)
	if satelliteID == "" && s.announcer != nil {
		return s.announcer.DefaultSatelliteID()
	}
	return satelliteID
}
