package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

const (
	ResearchRunning      = "running"
	ResearchNeedsBrowser = "needs_browser"
	ResearchCompleted    = "completed"
	ResearchFailed       = "failed"
	ResearchCancelled    = "cancelled"
)

// ResearchTask is long work that runs in its own Conversation.
type ResearchTask struct {
	ConversationID string
	Title          string
	Owner          string
	RequestedBy    string // the Member who asked, or "household" when asked for by voice
	Status         string
	Restarts       int
	CreatedAt      string
	CompletedAt    string
}

func (t ResearchTask) Active() bool {
	return t.Status == ResearchRunning || t.Status == ResearchNeedsBrowser
}

const researchColumns = `
	r.conversation_id, c.title, c.owner, r.requested_by, r.status, r.restarts,
	r.created_at, COALESCE(r.completed_at, '')
	FROM research_tasks r JOIN conversations c ON c.id = r.conversation_id`

func scanResearch(row interface{ Scan(...any) error }) (ResearchTask, error) {
	var t ResearchTask
	err := row.Scan(&t.ConversationID, &t.Title, &t.Owner, &t.RequestedBy, &t.Status, &t.Restarts,
		&t.CreatedAt, &t.CompletedAt)
	return t, err
}

func (s *Store) CreateResearchTask(ctx context.Context, conversationID, requestedBy string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO research_tasks (conversation_id, requested_by, status, created_at)
		VALUES (?, ?, ?, ?)`,
		conversationID, requestedBy, ResearchRunning, NowRFC3339())
	if err != nil {
		return fmt.Errorf("insert research task: %w", err)
	}
	return nil
}

func (s *Store) GetResearchTask(ctx context.Context, conversationID string) (ResearchTask, error) {
	t, err := scanResearch(s.db.QueryRowContext(ctx, `SELECT`+researchColumns+` WHERE r.conversation_id = ?`, conversationID))
	if errors.Is(err, sql.ErrNoRows) {
		return ResearchTask{}, ErrNotFound
	}
	if err != nil {
		return ResearchTask{}, fmt.Errorf("get research task: %w", err)
	}
	return t, nil
}

// EndResearchTask records a final status and reports whether the task was still active.
func (s *Store) EndResearchTask(ctx context.Context, conversationID, status string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `
		UPDATE research_tasks SET status = ?, completed_at = ?
		WHERE conversation_id = ? AND status IN (?, ?)`,
		status, NowRFC3339(), conversationID, ResearchRunning, ResearchNeedsBrowser)
	if err != nil {
		return false, fmt.Errorf("end research task: %w", err)
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

func (s *Store) MarkResearchNeedsBrowser(ctx context.Context, conversationID string) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE research_tasks SET status = ? WHERE conversation_id = ? AND status = ?`,
		ResearchNeedsBrowser, conversationID, ResearchRunning)
	return err
}

func (s *Store) CountResearchRestart(ctx context.Context, conversationID string) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE research_tasks SET restarts = restarts + 1 WHERE conversation_id = ?`, conversationID)
	return err
}

func (s *Store) ListRunningResearch(ctx context.Context) ([]ResearchTask, error) {
	return s.listResearch(ctx, `SELECT`+researchColumns+`
		WHERE r.status = ? ORDER BY r.created_at`, ResearchRunning)
}

// ListResearchVisibleTo returns the newest tasks that owner has or asked for,
// plus the household's.
func (s *Store) ListResearchVisibleTo(ctx context.Context, owner string, limit int) ([]ResearchTask, error) {
	return s.listResearch(ctx, `SELECT`+researchColumns+`
		WHERE c.owner IN (?, 'household') OR r.requested_by = ?
		ORDER BY r.created_at DESC, r.rowid DESC LIMIT ?`, owner, owner, limit)
}

func (s *Store) listResearch(ctx context.Context, query string, args ...any) ([]ResearchTask, error) {
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list research tasks: %w", err)
	}
	defer rows.Close()
	var out []ResearchTask
	for rows.Next() {
		t, err := scanResearch(rows)
		if err != nil {
			return nil, fmt.Errorf("scan research task: %w", err)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}
