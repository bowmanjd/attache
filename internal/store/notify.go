package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// NotificationSettings is how one Member, or the household, gets messages from scripts.
type NotificationSettings struct {
	MemberID string
	// Channels is empty until the Member chooses.
	Channels       []string
	SatelliteID    string
	ConversationID string
}

func (s *Store) GetNotificationSettings(ctx context.Context, memberID string) (NotificationSettings, error) {
	out := NotificationSettings{MemberID: memberID}
	var channels string
	var conversationID sql.NullString
	err := s.db.QueryRowContext(ctx, `
		SELECT channels, satellite_id, conversation_id FROM notification_settings WHERE member_id = ?`, memberID,
	).Scan(&channels, &out.SatelliteID, &conversationID)
	if errors.Is(err, sql.ErrNoRows) {
		return out, nil
	}
	if err != nil {
		return out, fmt.Errorf("get notification settings: %w", err)
	}
	if channels != "" {
		out.Channels = strings.Split(channels, ",")
	}
	out.ConversationID = conversationID.String
	return out, nil
}

func (s *Store) SetNotificationChannels(ctx context.Context, memberID string, channels []string, satelliteID string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO notification_settings (member_id, channels, satellite_id, updated_at) VALUES (?, ?, ?, ?)
		ON CONFLICT(member_id) DO UPDATE SET
			channels = excluded.channels, satellite_id = excluded.satellite_id, updated_at = excluded.updated_at`,
		memberID, strings.Join(channels, ","), satelliteID, NowRFC3339())
	if err != nil {
		return fmt.Errorf("save notification settings: %w", err)
	}
	return nil
}

func (s *Store) SetNotificationConversation(ctx context.Context, memberID, conversationID string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO notification_settings (member_id, conversation_id, updated_at) VALUES (?, ?, ?)
		ON CONFLICT(member_id) DO UPDATE SET
			conversation_id = excluded.conversation_id, updated_at = excluded.updated_at`,
		memberID, conversationID, NowRFC3339())
	if err != nil {
		return fmt.Errorf("save reminders conversation: %w", err)
	}
	return nil
}

// ListVoiceSatellites returns every satellite that a voice Conversation came from.
func (s *Store) ListVoiceSatellites(ctx context.Context) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT DISTINCT voice_satellite_id FROM conversations
		WHERE voice_satellite_id LIKE 'assist_satellite.%' ORDER BY voice_satellite_id`)
	if err != nil {
		return nil, fmt.Errorf("list satellites: %w", err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}
