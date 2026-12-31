package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// DeleteMessages deletes Messages and their attachments, and returns the paths of
// the attachment files. It also clears the results of voice tasks that ended
// between from and to. An empty to means no limit.
func (s *Store) DeleteMessages(ctx context.Context, conversationID string, ids []int64, from, to string) ([]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	args := make([]any, 0, len(ids)+1)
	args = append(args, conversationID)
	for _, id := range ids {
		args = append(args, id)
	}
	in := `(?` + strings.Repeat(`,?`, len(ids)-1) + `)`

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	rows, err := tx.QueryContext(ctx, `
		SELECT a.storage_path FROM attachments a
		JOIN messages m ON m.id = a.message_id
		WHERE m.conversation_id = ? AND m.id IN `+in, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var paths []string
	for rows.Next() {
		var path string
		if err := rows.Scan(&path); err != nil {
			return nil, err
		}
		paths = append(paths, path)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM messages WHERE conversation_id = ? AND id IN `+in, args...); err != nil {
		return nil, fmt.Errorf("delete messages: %w", err)
	}
	// Voice tasks are timed more finely than Messages, so compare whole seconds.
	if _, err := tx.ExecContext(ctx, `
		UPDATE voice_tasks SET summary = NULL
		WHERE conversation_id = ?
		  AND substr(COALESCE(completed_at, created_at), 1, 19) >= substr(?, 1, 19)
		  AND (? = '' OR substr(COALESCE(completed_at, created_at), 1, 19) <= substr(?, 1, 19))`, conversationID, from, to, to); err != nil {
		return nil, fmt.Errorf("clear voice task results: %w", err)
	}
	return paths, tx.Commit()
}

// EraseDeleted removes deleted text from the write-ahead log, where SQLite keeps
// recent changes, including earlier versions of changed pages.
func (s *Store) EraseDeleted(ctx context.Context) error {
	var busy, logged, moved int
	if err := s.db.QueryRowContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &logged, &moved); err != nil {
		return err
	}
	if busy != 0 {
		return errors.New("another program is reading the database")
	}
	return nil
}

// TextMatch tells where in a Conversation an exact text was found.
type TextMatch struct {
	ConversationID string
	Messages       int
	Title          bool
	VoiceResult    bool
}

// FindExactText looks for text in every Member's Conversations. It has no access checks.
func (s *Store) FindExactText(ctx context.Context, text string) ([]TextMatch, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, in_messages, in_title, in_voice FROM (
			SELECT c.id, c.created_at,
			       (SELECT COUNT(*) FROM messages m WHERE m.conversation_id = c.id AND instr(m.body_markdown, ?) > 0) AS in_messages,
			       instr(c.title, ?) > 0 AS in_title,
			       EXISTS (SELECT 1 FROM voice_tasks v WHERE v.conversation_id = c.id AND instr(v.summary, ?) > 0) AS in_voice
			FROM conversations c
		)
		WHERE in_messages > 0 OR in_title OR in_voice
		ORDER BY created_at DESC`, text, text, text)
	if err != nil {
		return nil, fmt.Errorf("find text: %w", err)
	}
	defer rows.Close()
	var found []TextMatch
	for rows.Next() {
		var m TextMatch
		if err := rows.Scan(&m.ConversationID, &m.Messages, &m.Title, &m.VoiceResult); err != nil {
			return nil, err
		}
		found = append(found, m)
	}
	return found, rows.Err()
}

// ConversationIDsByAgentFile maps each agent file path to its Conversation.
func (s *Store) ConversationIDsByAgentFile(ctx context.Context) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT agent_file_path, id FROM conversations WHERE COALESCE(agent_file_path, '') <> ''`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	ids := make(map[string]string)
	for rows.Next() {
		var path, id string
		if err := rows.Scan(&path, &id); err != nil {
			return nil, err
		}
		ids[path] = id
	}
	return ids, rows.Err()
}
