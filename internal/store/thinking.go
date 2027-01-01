package store

import (
	"context"
	"fmt"
)

// ThinkingPreference is how one Member wants one model to think in new Conversations.
type ThinkingPreference struct {
	LastUsed string
	// Default is the level chosen on the settings page. Empty means follow LastUsed.
	Default string
}

// GetThinkingPreferences returns a Member's preferences by model alias.
func (s *Store) GetThinkingPreferences(ctx context.Context, memberID string) (map[string]ThinkingPreference, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT model, last_used, default_level FROM thinking_preferences WHERE member_id = ?`, memberID)
	if err != nil {
		return nil, fmt.Errorf("get thinking preferences: %w", err)
	}
	defer rows.Close()
	out := map[string]ThinkingPreference{}
	for rows.Next() {
		var model string
		var p ThinkingPreference
		if err := rows.Scan(&model, &p.LastUsed, &p.Default); err != nil {
			return nil, err
		}
		out[model] = p
	}
	return out, rows.Err()
}

func (s *Store) SetLastThinkingLevel(ctx context.Context, memberID, model, level string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO thinking_preferences (member_id, model, last_used, updated_at) VALUES (?, ?, ?, ?)
		ON CONFLICT(member_id, model) DO UPDATE SET last_used = excluded.last_used, updated_at = excluded.updated_at`,
		memberID, model, level, NowRFC3339())
	if err != nil {
		return fmt.Errorf("save last thinking level: %w", err)
	}
	return nil
}

// SetThinkingDefaults saves the settings page's level for each model. An empty level means last used.
func (s *Store) SetThinkingDefaults(ctx context.Context, memberID string, levels map[string]string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for model, level := range levels {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO thinking_preferences (member_id, model, default_level, updated_at) VALUES (?, ?, ?, ?)
			ON CONFLICT(member_id, model) DO UPDATE SET default_level = excluded.default_level, updated_at = excluded.updated_at`,
			memberID, model, level, NowRFC3339()); err != nil {
			return fmt.Errorf("save default thinking level: %w", err)
		}
	}
	return tx.Commit()
}
