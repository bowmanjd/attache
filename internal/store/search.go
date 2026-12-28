package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// WordHit is a place where a word was found. MessageID is 0 for a title.
type WordHit struct {
	ConversationID string
	MessageID      int64
}

// These functions read every Member's Conversations and have no access checks.
// from is included and to is not. An empty from or to means no limit.

// ListConversationsWithMessages returns the IDs of Conversations that have
// Messages between from and to, except one, by newest such Message.
func (s *Store) ListConversationsWithMessages(ctx context.Context, exceptID, from, to string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT conversation_id
		FROM messages
		WHERE conversation_id <> ? AND created_at >= ? AND (? = '' OR created_at < ?)
		GROUP BY conversation_id
		ORDER BY MAX(id) DESC`, exceptID, from, to, to)
	if err != nil {
		return nil, fmt.Errorf("list conversations with messages: %w", err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// FindWord finds an FTS5 query in Messages between from and to, and in every title.
func (s *Store) FindWord(ctx context.Context, ftsQuery, from, to string) ([]WordHit, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT m.conversation_id, m.id
		FROM messages m
		WHERE m.id IN (SELECT rowid FROM messages_fts WHERE messages_fts MATCH ?)
		  AND m.created_at >= ? AND (? = '' OR m.created_at < ?)
		UNION ALL
		SELECT c.id, 0
		FROM conversations c
		WHERE c.rowid IN (SELECT rowid FROM conversations_fts WHERE conversations_fts MATCH ?)`,
		ftsQuery, from, to, to, ftsQuery)
	if err != nil {
		return nil, fmt.Errorf("find word: %w", err)
	}
	defer rows.Close()
	var hits []WordHit
	for rows.Next() {
		var hit WordHit
		if err := rows.Scan(&hit.ConversationID, &hit.MessageID); err != nil {
			return nil, err
		}
		hits = append(hits, hit)
	}
	return hits, rows.Err()
}

// GetMessageExcerpt returns the sender, time and the part of a Message that
// best matches an FTS5 query.
func (s *Store) GetMessageExcerpt(ctx context.Context, messageID int64, ftsQuery string) (Message, error) {
	return scanExcerpt(s.db.QueryRowContext(ctx, `
		SELECT m.sender_display_name, m.created_at, snippet(messages_fts, 0, '', '', '…', 50)
		FROM messages_fts
		JOIN messages m ON m.id = messages_fts.rowid
		WHERE messages_fts MATCH ? AND messages_fts.rowid = ?`, ftsQuery, messageID))
}

// GetFirstMessage returns the sender, time and text of a Conversation's first Message.
func (s *Store) GetFirstMessage(ctx context.Context, conversationID string) (Message, error) {
	return scanExcerpt(s.db.QueryRowContext(ctx, `
		SELECT sender_display_name, created_at, body_markdown
		FROM messages WHERE conversation_id = ? ORDER BY id LIMIT 1`, conversationID))
}

func scanExcerpt(row *sql.Row) (Message, error) {
	var m Message
	err := row.Scan(&m.SenderDisplayName, &m.CreatedAt, &m.BodyMarkdown)
	if errors.Is(err, sql.ErrNoRows) {
		return m, ErrNotFound
	}
	return m, err
}
