package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	_ "modernc.org/sqlite"

	"github.com/bowmanjd/attache/internal/thinking"
)

var (
	ErrNotFound                = errors.New("not found")
	ErrConflict                = errors.New("conflict")
	ErrAttachmentNotFound      = errors.New("attachment not found")
	ErrAttachmentForbidden     = errors.New("attachment belongs to another member")
	ErrAttachmentAlreadyLinked = errors.New("attachment is already linked to a message")
)

// Store manages Attaché operational state in SQLite WAL mode.
// All timestamps are stored as RFC3339 UTC TEXT.
type Store struct {
	db *sql.DB
}

type Conversation struct {
	ID               string  `json:"id"`
	Owner            string  `json:"owner"`
	Title            string  `json:"title"`
	TitleSource      string  `json:"title_source"`
	Origin           string  `json:"origin"`
	VoiceSatelliteID *string `json:"voice_satellite_id,omitempty"`
	AgentFilePath    *string `json:"-"`
	ModelOverride    *string `json:"model_override,omitempty"`
	ThinkingLevel    string  `json:"thinking_level"`
	// ThinkingModel is the model ThinkingLevel was chosen for. Nil means any model.
	ThinkingModel      *string  `json:"-"`
	GroupReplyMode     string   `json:"group_reply_mode"`
	ArchivedAt         *string  `json:"archived_at,omitempty"`
	CreatedAt          string   `json:"created_at"`
	UpdatedAt          string   `json:"updated_at"`
	Participants       []string `json:"participants,omitempty"`
	LastMessagePreview string   `json:"last_message_preview,omitempty"`
	UnreadCount        int      `json:"unread_count"`
	LastReadMessageID  *int64   `json:"last_read_message_id,omitempty"`
	Muted              bool     `json:"muted"`
	// IsBranch is only set by ListConversations.
	IsBranch bool `json:"-"`
}

type Attachment struct {
	ID             string  `json:"id"`
	ConversationID *string `json:"conversation_id,omitempty"`
	MessageID      *int64  `json:"message_id,omitempty"`
	UploadedBy     string  `json:"uploaded_by,omitempty"`
	MimeType       string  `json:"mime_type"`
	SizeBytes      int64   `json:"size_bytes"`
	StoragePath    string  `json:"-"`
	CreatedAt      string  `json:"created_at,omitempty"`
}

type CreateAttachmentParams struct {
	ID          string
	UploadedBy  string
	MimeType    string
	SizeBytes   int64
	StoragePath string
}

type Message struct {
	ID                   int64        `json:"id"`
	ConversationID       string       `json:"conversation_id"`
	SenderKind           string       `json:"sender_kind"`
	SenderID             *string      `json:"sender_id,omitempty"`
	SenderDisplayName    string       `json:"sender_display_name"`
	BodyMarkdown         string       `json:"body_markdown"`
	ToolSummaryJSON      *string      `json:"tool_summary_json,omitempty"`
	EventKind            *string      `json:"event_kind,omitempty"`
	SentToAgent          bool         `json:"sent_to_agent"`
	SourcePlatform       *string      `json:"source_platform,omitempty"`
	SourceExternalUserID *string      `json:"source_external_user_id,omitempty"`
	SourceMessageID      *string      `json:"source_message_id,omitempty"`
	Attachments          []Attachment `json:"attachments,omitempty"`
	CreatedAt            string       `json:"created_at"`
}

type CreateConversationParams struct {
	ID               string
	Owner            string
	Title            string
	TitleSource      string
	Origin           string
	VoiceSatelliteID string
	ThinkingLevel    string
	ThinkingModel    string
	GroupReplyMode   string
	Participants     []string
	AddedBy          string
}

const (
	ScopeMember    = "member"
	ScopeHousehold = "household"
)

type ConversationListOptions struct {
	Query    string
	Archived string // "false" (default), "true", "all"
	Scope    string // "" for every Conversation, ScopeMember, or ScopeHousehold
	Limit    int
}

type CreateMessageParams struct {
	ConversationID       string
	SenderKind           string
	SenderID             string
	SenderDisplayName    string
	BodyMarkdown         string
	ToolSummaryJSON      string
	EventKind            string
	SentToAgent          bool
	SourcePlatform       string
	SourceExternalUserID string
	SourceMessageID      string
	AttachmentIDs        []string
	ExpectedUploader     string
}

type MessageListOptions struct {
	BeforeID int64
	AfterID  int64
	Limit    int
}

type MessagePage struct {
	Messages []Message
	HasMore  bool
}

func Open(dbPath string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(dbPath), 0o750); err != nil {
		return nil, fmt.Errorf("create db directory: %w", err)
	}

	dsn := fmt.Sprintf("file:%s?_pragma=journal_mode(WAL)&_pragma=foreign_keys(ON)&_pragma=busy_timeout(5000)&_pragma=secure_delete(ON)", url.PathEscape(dbPath))
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %s: %w", dbPath, err)
	}
	// SQLite WAL allows concurrent readers, but serializing writers in one connection avoids SQLITE_BUSY under -race tests.
	db.SetMaxOpenConns(1)

	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping sqlite %s: %w", dbPath, err)
	}

	if _, err := db.Exec(initialSchemaSQL); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("apply initial schema: %w", err)
	}

	now := NowRFC3339()
	if _, err := db.Exec(`INSERT OR IGNORE INTO schema_migrations(version, applied_at) VALUES (1, ?)`, now); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("record schema migration 1: %w", err)
	}

	if err := migrateThinkingLevels(context.Background(), db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("schema migration 2: %w", err)
	}

	if err := migrateSecureDelete(context.Background(), db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("schema migration 3: %w", err)
	}

	if err := migrateThinkingModel(context.Background(), db); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("schema migration 4: %w", err)
	}

	return &Store{db: db}, nil
}

// OpenReadOnly opens an existing database without creating, migrating or writing it,
// so it is safe beside a running gateway and for a user who may only read the files.
func OpenReadOnly(dbPath string) (*Store, error) {
	if _, err := os.Stat(dbPath); err != nil {
		return nil, err
	}
	params := "mode=ro&_pragma=busy_timeout(5000)"
	// With no gateway running there is no -wal file, and SQLite cannot create one
	// in a directory it may not write to. "immutable" tells it not to try.
	if _, err := os.Stat(dbPath + "-wal"); errors.Is(err, os.ErrNotExist) {
		params += "&immutable=1"
	}
	db, err := sql.Open("sqlite", fmt.Sprintf("file:%s?%s", url.PathEscape(dbPath), params))
	if err != nil {
		return nil, fmt.Errorf("open sqlite %s: %w", dbPath, err)
	}
	db.SetMaxOpenConns(1)
	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("open sqlite %s: %w", dbPath, err)
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func (s *Store) DB() *sql.DB {
	return s.db
}

func NowRFC3339() string {
	return time.Now().UTC().Format(time.RFC3339)
}

func NowRFC3339Nano() string {
	return time.Now().UTC().Format("2006-01-02T15:04:05.000000000Z")
}

func NewID(prefix string) string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(fmt.Sprintf("crypto/rand failed: %v", err))
	}
	if prefix == "" {
		return hex.EncodeToString(b[:])
	}
	return prefix + "_" + hex.EncodeToString(b[:])
}

func (s *Store) CreateConversation(ctx context.Context, p CreateConversationParams) (Conversation, error) {
	id := p.ID
	if id == "" {
		id = NewID("conv")
	}
	title := strings.TrimSpace(p.Title)
	if title == "" {
		title = "New Conversation"
	}
	titleSource := p.TitleSource
	if titleSource == "" {
		titleSource = "auto"
	}
	origin := p.Origin
	if origin == "" {
		origin = "web"
	}
	groupMode := p.GroupReplyMode
	if groupMode == "" {
		groupMode = "auto"
	}
	thinkingLevel := thinking.Normalize(p.ThinkingLevel)
	now := NowRFC3339()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Conversation{}, err
	}
	defer tx.Rollback()

	_, err = tx.ExecContext(ctx, `
		INSERT INTO conversations (
			id, owner, title, title_source, origin, voice_satellite_id,
			thinking_level, thinking_model, group_reply_mode, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, p.Owner, title, titleSource, origin, nullString(p.VoiceSatelliteID),
		thinkingLevel, nullString(p.ThinkingModel), groupMode, now, now,
	)
	if err != nil {
		return Conversation{}, fmt.Errorf("insert conversation: %w", err)
	}

	seen := make(map[string]struct{})
	participants := make([]string, 0, len(p.Participants)+1)
	if p.Owner != "" && p.Owner != "household" {
		seen[p.Owner] = struct{}{}
		participants = append(participants, p.Owner)
	}
	for _, m := range p.Participants {
		m = strings.TrimSpace(m)
		if m == "" {
			continue
		}
		if _, ok := seen[m]; ok {
			continue
		}
		seen[m] = struct{}{}
		participants = append(participants, m)
	}

	for _, memberID := range participants {
		_, err = tx.ExecContext(ctx, `
			INSERT INTO participants (conversation_id, member_id, added_by, added_at)
			VALUES (?, ?, ?, ?)`,
			id, memberID, nullString(p.AddedBy), now,
		)
		if err != nil {
			return Conversation{}, fmt.Errorf("insert participant %q: %w", memberID, err)
		}
	}

	if err := tx.Commit(); err != nil {
		return Conversation{}, err
	}

	return s.GetConversation(ctx, id)
}

func (s *Store) GetConversation(ctx context.Context, id string) (Conversation, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, owner, title, title_source, origin, voice_satellite_id,
		       agent_file_path, model_override, thinking_level, thinking_model, group_reply_mode,
		       archived_at, created_at, updated_at
		FROM conversations
		WHERE id = ?`, id)

	conv, err := scanConversation(row)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Conversation{}, ErrNotFound
		}
		return Conversation{}, err
	}

	parts, err := s.ListParticipants(ctx, id)
	if err != nil {
		return Conversation{}, err
	}
	conv.Participants = parts
	return conv, nil
}

// ListRecentConversations returns every Member's Conversations, archived ones
// included, most recently updated first. It has no access checks.
func (s *Store) ListRecentConversations(ctx context.Context, limit int) ([]Conversation, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, owner, title, title_source, origin, voice_satellite_id,
		       agent_file_path, model_override, thinking_level, thinking_model, group_reply_mode,
		       archived_at, created_at, updated_at
		FROM conversations
		ORDER BY updated_at DESC, rowid DESC
		LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("list recent conversations: %w", err)
	}
	defer rows.Close()

	convs := make([]Conversation, 0)
	for rows.Next() {
		conv, err := scanConversation(rows)
		if err != nil {
			return nil, err
		}
		convs = append(convs, conv)
	}
	return convs, rows.Err()
}

func (s *Store) ListParticipants(ctx context.Context, conversationID string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT member_id FROM participants
		WHERE conversation_id = ?
		ORDER BY added_at ASC, member_id ASC`, conversationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var members []string
	for rows.Next() {
		var m string
		if err := rows.Scan(&m); err != nil {
			return nil, err
		}
		members = append(members, m)
	}
	return members, rows.Err()
}

func (s *Store) IsParticipant(ctx context.Context, conversationID, memberID string) (bool, error) {
	var exists int
	err := s.db.QueryRowContext(ctx, `
		SELECT 1 FROM participants WHERE conversation_id = ? AND member_id = ?`,
		conversationID, memberID,
	).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func (s *Store) AddParticipants(ctx context.Context, conversationID string, memberIDs []string, addedBy string) ([]string, error) {
	now := NowRFC3339()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	var added []string
	seen := make(map[string]struct{}, len(memberIDs))
	for _, raw := range memberIDs {
		m := strings.TrimSpace(raw)
		if m == "" {
			continue
		}
		if _, dup := seen[m]; dup {
			continue
		}
		seen[m] = struct{}{}
		res, err := tx.ExecContext(ctx, `
			INSERT OR IGNORE INTO participants (conversation_id, member_id, added_by, added_at)
			VALUES (?, ?, ?, ?)`,
			conversationID, m, nullString(addedBy), now,
		)
		if err != nil {
			return nil, fmt.Errorf("add participant %q: %w", m, err)
		}
		if n, _ := res.RowsAffected(); n > 0 {
			added = append(added, m)
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return added, nil
}

func (s *Store) RemoveParticipant(ctx context.Context, conversationID, memberID string) error {
	res, err := s.db.ExecContext(ctx, `
		DELETE FROM participants WHERE conversation_id = ? AND member_id = ?`,
		conversationID, memberID,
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

func (s *Store) SetConversationGroupReplyMode(ctx context.Context, conversationID, mode string) error {
	now := NowRFC3339()
	res, err := s.db.ExecContext(ctx, `
		UPDATE conversations SET group_reply_mode = ?, updated_at = ?
		WHERE id = ?`, mode, now, conversationID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) UnreadCountForMember(ctx context.Context, conversationID, memberID string) (int, *int64, error) {
	var lastRead sql.NullInt64
	var unread int
	err := s.db.QueryRowContext(ctx, `
		SELECT p.last_read_message_id,
		       (SELECT COUNT(*) FROM messages m
		        WHERE m.conversation_id = p.conversation_id
		          AND m.id > COALESCE(p.last_read_message_id, 0)
		          AND NOT (m.sender_kind = 'member' AND COALESCE(m.sender_id, '') = p.member_id))
		FROM participants p
		WHERE p.conversation_id = ? AND p.member_id = ?`,
		conversationID, memberID,
	).Scan(&lastRead, &unread)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil, ErrNotFound
	}
	if err != nil {
		return 0, nil, err
	}
	var lastReadPtr *int64
	if lastRead.Valid {
		v := lastRead.Int64
		lastReadPtr = &v
	}
	return unread, lastReadPtr, nil
}

func (s *Store) MarkConversationRead(ctx context.Context, conversationID, memberID string, lastReadMessageID int64) (int64, int, error) {
	res, err := s.db.ExecContext(ctx, `
		UPDATE participants
		SET last_read_message_id = CASE
			WHEN last_read_message_id IS NULL OR last_read_message_id < ? THEN ?
			ELSE last_read_message_id
		END
		WHERE conversation_id = ? AND member_id = ?`,
		lastReadMessageID, lastReadMessageID, conversationID, memberID,
	)
	if err != nil {
		return 0, 0, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return 0, 0, ErrNotFound
	}
	unread, cur, err := s.UnreadCountForMember(ctx, conversationID, memberID)
	if err != nil {
		return 0, 0, err
	}
	var effective int64
	if cur != nil {
		effective = *cur
	}
	return effective, unread, nil
}

func (s *Store) LatestMessageID(ctx context.Context, conversationID string) (int64, error) {
	var maxID sql.NullInt64
	err := s.db.QueryRowContext(ctx, `
		SELECT MAX(id) FROM messages WHERE conversation_id = ?`, conversationID,
	).Scan(&maxID)
	if err != nil {
		return 0, err
	}
	if !maxID.Valid {
		return 0, nil
	}
	return maxID.Int64, nil
}

func (s *Store) ListUnsentMessages(ctx context.Context, conversationID string) ([]Message, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, conversation_id, sender_kind, sender_id, sender_display_name,
		       body_markdown, tool_summary_json, event_kind, sent_to_agent,
		       source_platform, source_external_user_id, source_message_id, created_at
		FROM messages
		WHERE conversation_id = ? AND sent_to_agent = 0
		ORDER BY id ASC`, conversationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var msgs []Message
	for rows.Next() {
		msg, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		msgs = append(msgs, msg)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(msgs) > 0 {
		ids := make([]int64, len(msgs))
		for i, m := range msgs {
			ids[i] = m.ID
		}
		attMap, err := s.listAttachmentsByMessageIDs(ctx, ids)
		if err != nil {
			return nil, err
		}
		for i := range msgs {
			msgs[i].Attachments = attMap[msgs[i].ID]
		}
	}
	return msgs, nil
}

func (s *Store) MarkMessagesSentToAgent(ctx context.Context, conversationID string, messageIDs []int64) error {
	if len(messageIDs) == 0 {
		return nil
	}
	placeholders := make([]string, len(messageIDs))
	args := make([]any, 0, len(messageIDs)+1)
	args = append(args, conversationID)
	for i, id := range messageIDs {
		placeholders[i] = "?"
		args = append(args, id)
	}
	query := `UPDATE messages SET sent_to_agent = 1 WHERE conversation_id = ? AND id IN (` + strings.Join(placeholders, ",") + `)`
	_, err := s.db.ExecContext(ctx, query, args...)
	return err
}

func (s *Store) ListMemberSentMessages(ctx context.Context, conversationID, memberID string, limit int) ([]string, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT body_markdown FROM messages
		WHERE conversation_id = ? AND sender_kind = 'member' AND sender_id = ?
		ORDER BY id DESC
		LIMIT ?`, conversationID, memberID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var body string
		if err := rows.Scan(&body); err != nil {
			return nil, err
		}
		out = append(out, body)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Reverse to chronological order (oldest first, newest last).
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out, nil
}

// ListConversations returns the most recently updated Conversations first. One that
// the Member branched from is listed as if it was updated when the branch was created,
// so that it appears directly below the new branch.
func (s *Store) ListConversations(ctx context.Context, memberID string, opts ConversationListOptions) ([]Conversation, error) {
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

	where = append(where, "p.member_id = ?")
	args = append(args, memberID)

	switch opts.Scope {
	case ScopeMember:
		where = append(where, "c.owner <> 'household'")
	case ScopeHousehold:
		where = append(where, "c.owner = 'household'")
	}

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
		if ftsQuery == "" {
			return []Conversation{}, nil
		}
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
		SELECT c.id, c.owner, c.title, c.title_source, c.origin, c.voice_satellite_id,
		       c.agent_file_path, c.model_override, c.thinking_level, c.thinking_model, c.group_reply_mode,
		       c.archived_at, c.created_at, c.updated_at,
		       COALESCE((SELECT m.body_markdown FROM messages m WHERE m.conversation_id = c.id ORDER BY m.id DESC LIMIT 1), ''),
		       p.last_read_message_id,
		       p.muted,
		       (SELECT COUNT(*) FROM messages m
		        WHERE m.conversation_id = c.id
		          AND m.id > COALESCE(p.last_read_message_id, 0)
		          AND NOT (m.sender_kind = 'member' AND COALESCE(m.sender_id, '') = p.member_id)),
		       EXISTS (SELECT 1 FROM conversation_branches b WHERE b.conversation_id = c.id)
		FROM conversations c
		JOIN participants p ON p.conversation_id = c.id
		WHERE ` + strings.Join(where, " AND ") + `
		ORDER BY MAX(c.updated_at, COALESCE((
		         SELECT MAX(bc.created_at)
		         FROM conversation_branches b
		         JOIN conversations bc ON bc.id = b.conversation_id
		         WHERE b.source_id = c.id AND bc.owner = p.member_id
		     ), '')) DESC, c.rowid DESC
		LIMIT ?`
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list conversations: %w", err)
	}
	defer rows.Close()

	var convs []Conversation
	for rows.Next() {
		var preview string
		var lastRead sql.NullInt64
		var mutedInt int
		var unread int
		conv, err := scanConversationWithUnread(rows, &preview, &lastRead, &mutedInt, &unread)
		if err != nil {
			return nil, err
		}
		if preview != "" {
			conv.LastMessagePreview = truncatePreview(preview, 120)
		}
		conv.UnreadCount = unread
		conv.Muted = mutedInt != 0
		if lastRead.Valid {
			v := lastRead.Int64
			conv.LastReadMessageID = &v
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

// CountUnreadConversations counts the active Conversations in scope with messages memberID has not read.
func (s *Store) CountUnreadConversations(ctx context.Context, memberID, scope string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM conversations c
		JOIN participants p ON p.conversation_id = c.id
		WHERE p.member_id = ? AND c.archived_at IS NULL AND (c.owner = 'household') = ?
		  AND EXISTS (
			SELECT 1 FROM messages m
			WHERE m.conversation_id = c.id
			  AND m.id > COALESCE(p.last_read_message_id, 0)
			  AND NOT (m.sender_kind = 'member' AND COALESCE(m.sender_id, '') = p.member_id))`,
		memberID, scope == ScopeHousehold).Scan(&n)
	return n, err
}

func (s *Store) UpdateConversationTitle(ctx context.Context, conversationID, title, titleSource string) error {
	now := NowRFC3339()
	res, err := s.db.ExecContext(ctx, `
		UPDATE conversations SET title = ?, title_source = ?, updated_at = ?
		WHERE id = ?`, title, titleSource, now, conversationID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// UpdateConversationAutoTitle updates title only when title_source is still 'auto',
// ensuring a background title call never overwrites a manual rename.
func (s *Store) UpdateConversationAutoTitle(ctx context.Context, conversationID, title string) (bool, error) {
	now := NowRFC3339()
	res, err := s.db.ExecContext(ctx, `
		UPDATE conversations SET title = ?, updated_at = ?
		WHERE id = ? AND title_source = 'auto'`, title, now, conversationID)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

func (s *Store) SetConversationAgentFilePath(ctx context.Context, conversationID, filePath string) error {
	now := NowRFC3339()
	_, err := s.db.ExecContext(ctx, `
		UPDATE conversations SET agent_file_path = ?, updated_at = ?
		WHERE id = ?`, nullString(filePath), now, conversationID)
	return err
}

func (s *Store) SetConversationArchived(ctx context.Context, conversationID string, archived bool) error {
	now := NowRFC3339()
	var archivedAt any
	if archived {
		archivedAt = now
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE conversations SET archived_at = ?, updated_at = ?
		WHERE id = ?`, archivedAt, now, conversationID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) CreateAttachment(ctx context.Context, p CreateAttachmentParams) (Attachment, error) {
	id := p.ID
	if id == "" {
		id = NewID("att")
	}
	now := NowRFC3339Nano()
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO attachments (
			id, uploaded_by, mime_type, size_bytes, storage_path, created_at
		) VALUES (?, ?, ?, ?, ?, ?)`,
		id, p.UploadedBy, p.MimeType, p.SizeBytes, p.StoragePath, now,
	)
	if err != nil {
		return Attachment{}, fmt.Errorf("insert attachment: %w", err)
	}
	return s.GetAttachment(ctx, id)
}

func (s *Store) GetAttachment(ctx context.Context, id string) (Attachment, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, conversation_id, message_id, uploaded_by, mime_type, size_bytes, storage_path, created_at
		FROM attachments
		WHERE id = ?`, id)
	att, err := scanAttachment(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Attachment{}, ErrNotFound
	}
	return att, err
}

func scanAttachment(r rowScanner) (Attachment, error) {
	var a Attachment
	var convID sql.NullString
	var msgID sql.NullInt64
	err := r.Scan(
		&a.ID, &convID, &msgID, &a.UploadedBy, &a.MimeType, &a.SizeBytes, &a.StoragePath, &a.CreatedAt,
	)
	if err != nil {
		return Attachment{}, err
	}
	if convID.Valid {
		a.ConversationID = &convID.String
	}
	if msgID.Valid {
		a.MessageID = &msgID.Int64
	}
	return a, nil
}

// DeleteOrphanAttachments atomically deletes unattached attachment rows older
// than olderThan and returns them so the caller can remove their on-disk files.
func (s *Store) DeleteOrphanAttachments(ctx context.Context, olderThan time.Time) ([]Attachment, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	rows, err := tx.QueryContext(ctx, `
		SELECT id, conversation_id, message_id, uploaded_by, mime_type, size_bytes, storage_path, created_at
		FROM attachments
		WHERE message_id IS NULL`)
	if err != nil {
		return nil, err
	}

	var candidates []Attachment
	for rows.Next() {
		att, err := scanAttachment(rows)
		if err != nil {
			_ = rows.Close()
			return nil, err
		}
		createdAt, err := time.Parse(time.RFC3339Nano, att.CreatedAt)
		if err != nil {
			continue
		}
		if createdAt.Before(olderThan.UTC()) {
			candidates = append(candidates, att)
		}
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	var deleted []Attachment
	for _, att := range candidates {
		res, err := tx.ExecContext(ctx, `DELETE FROM attachments WHERE id = ? AND message_id IS NULL`, att.ID)
		if err != nil {
			return nil, err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			deleted = append(deleted, att)
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return deleted, nil
}

func (s *Store) ListConversationAttachmentPaths(ctx context.Context, conversationID string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT storage_path FROM attachments
		WHERE conversation_id = ?
		   OR message_id IN (SELECT id FROM messages WHERE conversation_id = ?)`,
		conversationID, conversationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var paths []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		if strings.TrimSpace(p) != "" {
			paths = append(paths, p)
		}
	}
	return paths, rows.Err()
}

func (s *Store) DeleteConversation(ctx context.Context, conversationID string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	// Delete messages explicitly before conversations so external-content FTS5
	// AFTER DELETE triggers fire even without PRAGMA recursive_triggers.
	if _, err := tx.ExecContext(ctx, `DELETE FROM messages WHERE conversation_id = ?`, conversationID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM gateway_state WHERE key = ?`, voiceWebNoticeKey(conversationID)); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM conversations WHERE id = ?`, conversationID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return tx.Commit()
}

func (s *Store) CreateMessage(ctx context.Context, p CreateMessageParams) (Message, error) {
	now := NowRFC3339()
	sentInt := 0
	if p.SentToAgent {
		sentInt = 1
	}

	attIDs := dedupeStrings(p.AttachmentIDs)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Message{}, err
	}
	defer tx.Rollback()

	for _, attID := range attIDs {
		var uploadedBy string
		var msgID sql.NullInt64
		err := tx.QueryRowContext(ctx, `
			SELECT uploaded_by, message_id FROM attachments WHERE id = ?`, attID).Scan(&uploadedBy, &msgID)
		if errors.Is(err, sql.ErrNoRows) {
			return Message{}, fmt.Errorf("%w: %s", ErrAttachmentNotFound, attID)
		}
		if err != nil {
			return Message{}, fmt.Errorf("check attachment %s: %w", attID, err)
		}
		if p.ExpectedUploader != "" && uploadedBy != p.ExpectedUploader {
			return Message{}, fmt.Errorf("%w: %s", ErrAttachmentForbidden, attID)
		}
		if msgID.Valid {
			return Message{}, fmt.Errorf("%w: %s", ErrAttachmentAlreadyLinked, attID)
		}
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
		return Message{}, fmt.Errorf("insert message: %w", err)
	}
	msgID, err := res.LastInsertId()
	if err != nil {
		return Message{}, err
	}

	for _, attID := range attIDs {
		upd, err := tx.ExecContext(ctx, `
			UPDATE attachments
			SET conversation_id = ?, message_id = ?
			WHERE id = ? AND message_id IS NULL`,
			p.ConversationID, msgID, attID,
		)
		if err != nil {
			return Message{}, fmt.Errorf("link attachment %s: %w", attID, err)
		}
		n, _ := upd.RowsAffected()
		if n != 1 {
			return Message{}, fmt.Errorf("%w: %s", ErrAttachmentAlreadyLinked, attID)
		}
	}

	// Any new message updates updated_at and automatically unarchives the Conversation.
	if _, err := tx.ExecContext(ctx, `
		UPDATE conversations SET updated_at = ?, archived_at = NULL WHERE id = ?`,
		now, p.ConversationID,
	); err != nil {
		return Message{}, err
	}

	// Sending a message advances that sender's own read cursor to at least the new message.
	if p.SenderKind == "member" && p.SenderID != "" {
		if _, err := tx.ExecContext(ctx, `
			UPDATE participants
			SET last_read_message_id = CASE
				WHEN last_read_message_id IS NULL OR last_read_message_id < ? THEN ?
				ELSE last_read_message_id
			END
			WHERE conversation_id = ? AND member_id = ?`,
			msgID, msgID, p.ConversationID, p.SenderID,
		); err != nil {
			return Message{}, err
		}
	}

	if err := tx.Commit(); err != nil {
		return Message{}, err
	}

	return s.GetMessage(ctx, msgID)
}

func (s *Store) GetMessage(ctx context.Context, id int64) (Message, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, conversation_id, sender_kind, sender_id, sender_display_name,
		       body_markdown, tool_summary_json, event_kind, sent_to_agent,
		       source_platform, source_external_user_id, source_message_id, created_at
		FROM messages WHERE id = ?`, id)
	msg, err := scanMessage(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Message{}, ErrNotFound
	}
	if err != nil {
		return Message{}, err
	}
	atts, err := s.listAttachmentsByMessageIDs(ctx, []int64{msg.ID})
	if err != nil {
		return Message{}, err
	}
	msg.Attachments = atts[msg.ID]
	return msg, nil
}

func (s *Store) ListMessages(ctx context.Context, conversationID string, opts MessageListOptions) ([]Message, error) {
	page, err := s.ListMessagesPage(ctx, conversationID, opts)
	if err != nil {
		return nil, err
	}
	return page.Messages, nil
}

func (s *Store) ListMessagesPage(ctx context.Context, conversationID string, opts MessageListOptions) (MessagePage, error) {
	limit := opts.Limit
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	fetchLimit := limit + 1

	var rows *sql.Rows
	var err error
	var descending bool

	switch {
	case opts.AfterID > 0 && opts.BeforeID > 0:
		rows, err = s.db.QueryContext(ctx, `
			SELECT id, conversation_id, sender_kind, sender_id, sender_display_name,
			       body_markdown, tool_summary_json, event_kind, sent_to_agent,
			       source_platform, source_external_user_id, source_message_id, created_at
			FROM messages
			WHERE conversation_id = ? AND id > ? AND id < ?
			ORDER BY id ASC
			LIMIT ?`, conversationID, opts.AfterID, opts.BeforeID, fetchLimit)
	case opts.AfterID > 0:
		rows, err = s.db.QueryContext(ctx, `
			SELECT id, conversation_id, sender_kind, sender_id, sender_display_name,
			       body_markdown, tool_summary_json, event_kind, sent_to_agent,
			       source_platform, source_external_user_id, source_message_id, created_at
			FROM messages
			WHERE conversation_id = ? AND id > ?
			ORDER BY id ASC
			LIMIT ?`, conversationID, opts.AfterID, fetchLimit)
	case opts.BeforeID > 0:
		descending = true
		rows, err = s.db.QueryContext(ctx, `
			SELECT id, conversation_id, sender_kind, sender_id, sender_display_name,
			       body_markdown, tool_summary_json, event_kind, sent_to_agent,
			       source_platform, source_external_user_id, source_message_id, created_at
			FROM messages
			WHERE conversation_id = ? AND id < ?
			ORDER BY id DESC
			LIMIT ?`, conversationID, opts.BeforeID, fetchLimit)
	default:
		descending = true
		rows, err = s.db.QueryContext(ctx, `
			SELECT id, conversation_id, sender_kind, sender_id, sender_display_name,
			       body_markdown, tool_summary_json, event_kind, sent_to_agent,
			       source_platform, source_external_user_id, source_message_id, created_at
			FROM messages
			WHERE conversation_id = ?
			ORDER BY id DESC
			LIMIT ?`, conversationID, fetchLimit)
	}
	if err != nil {
		return MessagePage{}, err
	}
	defer rows.Close()

	var msgs []Message
	for rows.Next() {
		msg, err := scanMessage(rows)
		if err != nil {
			return MessagePage{}, err
		}
		msgs = append(msgs, msg)
	}
	if err := rows.Err(); err != nil {
		return MessagePage{}, err
	}

	hasMore := false
	if len(msgs) > limit {
		hasMore = true
		msgs = msgs[:limit]
	}
	if descending {
		for i, j := 0, len(msgs)-1; i < j; i, j = i+1, j-1 {
			msgs[i], msgs[j] = msgs[j], msgs[i]
		}
	}
	if err := s.populateMessageAttachments(ctx, msgs); err != nil {
		return MessagePage{}, err
	}
	return MessagePage{
		Messages: msgs,
		HasMore:  hasMore,
	}, nil
}

func (s *Store) ListAllMessages(ctx context.Context, conversationID string) ([]Message, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, conversation_id, sender_kind, sender_id, sender_display_name,
		       body_markdown, tool_summary_json, event_kind, sent_to_agent,
		       source_platform, source_external_user_id, source_message_id, created_at
		FROM messages
		WHERE conversation_id = ?
		ORDER BY id ASC`, conversationID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var msgs []Message
	for rows.Next() {
		msg, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		msgs = append(msgs, msg)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := s.populateMessageAttachments(ctx, msgs); err != nil {
		return nil, err
	}
	return msgs, nil
}

func (s *Store) populateMessageAttachments(ctx context.Context, msgs []Message) error {
	if len(msgs) == 0 {
		return nil
	}
	ids := make([]int64, len(msgs))
	for i, m := range msgs {
		ids[i] = m.ID
	}
	byMsg, err := s.listAttachmentsByMessageIDs(ctx, ids)
	if err != nil {
		return err
	}
	for i := range msgs {
		if atts := byMsg[msgs[i].ID]; len(atts) > 0 {
			msgs[i].Attachments = atts
		}
	}
	return nil
}

func (s *Store) listAttachmentsByMessageIDs(ctx context.Context, msgIDs []int64) (map[int64][]Attachment, error) {
	result := make(map[int64][]Attachment)
	if len(msgIDs) == 0 {
		return result, nil
	}
	placeholders := make([]string, len(msgIDs))
	args := make([]any, len(msgIDs))
	for i, id := range msgIDs {
		placeholders[i] = "?"
		args[i] = id
	}
	query := `
		SELECT id, conversation_id, message_id, uploaded_by, mime_type, size_bytes, storage_path, created_at
		FROM attachments
		WHERE message_id IN (` + strings.Join(placeholders, ",") + `)
		ORDER BY created_at ASC, id ASC`
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	for rows.Next() {
		att, err := scanAttachment(rows)
		if err != nil {
			return nil, err
		}
		if att.MessageID != nil {
			result[*att.MessageID] = append(result[*att.MessageID], att)
		}
	}
	return result, rows.Err()
}

func dedupeStrings(in []string) []string {
	if len(in) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, s := range in {
		trimmed := strings.TrimSpace(s)
		if trimmed == "" {
			continue
		}
		if _, ok := seen[trimmed]; ok {
			continue
		}
		seen[trimmed] = struct{}{}
		out = append(out, trimmed)
	}
	return out
}

func (s *Store) CountMessages(ctx context.Context, conversationID string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE conversation_id = ?`, conversationID).Scan(&n)
	return n, err
}

// CountDistinctSenders counts the identified people who have written in a Conversation.
// Anonymous household speech has no sender ID and is not counted.
func (s *Store) CountDistinctSenders(ctx context.Context, conversationID string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM (
			SELECT DISTINCT sender_kind, sender_id,
			       CASE WHEN sender_kind = 'outside' THEN source_platform END,
			       CASE WHEN sender_kind = 'outside' THEN source_external_user_id END
			FROM messages
			WHERE conversation_id = ?
			  AND (sender_kind = 'outside' OR (sender_kind = 'member' AND COALESCE(sender_id, '') <> ''))
		)`, conversationID).Scan(&n)
	return n, err
}

func (s *Store) CountAssistantMessages(ctx context.Context, conversationID string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM messages
		WHERE conversation_id = ? AND sender_kind = 'agent'`, conversationID).Scan(&n)
	return n, err
}

func (s *Store) AssistantTurnIndex(ctx context.Context, conversationID string, messageID int64) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) FROM messages
		WHERE conversation_id = ? AND sender_kind = 'agent' AND id <= ?
		  AND COALESCE(source_platform, '') <> 'reminder'`, conversationID, messageID).Scan(&n)
	return n, err
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanConversation(r rowScanner) (Conversation, error) {
	var c Conversation
	var voiceSat, agentFile, modelOverride, thinkingModel, archivedAt sql.NullString
	err := r.Scan(
		&c.ID, &c.Owner, &c.Title, &c.TitleSource, &c.Origin,
		&voiceSat, &agentFile, &modelOverride, &c.ThinkingLevel, &thinkingModel,
		&c.GroupReplyMode, &archivedAt, &c.CreatedAt, &c.UpdatedAt,
	)
	if err != nil {
		return Conversation{}, err
	}
	if voiceSat.Valid {
		c.VoiceSatelliteID = &voiceSat.String
	}
	if agentFile.Valid {
		c.AgentFilePath = &agentFile.String
	}
	if modelOverride.Valid {
		c.ModelOverride = &modelOverride.String
	}
	if thinkingModel.Valid {
		c.ThinkingModel = &thinkingModel.String
	}
	if archivedAt.Valid {
		c.ArchivedAt = &archivedAt.String
	}
	return c, nil
}

func scanMessage(r rowScanner) (Message, error) {
	var m Message
	var senderID, toolSummary, eventKind, srcPlat, srcExtUser, srcMsg sql.NullString
	var sentInt int
	err := r.Scan(
		&m.ID, &m.ConversationID, &m.SenderKind, &senderID, &m.SenderDisplayName,
		&m.BodyMarkdown, &toolSummary, &eventKind, &sentInt,
		&srcPlat, &srcExtUser, &srcMsg, &m.CreatedAt,
	)
	if err != nil {
		return Message{}, err
	}
	m.SentToAgent = sentInt != 0
	if senderID.Valid {
		m.SenderID = &senderID.String
	}
	if toolSummary.Valid {
		m.ToolSummaryJSON = &toolSummary.String
	}
	if eventKind.Valid {
		m.EventKind = &eventKind.String
	}
	if srcPlat.Valid {
		m.SourcePlatform = &srcPlat.String
	}
	if srcExtUser.Valid {
		m.SourceExternalUserID = &srcExtUser.String
	}
	if srcMsg.Valid {
		m.SourceMessageID = &srcMsg.String
	}
	return m, nil
}

func scanConversationWithPreview(r rowScanner, preview *string) (Conversation, error) {
	var c Conversation
	var voiceSat, agentFile, modelOverride, thinkingModel, archivedAt sql.NullString
	err := r.Scan(
		&c.ID, &c.Owner, &c.Title, &c.TitleSource, &c.Origin,
		&voiceSat, &agentFile, &modelOverride, &c.ThinkingLevel, &thinkingModel,
		&c.GroupReplyMode, &archivedAt, &c.CreatedAt, &c.UpdatedAt, preview,
	)
	if err != nil {
		return Conversation{}, err
	}
	if voiceSat.Valid {
		c.VoiceSatelliteID = &voiceSat.String
	}
	if agentFile.Valid {
		c.AgentFilePath = &agentFile.String
	}
	if modelOverride.Valid {
		c.ModelOverride = &modelOverride.String
	}
	if thinkingModel.Valid {
		c.ThinkingModel = &thinkingModel.String
	}
	if archivedAt.Valid {
		c.ArchivedAt = &archivedAt.String
	}
	return c, nil
}

func scanConversationWithUnread(r rowScanner, preview *string, lastRead *sql.NullInt64, mutedInt *int, unread *int) (Conversation, error) {
	var c Conversation
	var voiceSat, agentFile, modelOverride, thinkingModel, archivedAt sql.NullString
	err := r.Scan(
		&c.ID, &c.Owner, &c.Title, &c.TitleSource, &c.Origin,
		&voiceSat, &agentFile, &modelOverride, &c.ThinkingLevel, &thinkingModel,
		&c.GroupReplyMode, &archivedAt, &c.CreatedAt, &c.UpdatedAt, preview, lastRead, mutedInt, unread, &c.IsBranch,
	)
	if err != nil {
		return Conversation{}, err
	}
	if voiceSat.Valid {
		c.VoiceSatelliteID = &voiceSat.String
	}
	if agentFile.Valid {
		c.AgentFilePath = &agentFile.String
	}
	if modelOverride.Valid {
		c.ModelOverride = &modelOverride.String
	}
	if thinkingModel.Valid {
		c.ThinkingModel = &thinkingModel.String
	}
	if archivedAt.Valid {
		c.ArchivedAt = &archivedAt.String
	}
	return c, nil
}

func truncatePreview(s string, maxRunes int) string {
	collapsed := strings.Join(strings.Fields(s), " ")
	runes := []rune(collapsed)
	if len(runes) <= maxRunes {
		return collapsed
	}
	return strings.TrimSpace(string(runes[:maxRunes-1])) + "…"
}

func nullString(s string) sql.NullString {
	if s == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: s, Valid: true}
}

// sanitizeFTSQuery extracts alphanumeric tokens and emits prefix-matching FTS5
// terms so punctuation or boolean keywords never trigger FTS5 syntax errors.
func sanitizeFTSQuery(raw string) string {
	tokens := strings.FieldsFunc(raw, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	if len(tokens) == 0 {
		return ""
	}
	parts := make([]string, 0, len(tokens))
	for _, tok := range tokens {
		parts = append(parts, `"`+tok+`"*`)
	}
	return strings.Join(parts, " ")
}
