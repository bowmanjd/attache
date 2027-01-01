package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

type AuthSession struct {
	IDHash     string
	MemberID   string
	CreatedAt  time.Time
	LastSeenAt time.Time
	ExpiresAt  time.Time
}

type APIToken struct {
	ID         string  `json:"id"`
	TokenHash  string  `json:"-"`
	Name       string  `json:"name"`
	Kind       string  `json:"kind"`
	MemberID   *string `json:"member_id,omitempty"`
	Platform   *string `json:"platform,omitempty"`
	CreatedAt  string  `json:"created_at"`
	LastUsedAt *string `json:"last_used_at,omitempty"`
	RevokedAt  *string `json:"revoked_at,omitempty"`
}

type CreateAPITokenParams struct {
	ID        string
	TokenHash string
	Name      string
	Kind      string // "member" or "bridge"
	MemberID  string
	Platform  string
	CreatedAt time.Time
}

type ConversationLink struct {
	Platform          string `json:"platform"`
	ExternalChannelID string `json:"external_channel_id"`
	ConversationID    string `json:"conversation_id"`
	CreatedAt         string `json:"created_at"`
}

func (s *Store) CreateAuthSession(ctx context.Context, idHash, memberID string, createdAt, lastSeenAt, expiresAt time.Time) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO auth_sessions (id_hash, member_id, created_at, last_seen_at, expires_at)
		VALUES (?, ?, ?, ?, ?)`,
		idHash,
		memberID,
		createdAt.UTC().Format(time.RFC3339),
		lastSeenAt.UTC().Format(time.RFC3339),
		expiresAt.UTC().Format(time.RFC3339),
	)
	return err
}

func (s *Store) GetAuthSession(ctx context.Context, idHash string) (AuthSession, error) {
	var sess AuthSession
	var createdStr, lastSeenStr, expiresStr string
	err := s.db.QueryRowContext(ctx, `
		SELECT id_hash, member_id, created_at, last_seen_at, expires_at
		FROM auth_sessions
		WHERE id_hash = ?`, idHash).Scan(&sess.IDHash, &sess.MemberID, &createdStr, &lastSeenStr, &expiresStr)
	if errors.Is(err, sql.ErrNoRows) {
		return AuthSession{}, ErrNotFound
	}
	if err != nil {
		return AuthSession{}, err
	}
	var parseErr error
	if sess.CreatedAt, parseErr = time.Parse(time.RFC3339, createdStr); parseErr != nil {
		return AuthSession{}, parseErr
	}
	if sess.LastSeenAt, parseErr = time.Parse(time.RFC3339, lastSeenStr); parseErr != nil {
		return AuthSession{}, parseErr
	}
	if sess.ExpiresAt, parseErr = time.Parse(time.RFC3339, expiresStr); parseErr != nil {
		return AuthSession{}, parseErr
	}
	return sess, nil
}

func (s *Store) TouchAuthSession(ctx context.Context, idHash string, lastSeenAt, expiresAt time.Time) error {
	res, err := s.db.ExecContext(ctx, `
		UPDATE auth_sessions SET last_seen_at = ?, expires_at = ?
		WHERE id_hash = ?`,
		lastSeenAt.UTC().Format(time.RFC3339),
		expiresAt.UTC().Format(time.RFC3339),
		idHash,
	)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) DeleteAuthSession(ctx context.Context, idHash string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM auth_sessions WHERE id_hash = ?`, idHash)
	return err
}

func (s *Store) CreateAPIToken(ctx context.Context, p CreateAPITokenParams) (APIToken, error) {
	id := p.ID
	if id == "" {
		id = NewID("tok")
	}
	created := p.CreatedAt
	if created.IsZero() {
		created = time.Now().UTC()
	}
	createdStr := created.UTC().Format(time.RFC3339)

	_, err := s.db.ExecContext(ctx, `
		INSERT INTO api_tokens (id, token_hash, name, kind, member_id, platform, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		id, p.TokenHash, strings.TrimSpace(p.Name), p.Kind,
		nullString(p.MemberID), nullString(p.Platform), createdStr,
	)
	if err != nil {
		return APIToken{}, fmt.Errorf("insert api_token: %w", err)
	}
	return s.GetAPITokenByHash(ctx, p.TokenHash)
}

func (s *Store) GetAPITokenByHash(ctx context.Context, tokenHash string) (APIToken, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, token_hash, name, kind, member_id, platform, created_at, last_used_at, revoked_at
		FROM api_tokens
		WHERE token_hash = ?`, tokenHash)
	tok, err := scanAPIToken(row)
	if errors.Is(err, sql.ErrNoRows) {
		return APIToken{}, ErrNotFound
	}
	return tok, err
}

func (s *Store) TouchAPITokenLastUsed(ctx context.Context, id string, usedAt time.Time) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE api_tokens SET last_used_at = ?
		WHERE id = ?`, usedAt.UTC().Format(time.RFC3339), id)
	return err
}

func (s *Store) ListMemberAPITokens(ctx context.Context, memberID string) ([]APIToken, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, token_hash, name, kind, member_id, platform, created_at, last_used_at, revoked_at
		FROM api_tokens
		WHERE kind = 'member' AND member_id = ?
		ORDER BY created_at DESC, id DESC`, memberID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanAPITokens(rows)
}

func (s *Store) ListAllAPITokens(ctx context.Context, kindFilter string) ([]APIToken, error) {
	var rows *sql.Rows
	var err error
	if kindFilter != "" && kindFilter != "all" {
		rows, err = s.db.QueryContext(ctx, `
			SELECT id, token_hash, name, kind, member_id, platform, created_at, last_used_at, revoked_at
			FROM api_tokens
			WHERE kind = ?
			ORDER BY created_at DESC, id DESC`, kindFilter)
	} else {
		rows, err = s.db.QueryContext(ctx, `
			SELECT id, token_hash, name, kind, member_id, platform, created_at, last_used_at, revoked_at
			FROM api_tokens
			ORDER BY created_at DESC, id DESC`)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanAPITokens(rows)
}

func (s *Store) RevokeMemberAPIToken(ctx context.Context, id, memberID string, revokedAt time.Time) error {
	res, err := s.db.ExecContext(ctx, `
		UPDATE api_tokens SET revoked_at = ?
		WHERE id = ? AND kind = 'member' AND member_id = ? AND revoked_at IS NULL`,
		revokedAt.UTC().Format(time.RFC3339), id, memberID,
	)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) RevokeAPIToken(ctx context.Context, id string, revokedAt time.Time) error {
	res, err := s.db.ExecContext(ctx, `
		UPDATE api_tokens SET revoked_at = ?
		WHERE id = ? AND revoked_at IS NULL`,
		revokedAt.UTC().Format(time.RFC3339), id,
	)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) UpsertExternalAccount(ctx context.Context, platform, externalUserID, memberID string) error {
	now := NowRFC3339()
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO external_accounts (platform, external_user_id, member_id, created_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(platform, external_user_id) DO UPDATE SET member_id = excluded.member_id`,
		platform, externalUserID, memberID, now,
	)
	return err
}

func (s *Store) LookupExternalAccount(ctx context.Context, platform, externalUserID string) (string, bool, error) {
	var memberID string
	err := s.db.QueryRowContext(ctx, `
		SELECT member_id FROM external_accounts
		WHERE platform = ? AND external_user_id = ?`,
		platform, externalUserID,
	).Scan(&memberID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return memberID, true, nil
}

func (s *Store) LinkConversation(ctx context.Context, platform, externalChannelID, conversationID string) error {
	now := NowRFC3339()
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO conversation_links (platform, external_channel_id, conversation_id, created_at)
		VALUES (?, ?, ?, ?)`,
		platform, externalChannelID, conversationID, now,
	)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") || strings.Contains(err.Error(), "PRIMARY KEY") {
			return ErrConflict
		}
		return err
	}
	return nil
}

func (s *Store) GetConversationLink(ctx context.Context, platform, externalChannelID string) (ConversationLink, error) {
	var link ConversationLink
	err := s.db.QueryRowContext(ctx, `
		SELECT platform, external_channel_id, conversation_id, created_at
		FROM conversation_links
		WHERE platform = ? AND external_channel_id = ?`,
		platform, externalChannelID,
	).Scan(&link.Platform, &link.ExternalChannelID, &link.ConversationID, &link.CreatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return ConversationLink{}, ErrNotFound
	}
	return link, err
}

func (s *Store) IsConversationLinkedToPlatform(ctx context.Context, conversationID, platform string) (bool, error) {
	var exists int
	err := s.db.QueryRowContext(ctx, `
		SELECT 1 FROM conversation_links
		WHERE conversation_id = ? AND platform = ?
		LIMIT 1`,
		conversationID, platform,
	).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func (s *Store) ListConversationLinkPlatforms(ctx context.Context, conversationID string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT DISTINCT platform FROM conversation_links
		WHERE conversation_id = ?
		ORDER BY platform ASC`, conversationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var platforms []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		platforms = append(platforms, p)
	}
	return platforms, rows.Err()
}

func (s *Store) ListLinkedConversations(ctx context.Context, platform string, opts ConversationListOptions) ([]Conversation, error) {
	limit := opts.Limit
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	archived := opts.Archived
	if archived == "" {
		archived = "false"
	}

	var where []string
	var args []any

	where = append(where, "l.platform = ?")
	args = append(args, platform)

	switch archived {
	case "false":
		where = append(where, "c.archived_at IS NULL")
	case "true":
		where = append(where, "c.archived_at IS NOT NULL")
	case "all":
	default:
		where = append(where, "c.archived_at IS NULL")
	}

	if q := strings.TrimSpace(opts.Query); q != "" {
		ftsQuery := sanitizeFTSQuery(q)
		where = append(where, `(
			c.rowid IN (SELECT rowid FROM conversations_fts WHERE conversations_fts MATCH ?)
			OR c.id IN (
				SELECT m.conversation_id
				FROM messages m
				JOIN messages_fts f ON f.rowid = m.id
				WHERE messages_fts MATCH ?
			)
		)`)
		args = append(args, ftsQuery, ftsQuery)
	}

	query := `
		SELECT DISTINCT c.id, c.owner, c.title, c.title_source, c.origin, c.voice_satellite_id,
		       c.agent_file_path, c.model_override, c.thinking_level, c.thinking_model, c.group_reply_mode,
		       c.archived_at, c.created_at, c.updated_at
		FROM conversations c
		JOIN conversation_links l ON l.conversation_id = c.id
		WHERE ` + strings.Join(where, " AND ") + `
		ORDER BY c.updated_at DESC, c.id DESC
		LIMIT ?`
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list linked conversations: %w", err)
	}
	defer rows.Close()

	var convs []Conversation
	for rows.Next() {
		conv, err := scanConversation(rows)
		if err != nil {
			return nil, err
		}
		convs = append(convs, conv)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	for i := range convs {
		parts, err := s.ListParticipants(ctx, convs[i].ID)
		if err != nil {
			return nil, err
		}
		convs[i].Participants = parts
	}
	return convs, nil
}

// CreateOrGetSourceMessage inserts a message or returns the existing message when
// (source_platform, source_message_id) already exists in the same Conversation.
func (s *Store) CreateOrGetSourceMessage(ctx context.Context, p CreateMessageParams) (Message, bool, error) {
	if p.SourcePlatform == "" || p.SourceMessageID == "" {
		msg, err := s.CreateMessage(ctx, p)
		return msg, err == nil, err
	}

	now := NowRFC3339()
	sentInt := 0
	if p.SentToAgent {
		sentInt = 1
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Message{}, false, err
	}
	defer tx.Rollback()

	existingRow := tx.QueryRowContext(ctx, `
		SELECT id, conversation_id, sender_kind, sender_id, sender_display_name,
		       body_markdown, tool_summary_json, event_kind, sent_to_agent,
		       source_platform, source_external_user_id, source_message_id, created_at
		FROM messages
		WHERE source_platform = ? AND source_message_id = ?`,
		p.SourcePlatform, p.SourceMessageID,
	)
	existing, err := scanMessage(existingRow)
	if err == nil {
		if existing.ConversationID != p.ConversationID {
			return Message{}, false, ErrConflict
		}
		return existing, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return Message{}, false, err
	}

	res, err := tx.ExecContext(ctx, `
		INSERT INTO messages (
			conversation_id, sender_kind, sender_id, sender_display_name,
			body_markdown, tool_summary_json, event_kind, sent_to_agent,
			source_platform, source_external_user_id, source_message_id, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		p.ConversationID, p.SenderKind, nullString(p.SenderID), p.SenderDisplayName,
		p.BodyMarkdown, nullString(p.ToolSummaryJSON), nullString(p.EventKind), sentInt,
		nullString(p.SourcePlatform), nullString(p.SourceExternalUserID), nullString(p.SourceMessageID), now,
	)
	if err != nil {
		return Message{}, false, fmt.Errorf("insert message: %w", err)
	}
	msgID, err := res.LastInsertId()
	if err != nil {
		return Message{}, false, err
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE conversations SET updated_at = ?, archived_at = NULL WHERE id = ?`,
		now, p.ConversationID,
	); err != nil {
		return Message{}, false, err
	}

	if err := tx.Commit(); err != nil {
		return Message{}, false, err
	}

	msg, err := s.GetMessage(ctx, msgID)
	return msg, true, err
}

func (s *Store) UpdateConversationModel(ctx context.Context, conversationID string, modelOverride *string, setModel bool, thinkingLevel, thinkingModel string) error {
	now := NowRFC3339()
	var sets []string
	var args []any

	if setModel {
		if modelOverride == nil || strings.TrimSpace(*modelOverride) == "" {
			sets = append(sets, "model_override = NULL")
		} else {
			sets = append(sets, "model_override = ?")
			args = append(args, strings.TrimSpace(*modelOverride))
		}
	}
	if thinkingLevel != "" {
		sets = append(sets, "thinking_level = ?")
		args = append(args, thinkingLevel)
	}
	if thinkingModel != "" {
		sets = append(sets, "thinking_model = ?")
		args = append(args, thinkingModel)
	}
	if len(sets) == 0 {
		return nil
	}
	sets = append(sets, "updated_at = ?")
	args = append(args, now, conversationID)

	res, err := s.db.ExecContext(ctx, `UPDATE conversations SET `+strings.Join(sets, ", ")+` WHERE id = ?`, args...)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func scanAPIToken(r rowScanner) (APIToken, error) {
	var t APIToken
	var memberID, platform, lastUsed, revoked sql.NullString
	err := r.Scan(
		&t.ID, &t.TokenHash, &t.Name, &t.Kind,
		&memberID, &platform, &t.CreatedAt, &lastUsed, &revoked,
	)
	if err != nil {
		return APIToken{}, err
	}
	if memberID.Valid {
		t.MemberID = &memberID.String
	}
	if platform.Valid {
		t.Platform = &platform.String
	}
	if lastUsed.Valid {
		t.LastUsedAt = &lastUsed.String
	}
	if revoked.Valid {
		t.RevokedAt = &revoked.String
	}
	return t, nil
}

func scanAPITokens(rows *sql.Rows) ([]APIToken, error) {
	var tokens []APIToken
	for rows.Next() {
		tok, err := scanAPIToken(rows)
		if err != nil {
			return nil, err
		}
		tokens = append(tokens, tok)
	}
	return tokens, rows.Err()
}
