// Package research runs long work in Conversations of its own and notifies
// people when it ends. Any Conversation with the agent can start it.
package research

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/bowmanjd/attache/internal/agent"
	"github.com/bowmanjd/attache/internal/chat"
	"github.com/bowmanjd/attache/internal/config"
	"github.com/bowmanjd/attache/internal/prompts"
	"github.com/bowmanjd/attache/internal/push"
	"github.com/bowmanjd/attache/internal/store"
)

const (
	household = "household"
	// maxRunning leaves the local model free to answer other Conversations.
	maxRunning  = 1
	maxRestarts = 2
	listLimit   = 10

	notifyTimeout      = 30 * time.Second
	defaultSettleDelay = 3 * time.Second
)

// ServiceCaller calls a Home Assistant service action.
type ServiceCaller interface {
	CallService(ctx context.Context, domain, service string, payload map[string]any) error
}

// NotificationChoice says which phone apps a Member wants to be notified in.
type NotificationChoice interface {
	UsesApp(ctx context.Context, member string) bool
	UsesPhone(ctx context.Context, member string) bool
}

type Options struct {
	Config *config.Config
	Roster *config.MemberRoster
	Store  *store.Store
	Chat   *chat.Service
	Push   *push.Service
	// HomeAssistant may be nil, which turns off Home Assistant app notifications.
	HomeAssistant ServiceCaller
	// Choice may be nil, which notifies people in both apps.
	Choice      NotificationChoice
	SettleDelay time.Duration
}

type Service struct {
	externalURL   string
	roster        *config.MemberRoster
	store         *store.Store
	chat          *chat.Service
	push          *push.Service
	homeAssistant ServiceCaller
	choice        NotificationChoice
	prompts       *prompts.Library
	settleDelay   time.Duration

	startMu sync.Mutex

	ctx    context.Context
	cancel context.CancelFunc
	mu     sync.Mutex
	closed bool
	wg     sync.WaitGroup
}

type StartRequest struct {
	Title string `json:"title"`
	Task  string `json:"task"`
	// ForEveryone confirms that research asked for by an unknown speaker is for the household.
	ForEveryone bool `json:"for_everyone"`
}

type StartResponse struct {
	Started        bool   `json:"started"`
	ConversationID string `json:"conversation_id,omitempty"`
	URL            string `json:"url,omitempty"`
	Message        string `json:"message"`
}

type TaskRequest struct {
	ID string `json:"id"`
}

type TaskView struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	Owner     string `json:"owner"`
	Status    string `json:"status"`
	StartedAt string `json:"started_at"`
	EndedAt   string `json:"ended_at,omitempty"`
	URL       string `json:"url,omitempty"`
	Result    string `json:"result,omitempty"`
}

type CheckResponse struct {
	Tasks []TaskView `json:"tasks"`
}

type CancelResponse struct {
	Cancelled bool   `json:"cancelled"`
	Message   string `json:"message"`
}

// New creates the service and starts watching for the end of research turns.
func New(opts Options) *Service {
	delay := opts.SettleDelay
	if delay <= 0 {
		delay = defaultSettleDelay
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{
		externalURL:   strings.TrimRight(strings.TrimSpace(opts.Config.ExternalURL), "/"),
		roster:        opts.Roster,
		store:         opts.Store,
		chat:          opts.Chat,
		push:          opts.Push,
		homeAssistant: opts.HomeAssistant,
		choice:        opts.Choice,
		prompts:       prompts.New(opts.Config.PromptsDir),
		settleDelay:   delay,
		ctx:           ctx,
		cancel:        cancel,
	}
	opts.Chat.SetTurnObserver(s.turnEnded)
	if s.push != nil && s.choice != nil {
		s.push.SetAnswerRecipients(s.answerRecipients)
	}
	return s
}

// answerRecipients leaves out people who chose the Home Assistant app for the
// end of research. Every other answer goes to every Participant.
func (s *Service) answerRecipients(ctx context.Context, conv store.Conversation) []string {
	task, err := s.store.GetResearchTask(ctx, conv.ID)
	if err != nil || !task.Active() {
		return conv.Participants
	}
	return s.appUsers(ctx, conv)
}

func (s *Service) appUsers(ctx context.Context, conv store.Conversation) []string {
	if s.choice == nil {
		return conv.Participants
	}
	var out []string
	for _, member := range conv.Participants {
		if s.choice.UsesApp(ctx, member) {
			out = append(out, member)
		}
	}
	return out
}

// Close stops watching. Research that is still running is left marked as
// running, so Resume continues it after the next start.
func (s *Service) Close() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.cancel()
	s.wg.Wait()
}

func (s *Service) goRun(fn func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		fn()
	}()
}

// ScriptScope stands in for a Conversation when a scheduled script asks for
// research. The script names who it is for.
func (s *Service) ScriptScope(name string) (agent.CallbackScope, error) {
	owner := household
	switch name = strings.TrimSpace(name); {
	case name == "":
		return agent.CallbackScope{}, fmt.Errorf("%w: outside a conversation, say who this is for with --for NAME, or --for household", chat.ErrInvalidInput)
	case !strings.EqualFold(name, household):
		var err error
		if owner, err = s.roster.FindMember(name); err != nil {
			return agent.CallbackScope{}, fmt.Errorf("%w: %v, or household for everyone", chat.ErrInvalidInput, err)
		}
	}
	return agent.CallbackScope{Owner: owner, Origin: "script"}, nil
}

// Start handles `attache research start`.
func (s *Service) Start(ctx context.Context, scope agent.CallbackScope, req StartRequest) (StartResponse, error) {
	title, task := strings.TrimSpace(req.Title), strings.TrimSpace(req.Task)
	if title == "" || task == "" {
		return StartResponse{}, fmt.Errorf("%w: title and task are required", chat.ErrInvalidInput)
	}
	if current, err := s.store.GetResearchTask(ctx, scope.ConversationID); err == nil && current.Active() {
		return StartResponse{Message: "This conversation is already the research task. Do the work here."}, nil
	}

	// A task delegated by voice cannot ask anyone, so only live speech is questioned.
	if scope.Owner == household && scope.Origin == "voice_live" && !req.ForEveryone {
		return StartResponse{Message: `Not started, because it is not known who to notify. Ask "Who is this?", then call identify_speaker with this request as pending_request. ` +
			"If it is for everyone or they would rather not say, start it again with --for-everyone."}, nil
	}
	var participants []string
	if scope.ConversationID != "" {
		asking, err := s.store.GetConversation(ctx, scope.ConversationID)
		if err != nil {
			return StartResponse{}, err
		}
		participants = asking.Participants
	}

	s.startMu.Lock()
	defer s.startMu.Unlock()
	running, err := s.store.ListRunningResearch(ctx)
	if err != nil {
		return StartResponse{}, err
	}
	if len(running) >= maxRunning {
		return StartResponse{Message: "Not started: another research task is still running, and only one can run at a time. " +
			"Tell the person, and offer to try again after it finishes."}, nil
	}

	conv, err := s.chat.CreateResearchConversation(ctx, scope.Owner, title, participants)
	if err != nil {
		return StartResponse{}, err
	}
	requestedBy := scope.Owner
	if strings.HasPrefix(scope.Origin, "voice_") {
		// It was asked for aloud, so an unknown speaker may later check on or cancel it.
		requestedBy = household
	}
	if err := s.store.CreateResearchTask(ctx, conv.ID, requestedBy); err != nil {
		return StartResponse{}, err
	}
	prompt := s.prompts.Render("research-task", prompts.Vars{"Task": task})
	if _, err := s.chat.DispatchWithPrompt(s.ctx, conv.ID, scope.Owner, task, prompt); err != nil {
		_, _ = s.store.EndResearchTask(ctx, conv.ID, store.ResearchFailed)
		return StartResponse{}, fmt.Errorf("start research: %w", err)
	}

	return StartResponse{
		Started:        true,
		ConversationID: conv.ID,
		URL:            s.conversationURL(conv.ID),
		Message:        "Research started in its own conversation. Do not do this work here. " + s.describeNotification(ctx, conv),
	}, nil
}

func (s *Service) describeNotification(ctx context.Context, conv store.Conversation) string {
	var reachable, unreachable []string
	for _, member := range conv.Participants {
		subs, _ := s.store.ListPushSubscriptions(ctx, member)
		if len(subs) > 0 || s.phoneAction(member) != "" {
			reachable = append(reachable, s.chat.MemberDisplayName(member))
		} else {
			unreachable = append(unreachable, s.chat.MemberDisplayName(member))
		}
	}
	var out []string
	if len(reachable) > 0 {
		out = append(out, "Will get a notification with a link to the result: "+strings.Join(reachable, ", ")+".")
	}
	if len(unreachable) > 0 {
		out = append(out, "Has notifications turned off, so must open Attaché to see the result: "+strings.Join(unreachable, ", ")+".")
	}
	return strings.Join(out, " ")
}

// Check handles `attache research check`. Without an ID it lists recent tasks.
func (s *Service) Check(ctx context.Context, scope agent.CallbackScope, req TaskRequest) (CheckResponse, error) {
	if id := strings.TrimSpace(req.ID); id != "" {
		task, err := s.visibleTask(ctx, scope, id)
		if err != nil {
			return CheckResponse{}, err
		}
		view := s.view(task)
		// A task asked for by voice belongs to one Member, but anyone may be speaking.
		if task.Status == store.ResearchCompleted && (task.Owner == scope.Owner || task.Owner == household) {
			if view.Result, err = s.lastAnswer(ctx, id); err != nil {
				return CheckResponse{}, err
			}
		}
		return CheckResponse{Tasks: []TaskView{view}}, nil
	}
	tasks, err := s.store.ListResearchVisibleTo(ctx, scope.Owner, listLimit)
	if err != nil {
		return CheckResponse{}, err
	}
	res := CheckResponse{Tasks: make([]TaskView, 0, len(tasks))}
	for _, task := range tasks {
		res.Tasks = append(res.Tasks, s.view(task))
	}
	return res, nil
}

// Cancel handles `attache research cancel`. Without an ID it cancels the
// newest active task.
func (s *Service) Cancel(ctx context.Context, scope agent.CallbackScope, req TaskRequest) (CancelResponse, error) {
	var task store.ResearchTask
	if id := strings.TrimSpace(req.ID); id != "" {
		var err error
		if task, err = s.visibleTask(ctx, scope, id); err != nil {
			return CancelResponse{}, err
		}
	} else {
		tasks, err := s.store.ListResearchVisibleTo(ctx, scope.Owner, listLimit)
		if err != nil {
			return CancelResponse{}, err
		}
		for _, t := range tasks {
			if t.Active() {
				task = t
				break
			}
		}
	}
	if !task.Active() {
		return CancelResponse{Message: "No running research can be cancelled from here. A person's private research can be stopped in its own conversation in Attaché."}, nil
	}
	if _, err := s.store.EndResearchTask(ctx, task.ConversationID, store.ResearchCancelled); err != nil {
		return CancelResponse{}, err
	}
	if err := s.chat.StopConversation(ctx, task.ConversationID); err != nil {
		return CancelResponse{}, fmt.Errorf("stop research: %w", err)
	}
	return CancelResponse{Cancelled: true, Message: "Cancelled: " + task.Title + "."}, nil
}

func (s *Service) visibleTask(ctx context.Context, scope agent.CallbackScope, id string) (store.ResearchTask, error) {
	task, err := s.store.GetResearchTask(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return store.ResearchTask{}, chat.ErrNotFound
	}
	if err != nil {
		return store.ResearchTask{}, err
	}
	if task.Owner != scope.Owner && task.Owner != household && task.RequestedBy != scope.Owner {
		return store.ResearchTask{}, chat.ErrNotFound
	}
	return task, nil
}

func (s *Service) view(t store.ResearchTask) TaskView {
	return TaskView{
		ID:        t.ConversationID,
		Title:     t.Title,
		Owner:     t.Owner,
		Status:    t.Status,
		StartedAt: t.CreatedAt,
		EndedAt:   t.CompletedAt,
		URL:       s.conversationURL(t.ConversationID),
	}
}

func (s *Service) lastAnswer(ctx context.Context, conversationID string) (string, error) {
	msgs, err := s.store.ListAllMessages(ctx, conversationID)
	if err != nil {
		return "", err
	}
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i].SenderKind == "agent" {
			return msgs[i].BodyMarkdown, nil
		}
	}
	return "", nil
}

func (s *Service) turnEnded(end chat.TurnEnd) {
	task, err := s.store.GetResearchTask(context.Background(), end.ConversationID)
	if err != nil || !task.Active() {
		return
	}
	switch {
	case end.Outcome == chat.TurnCompleted && end.HelpRequested:
		if err := s.store.MarkResearchNeedsBrowser(context.Background(), task.ConversationID); err != nil {
			slog.Warn("could not update research", "conversation_id", task.ConversationID, "error", err)
		}
		s.goRun(func() { s.notifyPhones(task, "Atty needs your help in the browser to continue.") })
	case end.Outcome == chat.TurnCompleted:
		if s.end(task, store.ResearchCompleted) {
			// The answer itself already sent an Attaché notification.
			s.goRun(func() { s.notifyPhones(task, "Research finished. Tap to read it.") })
		}
	default:
		// During a shutdown the agent process can end before Close is called.
		// Waiting tells that apart from a real failure or a person's stop.
		s.goRun(func() {
			select {
			case <-s.ctx.Done():
				return
			case <-time.After(s.settleDelay):
			}
			if end.Outcome == chat.TurnAborted {
				s.end(task, store.ResearchCancelled)
				return
			}
			s.fail(task)
		})
	}
}

func (s *Service) end(task store.ResearchTask, status string) bool {
	ended, err := s.store.EndResearchTask(context.Background(), task.ConversationID, status)
	if err != nil {
		slog.Warn("could not update research", "conversation_id", task.ConversationID, "error", err)
	}
	return ended
}

func (s *Service) fail(task store.ResearchTask) {
	if !s.end(task, store.ResearchFailed) {
		return
	}
	const text = "The research stopped before it finished. Tap to see how far it got."
	if conv, err := s.store.GetConversation(s.ctx, task.ConversationID); err == nil {
		ctx, cancel := context.WithTimeout(s.ctx, notifyTimeout)
		conv.Participants = s.appUsers(ctx, conv)
		s.push.NotifyAgentAnswer(ctx, conv, store.Message{BodyMarkdown: text})
		cancel()
	}
	s.notifyPhones(task, text)
}

// Resume continues research that a restart interrupted. Call it once the server
// is accepting the agent's requests.
func (s *Service) Resume() {
	s.goRun(func() {
		tasks, err := s.store.ListRunningResearch(s.ctx)
		if err != nil {
			slog.Warn("could not look for interrupted research", "error", err)
			return
		}
		for _, task := range tasks {
			if err := s.resume(task); err != nil && s.ctx.Err() == nil {
				slog.Warn("could not resume research", "conversation_id", task.ConversationID, "error", err)
				s.fail(task)
			}
		}
	})
}

func (s *Service) resume(task store.ResearchTask) error {
	if task.Restarts >= maxRestarts {
		return errors.New("interrupted too many times")
	}
	if err := s.store.CountResearchRestart(s.ctx, task.ConversationID); err != nil {
		return err
	}
	msgs, err := s.store.ListAllMessages(s.ctx, task.ConversationID)
	if err != nil {
		return err
	}
	if len(msgs) == 0 {
		return errors.New("the task text is missing")
	}
	prompt := s.prompts.Render("research-resumed", prompts.Vars{"Task": msgs[0].BodyMarkdown})
	_, err = s.chat.DispatchWithPrompt(s.ctx, task.ConversationID, task.Owner, "", prompt)
	return err
}

// notifyPhones sends text through the Home Assistant app. It leaves out the
// answer, because these messages pass through outside servers unencrypted.
func (s *Service) notifyPhones(task store.ResearchTask, text string) {
	conv, err := s.store.GetConversation(s.ctx, task.ConversationID)
	if err != nil {
		return
	}
	data := map[string]any{"tag": "attache-conv-" + conv.ID}
	if link := s.conversationURL(conv.ID); link != "" {
		data["clickAction"] = link // Android
		data["url"] = link         // iOS
	}
	for _, member := range conv.Participants {
		action := s.phoneAction(member)
		if action == "" || (s.choice != nil && !s.choice.UsesPhone(s.ctx, member)) {
			continue
		}
		if muted, err := s.store.IsParticipantMuted(s.ctx, conv.ID, member); err == nil && muted {
			continue
		}
		ctx, cancel := context.WithTimeout(s.ctx, notifyTimeout)
		err := s.homeAssistant.CallService(ctx, "notify", action, map[string]any{
			"title":   conv.Title,
			"message": text,
			"data":    data,
		})
		cancel()
		if err != nil {
			slog.Warn("could not notify through Home Assistant", "conversation_id", conv.ID, "action", action, "error", err)
		}
	}
}

// phoneAction returns the Member's notify action without its domain, or "".
func (s *Service) phoneAction(member string) string {
	if s.homeAssistant == nil {
		return ""
	}
	entry, _ := s.roster.LookupMember(member)
	return strings.TrimPrefix(strings.TrimSpace(entry.HomeAssistantNotify), "notify.")
}

func (s *Service) conversationURL(id string) string {
	if s.externalURL == "" {
		return ""
	}
	return s.externalURL + "/c/" + id
}
