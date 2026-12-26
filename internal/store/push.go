package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

type PushSubscription struct {
	ID        string `json:"id"`
	MemberID  string `json:"-"`
	Label     string `json:"label"`
	Endpoint  string `json:"endpoint"`
	P256DH    string `json:"-"`
	Auth      string `json:"-"`
	CreatedAt string `json:"created_at"`
}

type UpsertPushSubscriptionParams struct {
	ID       string
	MemberID string
	Label    string
	Endpoint string
	P256DH   string
	Auth     string
}

func (s *Store) GetGatewayState(ctx context.Context, key string) (string, bool, error) {
	var val string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM gateway_state WHERE key = ?`, key).Scan(&val)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return val, true, nil
}

func (s *Store) SetGatewayState(ctx context.Context, key, value string) error {
	now := NowRFC3339()
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO gateway_state (key, value, updated_at)
		VALUES (?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
		key, value, now,
	)
	return err
}

func (s *Store) UpsertPushSubscription(ctx context.Context, p UpsertPushSubscriptionParams) (PushSubscription, error) {
	endpoint := strings.TrimSpace(p.Endpoint)
	label := strings.TrimSpace(p.Label)
	if label == "" {
		label = "Browser"
	}
	now := NowRFC3339()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return PushSubscription{}, err
	}
	defer tx.Rollback()

	var existingID, existingMember string
	err = tx.QueryRowContext(ctx, `
		SELECT id, member_id FROM push_subscriptions WHERE endpoint = ?`, endpoint,
	).Scan(&existingID, &existingMember)

	var subID string
	switch {
	case err == nil && existingMember == p.MemberID:
		subID = existingID
		_, err = tx.ExecContext(ctx, `
			UPDATE push_subscriptions
			SET label = ?, p256dh = ?, auth = ?
			WHERE id = ?`,
			label, p.P256DH, p.Auth, subID,
		)
		if err != nil {
			return PushSubscription{}, fmt.Errorf("update push_subscription: %w", err)
		}
	case err == nil && existingMember != p.MemberID:
		if _, err := tx.ExecContext(ctx, `DELETE FROM push_subscriptions WHERE id = ?`, existingID); err != nil {
			return PushSubscription{}, fmt.Errorf("replace push_subscription owner: %w", err)
		}
		subID = p.ID
		if subID == "" {
			subID = NewID("push")
		}
		_, err = tx.ExecContext(ctx, `
			INSERT INTO push_subscriptions (id, member_id, label, endpoint, p256dh, auth, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)`,
			subID, p.MemberID, label, endpoint, p.P256DH, p.Auth, now,
		)
		if err != nil {
			return PushSubscription{}, fmt.Errorf("insert push_subscription: %w", err)
		}
	case errors.Is(err, sql.ErrNoRows):
		subID = p.ID
		if subID == "" {
			subID = NewID("push")
		}
		_, err = tx.ExecContext(ctx, `
			INSERT INTO push_subscriptions (id, member_id, label, endpoint, p256dh, auth, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)`,
			subID, p.MemberID, label, endpoint, p.P256DH, p.Auth, now,
		)
		if err != nil {
			return PushSubscription{}, fmt.Errorf("insert push_subscription: %w", err)
		}
	default:
		return PushSubscription{}, err
	}

	if err := tx.Commit(); err != nil {
		return PushSubscription{}, err
	}
	return s.GetPushSubscription(ctx, subID)
}

func (s *Store) GetPushSubscription(ctx context.Context, id string) (PushSubscription, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT id, member_id, label, endpoint, p256dh, auth, created_at
		FROM push_subscriptions
		WHERE id = ?`, id)
	sub, err := scanPushSubscription(row)
	if errors.Is(err, sql.ErrNoRows) {
		return PushSubscription{}, ErrNotFound
	}
	return sub, err
}

func (s *Store) ListPushSubscriptions(ctx context.Context, memberID string) ([]PushSubscription, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, member_id, label, endpoint, p256dh, auth, created_at
		FROM push_subscriptions
		WHERE member_id = ?
		ORDER BY created_at DESC, id DESC`, memberID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var subs []PushSubscription
	for rows.Next() {
		sub, err := scanPushSubscription(rows)
		if err != nil {
			return nil, err
		}
		subs = append(subs, sub)
	}
	return subs, rows.Err()
}

func (s *Store) DeletePushSubscriptionForMember(ctx context.Context, id, memberID string) error {
	res, err := s.db.ExecContext(ctx, `
		DELETE FROM push_subscriptions WHERE id = ? AND member_id = ?`,
		id, memberID,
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

func (s *Store) DeletePushSubscriptionByID(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM push_subscriptions WHERE id = ?`, id)
	return err
}

func (s *Store) SetParticipantMuted(ctx context.Context, conversationID, memberID string, muted bool) error {
	mutedInt := 0
	if muted {
		mutedInt = 1
	}
	res, err := s.db.ExecContext(ctx, `
		UPDATE participants SET muted = ?
		WHERE conversation_id = ? AND member_id = ?`,
		mutedInt, conversationID, memberID,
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

func (s *Store) IsParticipantMuted(ctx context.Context, conversationID, memberID string) (bool, error) {
	var mutedInt int
	err := s.db.QueryRowContext(ctx, `
		SELECT muted FROM participants
		WHERE conversation_id = ? AND member_id = ?`,
		conversationID, memberID,
	).Scan(&mutedInt)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrNotFound
	}
	if err != nil {
		return false, err
	}
	return mutedInt != 0, nil
}

func scanPushSubscription(r rowScanner) (PushSubscription, error) {
	var sub PushSubscription
	err := r.Scan(
		&sub.ID, &sub.MemberID, &sub.Label, &sub.Endpoint,
		&sub.P256DH, &sub.Auth, &sub.CreatedAt,
	)
	if err != nil {
		return PushSubscription{}, err
	}
	return sub, nil
}
