package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

type VoiceTask struct {
	ID             string  `json:"task_id"`
	ConversationID string  `json:"conversation_id"`
	Owner          string  `json:"owner,omitempty"`
	Title          string  `json:"title,omitempty"`
	SatelliteID    *string `json:"satellite_id,omitempty"`
	Status         string  `json:"status"`
	Summary        *string `json:"summary,omitempty"`
	CreatedAt      string  `json:"created_at"`
	CompletedAt    *string `json:"completed_at,omitempty"`
}

type CreateVoiceTaskParams struct {
	ID             string
	ConversationID string
	SatelliteID    string
	Status         string
	Summary        string
}

type UpdateVoiceTaskParams struct {
	Status      string
	Summary     *string
	CompletedAt *string
}

func (s *Store) CreateVoiceTask(ctx context.Context, p CreateVoiceTaskParams) (VoiceTask, error) {
	id := strings.TrimSpace(p.ID)
	if id == "" {
		id = NewID("vtask")
	}
	status := strings.TrimSpace(p.Status)
	if status == "" {
		status = "running"
	}
	now := NowRFC3339Nano()

	_, err := s.db.ExecContext(ctx, `
		INSERT INTO voice_tasks (
			id, conversation_id, satellite_id, status, summary, created_at
		) VALUES (?, ?, ?, ?, ?, ?)`,
		id, p.ConversationID, nullString(p.SatelliteID), status, nullString(p.Summary), now,
	)
	if err != nil {
		return VoiceTask{}, fmt.Errorf("insert voice_task: %w", err)
	}
	return s.GetVoiceTask(ctx, id)
}

func (s *Store) UpdateVoiceTask(ctx context.Context, id string, p UpdateVoiceTaskParams) (VoiceTask, error) {
	var sets []string
	var args []any
	if st := strings.TrimSpace(p.Status); st != "" {
		sets = append(sets, "status = ?")
		args = append(args, st)
	}
	if p.Summary != nil {
		sets = append(sets, "summary = ?")
		args = append(args, nullString(*p.Summary))
	}
	if p.CompletedAt != nil {
		sets = append(sets, "completed_at = ?")
		args = append(args, nullString(*p.CompletedAt))
	}
	if len(sets) == 0 {
		return s.GetVoiceTask(ctx, id)
	}
	args = append(args, id)
	res, err := s.db.ExecContext(ctx, `UPDATE voice_tasks SET `+strings.Join(sets, ", ")+` WHERE id = ?`, args...)
	if err != nil {
		return VoiceTask{}, fmt.Errorf("update voice_task %s: %w", id, err)
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return VoiceTask{}, ErrNotFound
	}
	return s.GetVoiceTask(ctx, id)
}

// MarkActiveVoiceTasksNeedsBrowser transitions any active voice_tasks row for
// conversationID to status 'needs_browser' when Atty requests User-Driven Browsing.
func (s *Store) MarkActiveVoiceTasksNeedsBrowser(ctx context.Context, conversationID, summary string) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE voice_tasks
		SET status = 'needs_browser',
		    summary = COALESCE(NULLIF(?, ''), summary)
		WHERE conversation_id = ?
		  AND status IN ('waiting_for_model', 'running')`,
		strings.TrimSpace(summary), strings.TrimSpace(conversationID),
	)
	if err != nil {
		return fmt.Errorf("mark voice_tasks needs_browser for %s: %w", conversationID, err)
	}
	return nil
}

// MemberParticipatesInOwnerConversation reports whether memberID is a Participant
// in any Conversation owned by owner (case-insensitive).
func (s *Store) MemberParticipatesInOwnerConversation(ctx context.Context, memberID, owner string) (bool, error) {
	var one int
	err := s.db.QueryRowContext(ctx, `
		SELECT 1
		FROM participants p
		JOIN conversations c ON c.id = p.conversation_id
		WHERE LOWER(p.member_id) = LOWER(?)
		  AND LOWER(c.owner) = LOWER(?)
		LIMIT 1`,
		strings.TrimSpace(memberID), strings.TrimSpace(owner),
	).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check participant access to owner %s: %w", owner, err)
	}
	return true, nil
}

func (s *Store) GetVoiceTask(ctx context.Context, id string) (VoiceTask, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT vt.id, vt.conversation_id, c.owner, c.title, vt.satellite_id,
		       vt.status, vt.summary, vt.created_at, vt.completed_at
		FROM voice_tasks vt
		JOIN conversations c ON c.id = vt.conversation_id
		WHERE vt.id = ?`, id)
	vt, err := scanVoiceTask(row)
	if errors.Is(err, sql.ErrNoRows) {
		return VoiceTask{}, ErrNotFound
	}
	return vt, err
}

// GetVoiceTaskVisibleTo resolves a voice task by task_id or conversation_id while
// enforcing speaker visibility (named Member sees participant + household; household sees household only).
func (s *Store) GetVoiceTaskVisibleTo(ctx context.Context, speaker, idOrConvID string) (VoiceTask, error) {
	target := strings.TrimSpace(idOrConvID)
	if target == "" {
		return VoiceTask{}, ErrNotFound
	}
	visClause, visArgs := voiceSpeakerVisibilityClause(speaker)
	args := make([]any, 0, len(visArgs)+3)
	args = append(args, target, target)
	args = append(args, visArgs...)
	args = append(args, target)

	query := `
		SELECT vt.id, vt.conversation_id, c.owner, c.title, vt.satellite_id,
		       vt.status, vt.summary, vt.created_at, vt.completed_at
		FROM voice_tasks vt
		JOIN conversations c ON c.id = vt.conversation_id
		WHERE (vt.id = ? OR vt.conversation_id = ?)
		  AND ` + visClause + `
		ORDER BY CASE WHEN vt.id = ? THEN 0 ELSE 1 END, vt.created_at DESC, vt.rowid DESC
		LIMIT 1`

	vt, err := scanVoiceTask(s.db.QueryRowContext(ctx, query, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return VoiceTask{}, ErrNotFound
	}
	return vt, err
}

// ListVoiceTasksVisibleTo returns active and recent voice tasks visible to speaker,
// ordered with active tasks first and newest tasks first within each group.
func (s *Store) ListVoiceTasksVisibleTo(ctx context.Context, speaker string, activeOnly bool, limit int) ([]VoiceTask, error) {
	if limit <= 0 || limit > 100 {
		limit = 20
	}
	visClause, args := voiceSpeakerVisibilityClause(speaker)
	where := visClause
	if activeOnly {
		where += " AND vt.status IN ('waiting_for_model', 'running', 'needs_browser')"
	}
	args = append(args, limit)

	query := `
		SELECT vt.id, vt.conversation_id, c.owner, c.title, vt.satellite_id,
		       vt.status, vt.summary, vt.created_at, vt.completed_at
		FROM voice_tasks vt
		JOIN conversations c ON c.id = vt.conversation_id
		WHERE ` + where + `
		ORDER BY CASE WHEN vt.status IN ('waiting_for_model', 'running', 'needs_browser') THEN 0 ELSE 1 END,
		         vt.created_at DESC, vt.rowid DESC
		LIMIT ?`

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list voice_tasks: %w", err)
	}
	defer rows.Close()

	tasks := make([]VoiceTask, 0)
	for rows.Next() {
		vt, err := scanVoiceTask(rows)
		if err != nil {
			return nil, err
		}
		tasks = append(tasks, vt)
	}
	return tasks, rows.Err()
}

func voiceSpeakerVisibilityClause(speaker string) (string, []any) {
	sp := strings.TrimSpace(speaker)
	if sp == "" || strings.EqualFold(sp, "household") {
		return "c.owner = 'household'", nil
	}
	return "(c.owner = 'household' OR EXISTS (SELECT 1 FROM participants p WHERE p.conversation_id = vt.conversation_id AND p.member_id = ?))", []any{sp}
}

func scanVoiceTask(r rowScanner) (VoiceTask, error) {
	var vt VoiceTask
	var satID, summary, completedAt sql.NullString
	err := r.Scan(
		&vt.ID, &vt.ConversationID, &vt.Owner, &vt.Title, &satID,
		&vt.Status, &summary, &vt.CreatedAt, &completedAt,
	)
	if err != nil {
		return VoiceTask{}, err
	}
	if satID.Valid {
		vt.SatelliteID = &satID.String
	}
	if summary.Valid {
		vt.Summary = &summary.String
	}
	if completedAt.Valid {
		vt.CompletedAt = &completedAt.String
	}
	return vt, nil
}
