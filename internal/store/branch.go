package store

import (
	"context"
	"fmt"
)

type BranchParams struct {
	Owner         string
	Title         string
	TitleSource   string
	ThinkingLevel string
	ModelOverride *string
	AgentFilePath string
	// Messages are copied with their times. Their Attachments must already have the
	// IDs and storage paths of the copies.
	Messages []Message
}

// CreateBranch creates a Conversation that begins with copies of existing Messages.
func (s *Store) CreateBranch(ctx context.Context, p BranchParams) (Conversation, error) {
	id, now := NewID("conv"), NowRFC3339()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Conversation{}, err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO conversations (
			id, owner, title, title_source, origin, agent_file_path, model_override,
			thinking_level, group_reply_mode, created_at, updated_at
		) VALUES (?, ?, ?, ?, 'web', ?, ?, ?, 'auto', ?, ?)`,
		id, p.Owner, p.Title, p.TitleSource, nullString(p.AgentFilePath), p.ModelOverride,
		p.ThinkingLevel, now, now,
	); err != nil {
		return Conversation{}, fmt.Errorf("insert conversation: %w", err)
	}

	var lastID int64
	for _, m := range p.Messages {
		res, err := tx.ExecContext(ctx, `
			INSERT INTO messages (
				conversation_id, sender_kind, sender_id, sender_display_name,
				body_markdown, tool_summary_json, event_kind, sent_to_agent,
				source_platform, source_external_user_id, source_message_id, created_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			id, m.SenderKind, m.SenderID, m.SenderDisplayName,
			m.BodyMarkdown, m.ToolSummaryJSON, m.EventKind, m.SentToAgent,
			m.SourcePlatform, m.SourceExternalUserID, m.SourceMessageID, m.CreatedAt,
		)
		if err != nil {
			return Conversation{}, fmt.Errorf("copy message: %w", err)
		}
		if lastID, err = res.LastInsertId(); err != nil {
			return Conversation{}, err
		}
		for _, a := range m.Attachments {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO attachments (
					id, conversation_id, message_id, uploaded_by, mime_type, size_bytes, storage_path, created_at
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
				a.ID, id, lastID, a.UploadedBy, a.MimeType, a.SizeBytes, a.StoragePath, a.CreatedAt,
			); err != nil {
				return Conversation{}, fmt.Errorf("copy attachment: %w", err)
			}
		}
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO participants (conversation_id, member_id, added_by, added_at, last_read_message_id)
		VALUES (?, ?, ?, ?, ?)`, id, p.Owner, p.Owner, now, lastID); err != nil {
		return Conversation{}, fmt.Errorf("insert participant: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return Conversation{}, err
	}
	return s.GetConversation(ctx, id)
}
