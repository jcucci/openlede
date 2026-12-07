package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

var (
	// ErrUserNotFound is returned when a user ID does not exist.
	ErrUserNotFound = errors.New("user not found")
	// ErrUserConflict is returned when a user's external_subject collides with an existing user.
	ErrUserConflict = errors.New("user subject already exists")
	// ErrInvalidUser is returned when user fields fail validation.
	ErrInvalidUser = errors.New("invalid user")
)

// User represents an OpenLede reader account.
// The sentinel local user (ID = DefaultUserID = 1, ExternalSubject = "local") is seeded
// automatically so single-user deployments operate with zero configuration or auth overhead.
type User struct {
	ID              int64
	ExternalSubject string
	Email           string
	DisplayName     string
	Role            string // "admin" | "member"
	Timezone        string // optional IANA timezone name; empty inherits server TZ
	Enabled         bool
	CreatedAt       time.Time
	LastSeenAt      *time.Time
}

func (s *Store) effectiveUserID() int64 {
	if s == nil || s.userID <= 0 {
		return DefaultUserID
	}
	return s.userID
}

// UserID returns the tenant user ID bound to this repository handle.
func (s *Store) UserID() int64 {
	return s.effectiveUserID()
}

// ForUser returns a lightweight tenant-scoped Repository handle bound to userID.
// If userID <= 0, it defaults to DefaultUserID (1). Calling Close() on a derived handle
// is a no-op so request- or job-scoped handles never close the shared SQLite pool.
func (s *Store) ForUser(userID int64) Repository {
	if userID <= 0 {
		userID = DefaultUserID
	}
	return &Store{
		db:      s.db,
		userID:  userID,
		derived: true,
		nowFunc: s.nowFunc,
	}
}

const userSelectColumns = `id, external_subject, email, display_name, role, timezone, enabled, created_at, last_seen_at`

func scanUser(r scanner) (User, error) {
	var u User
	var enabled int
	var createdAt string
	var lastSeenAt sql.NullString
	if err := r.Scan(
		&u.ID, &u.ExternalSubject, &u.Email, &u.DisplayName,
		&u.Role, &u.Timezone, &enabled, &createdAt, &lastSeenAt,
	); err != nil {
		return User{}, err
	}
	u.Enabled = enabled != 0
	u.CreatedAt, _ = time.Parse(time.RFC3339, createdAt)
	if lastSeenAt.Valid && lastSeenAt.String != "" {
		if t, err := time.Parse(time.RFC3339, lastSeenAt.String); err == nil {
			u.LastSeenAt = &t
		}
	}
	return u, nil
}

func normalizeUserFields(u User, creating bool) (User, error) {
	u.ExternalSubject = strings.TrimSpace(u.ExternalSubject)
	if creating && u.ExternalSubject == "" {
		return User{}, fmt.Errorf("%w: external_subject is required", ErrInvalidUser)
	}
	if strings.ContainsRune(u.ExternalSubject, '\x00') {
		return User{}, fmt.Errorf("%w: external_subject must not contain NUL characters", ErrInvalidUser)
	}
	u.Email = strings.TrimSpace(u.Email)
	u.DisplayName = strings.TrimSpace(u.DisplayName)
	if creating && u.DisplayName == "" {
		u.DisplayName = u.ExternalSubject
	}
	role := strings.ToLower(strings.TrimSpace(u.Role))
	if creating && role == "" {
		role = UserRoleMember
	}
	if role != "" && role != UserRoleAdmin && role != UserRoleMember {
		return User{}, fmt.Errorf("%w: role must be %q or %q", ErrInvalidUser, UserRoleAdmin, UserRoleMember)
	}
	u.Role = role

	tz := strings.TrimPrefix(strings.TrimSpace(u.Timezone), ":")
	if tz != "" {
		if _, err := loadLocationCached(tz); err != nil {
			return User{}, fmt.Errorf("%w: invalid timezone %q: %v", ErrInvalidUser, tz, err)
		}
	}
	u.Timezone = tz
	return u, nil
}

func isSQLiteUniqueErr(err error) bool {
	if err == nil {
		return false
	}
	return strings.Contains(strings.ToLower(err.Error()), "unique constraint")
}

// GetUser looks up a user account by numeric ID, returning (nil, nil) if not found.
func (s *Store) GetUser(ctx context.Context, id int64) (*User, error) {
	row := s.db.QueryRowContext(ctx, `SELECT `+userSelectColumns+` FROM users WHERE id = ?`, id)
	u, err := scanUser(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &u, nil
}

// GetUserBySubject looks up a user account by external_subject / username, returning (nil, nil) if not found.
func (s *Store) GetUserBySubject(ctx context.Context, externalSubject string) (*User, error) {
	subject := strings.TrimSpace(externalSubject)
	if subject == "" {
		return nil, nil
	}
	row := s.db.QueryRowContext(ctx, `SELECT `+userSelectColumns+` FROM users WHERE external_subject = ?`, subject)
	u, err := scanUser(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &u, nil
}

// ListUsers returns all users (or only enabled users when onlyEnabled is true) ordered by ID ascending.
func (s *Store) ListUsers(ctx context.Context, onlyEnabled bool) ([]User, error) {
	query := `SELECT ` + userSelectColumns + ` FROM users`
	if onlyEnabled {
		query += ` WHERE enabled = 1`
	}
	query += ` ORDER BY id ASC`

	rows, err := s.db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// CreateUser inserts a new user account and returns its assigned ID.
func (s *Store) CreateUser(ctx context.Context, user User) (int64, error) {
	norm, err := normalizeUserFields(user, true)
	if err != nil {
		return 0, err
	}
	createdAt := norm.CreatedAt
	if createdAt.IsZero() {
		createdAt = s.now().UTC()
	} else {
		createdAt = createdAt.UTC()
	}
	var lastSeen any
	if norm.LastSeenAt != nil && !norm.LastSeenAt.IsZero() {
		lastSeen = norm.LastSeenAt.UTC().Format(time.RFC3339)
	}
	res, err := s.db.ExecContext(ctx, `
INSERT INTO users (external_subject, email, display_name, role, timezone, enabled, created_at, last_seen_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		norm.ExternalSubject,
		norm.Email,
		norm.DisplayName,
		norm.Role,
		norm.Timezone,
		boolToInt(norm.Enabled),
		createdAt.Format(time.RFC3339),
		lastSeen,
	)
	if err != nil {
		if isSQLiteUniqueErr(err) {
			return 0, fmt.Errorf("%w: %q", ErrUserConflict, norm.ExternalSubject)
		}
		return 0, err
	}
	return res.LastInsertId()
}

// UpdateUser updates profile, role, timezone, and enabled fields for user.ID.
// If user.ExternalSubject or user.Role is empty, the existing stored value is preserved.
func (s *Store) UpdateUser(ctx context.Context, user User) error {
	if user.ID <= 0 {
		return ErrUserNotFound
	}
	norm, err := normalizeUserFields(user, false)
	if err != nil {
		return err
	}

	res, err := s.db.ExecContext(ctx, `
UPDATE users
SET external_subject = CASE WHEN ? != '' THEN ? ELSE external_subject END,
    email = ?,
    display_name = ?,
    role = CASE WHEN ? != '' THEN ? ELSE role END,
    timezone = ?,
    enabled = ?
WHERE id = ?`,
		norm.ExternalSubject, norm.ExternalSubject,
		norm.Email,
		norm.DisplayName,
		norm.Role, norm.Role,
		norm.Timezone,
		boolToInt(norm.Enabled),
		norm.ID,
	)
	if err != nil {
		if isSQLiteUniqueErr(err) {
			return fmt.Errorf("%w: %q", ErrUserConflict, norm.ExternalSubject)
		}
		return err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrUserNotFound
	}
	return nil
}

// SetUserEnabled enables or disables a user account. Returns false if no user with id exists.
func (s *Store) SetUserEnabled(ctx context.Context, id int64, enabled bool) (bool, error) {
	res, err := s.db.ExecContext(ctx, `UPDATE users SET enabled = ? WHERE id = ?`, boolToInt(enabled), id)
	if err != nil {
		return false, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected > 0, nil
}

// TouchUserLastSeen updates last_seen_at for id.
func (s *Store) TouchUserLastSeen(ctx context.Context, id int64, when time.Time) error {
	if when.IsZero() {
		when = s.now().UTC()
	} else {
		when = when.UTC()
	}
	_, err := s.db.ExecContext(ctx, `UPDATE users SET last_seen_at = ? WHERE id = ?`, when.Format(time.RFC3339), id)
	return err
}
