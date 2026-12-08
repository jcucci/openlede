package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ErrInvalidSession is returned when required session fields are missing or invalid.
var ErrInvalidSession = errors.New("invalid session")

// Session represents an authenticated browser session stored strictly by its SHA-256 token hash.
type Session struct {
	ID         int64
	UserID     int64
	TokenHash  string
	CreatedAt  time.Time
	ExpiresAt  time.Time
	LastSeenAt time.Time
}

// CreateSession inserts a new session record keyed by its SHA-256 token hash.
func (s *Store) CreateSession(ctx context.Context, session Session) (int64, error) {
	if session.UserID <= 0 {
		return 0, fmt.Errorf("%w: user_id is required", ErrInvalidSession)
	}
	tokenHash := strings.TrimSpace(session.TokenHash)
	if tokenHash == "" {
		return 0, fmt.Errorf("%w: token_hash is required", ErrInvalidSession)
	}
	if session.ExpiresAt.IsZero() {
		return 0, fmt.Errorf("%w: expires_at is required", ErrInvalidSession)
	}
	createdAt := session.CreatedAt
	if createdAt.IsZero() {
		createdAt = s.now().UTC()
	} else {
		createdAt = createdAt.UTC()
	}
	lastSeenAt := session.LastSeenAt
	if lastSeenAt.IsZero() {
		lastSeenAt = createdAt
	} else {
		lastSeenAt = lastSeenAt.UTC()
	}
	expiresAt := session.ExpiresAt.UTC()

	res, err := s.db.ExecContext(ctx, `
INSERT INTO sessions (user_id, token_hash, created_at, expires_at, last_seen_at)
VALUES (?, ?, ?, ?, ?)`,
		session.UserID,
		tokenHash,
		createdAt.Format(time.RFC3339),
		expiresAt.Format(time.RFC3339),
		lastSeenAt.Format(time.RFC3339),
	)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// GetSessionByTokenHash looks up a session by its SHA-256 token hash, returning (nil, nil) if not found.
func (s *Store) GetSessionByTokenHash(ctx context.Context, tokenHash string) (*Session, error) {
	tokenHash = strings.TrimSpace(tokenHash)
	if tokenHash == "" {
		return nil, nil
	}
	var sess Session
	var createdAt, expiresAt, lastSeenAt string
	err := s.db.QueryRowContext(ctx, `
SELECT id, user_id, token_hash, created_at, expires_at, last_seen_at
FROM sessions
WHERE token_hash = ?`, tokenHash,
	).Scan(&sess.ID, &sess.UserID, &sess.TokenHash, &createdAt, &expiresAt, &lastSeenAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	sess.CreatedAt, _ = time.Parse(time.RFC3339, createdAt)
	sess.ExpiresAt, _ = time.Parse(time.RFC3339, expiresAt)
	sess.LastSeenAt, _ = time.Parse(time.RFC3339, lastSeenAt)
	return &sess, nil
}

// TouchSession updates last_seen_at for the session identified by tokenHash.
func (s *Store) TouchSession(ctx context.Context, tokenHash string, lastSeenAt time.Time) error {
	tokenHash = strings.TrimSpace(tokenHash)
	if tokenHash == "" {
		return nil
	}
	if lastSeenAt.IsZero() {
		lastSeenAt = s.now().UTC()
	} else {
		lastSeenAt = lastSeenAt.UTC()
	}
	_, err := s.db.ExecContext(ctx,
		`UPDATE sessions SET last_seen_at = ? WHERE token_hash = ?`,
		lastSeenAt.Format(time.RFC3339), tokenHash,
	)
	return err
}

// DeleteSession revokes a single session by its SHA-256 token hash.
func (s *Store) DeleteSession(ctx context.Context, tokenHash string) error {
	tokenHash = strings.TrimSpace(tokenHash)
	if tokenHash == "" {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE token_hash = ?`, tokenHash)
	return err
}

// DeleteUserSessions revokes all sessions belonging to userID.
func (s *Store) DeleteUserSessions(ctx context.Context, userID int64) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE user_id = ?`, userID)
	return err
}

// DeleteExpiredSessions deletes all sessions with expires_at <= now and returns the count removed.
func (s *Store) DeleteExpiredSessions(ctx context.Context, now time.Time) (int64, error) {
	if now.IsZero() {
		now = s.now().UTC()
	} else {
		now = now.UTC()
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM sessions WHERE expires_at <= ?`, now.Format(time.RFC3339))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}
