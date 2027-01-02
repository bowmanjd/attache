package store

import (
	"context"
	"fmt"
)

// ModelMenuPreference is how one Member changed one model's entry in the model menu.
// A zero field keeps the configured default.
type ModelMenuPreference struct {
	Label    string
	Shown    *bool
	Position *int
}

// GetModelMenu returns a Member's changes to the model menu by model alias.
func (s *Store) GetModelMenu(ctx context.Context, memberID string) (map[string]ModelMenuPreference, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT model, label, shown, position FROM model_menu_preferences WHERE member_id = ?`, memberID)
	if err != nil {
		return nil, fmt.Errorf("get model menu: %w", err)
	}
	defer rows.Close()
	out := map[string]ModelMenuPreference{}
	for rows.Next() {
		var model string
		var p ModelMenuPreference
		if err := rows.Scan(&model, &p.Label, &p.Shown, &p.Position); err != nil {
			return nil, err
		}
		out[model] = p
	}
	return out, rows.Err()
}

// SetModelMenu saves a Member's changes for the given models. A zero preference removes the change.
func (s *Store) SetModelMenu(ctx context.Context, memberID string, prefs map[string]ModelMenuPreference) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for model, p := range prefs {
		if p == (ModelMenuPreference{}) {
			_, err = tx.ExecContext(ctx, `DELETE FROM model_menu_preferences WHERE member_id = ? AND model = ?`, memberID, model)
		} else {
			_, err = tx.ExecContext(ctx, `
				INSERT INTO model_menu_preferences (member_id, model, label, shown, position, updated_at) VALUES (?, ?, ?, ?, ?, ?)
				ON CONFLICT(member_id, model) DO UPDATE SET
					label = excluded.label, shown = excluded.shown, position = excluded.position, updated_at = excluded.updated_at`,
				memberID, model, p.Label, p.Shown, p.Position, NowRFC3339())
		}
		if err != nil {
			return fmt.Errorf("save model menu: %w", err)
		}
	}
	return tx.Commit()
}

// RenameModel replaces a model alias wherever the database refers to it.
// Preferences already saved under the new alias are kept.
func (s *Store) RenameModel(ctx context.Context, from, to string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range []string{
		`UPDATE conversations SET model_override = ?2 WHERE model_override = ?1`,
		`UPDATE conversations SET thinking_model = ?2 WHERE thinking_model = ?1`,
		`UPDATE OR IGNORE thinking_preferences SET model = ?2 WHERE model = ?1`,
		`UPDATE OR IGNORE model_menu_preferences SET model = ?2 WHERE model = ?1`,
	} {
		if _, err := tx.ExecContext(ctx, q, from, to); err != nil {
			return fmt.Errorf("rename model %s to %s: %w", from, to, err)
		}
	}
	for _, q := range []string{
		`DELETE FROM thinking_preferences WHERE model = ?`,
		`DELETE FROM model_menu_preferences WHERE model = ?`,
	} {
		if _, err := tx.ExecContext(ctx, q, from); err != nil {
			return fmt.Errorf("rename model %s to %s: %w", from, to, err)
		}
	}
	return tx.Commit()
}
