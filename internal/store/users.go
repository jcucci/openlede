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
	// ErrLastAdmin is returned when an operation would disable or demote the last enabled admin.
	ErrLastAdmin = errors.New("cannot disable or demote the last enabled admin")
	// ErrSetupAlreadyComplete is returned when attempting first-run admin bootstrap after a local password user exists.
	ErrSetupAlreadyComplete = errors.New("initial admin setup is already complete")
)

// User represents an OpenLede reader account.
// The sentinel local user (ID = DefaultUserID = 1, ExternalSubject = "local") is seeded
// automatically so single-user deployments operate with zero configuration or auth overhead.
// Password hashes are intentionally excluded from User and accessed only via credential methods.
type User struct {
	ID              int64
	ExternalSubject string
	Email           string
	DisplayName     string
	Role            string // "admin" | "member"
	Timezone        string // optional IANA timezone name; empty inherits server TZ
	Enabled         bool
	HasPassword     bool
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

const userSelectColumns = `id, external_subject, email, display_name, role, timezone, enabled, (password_hash != '') AS has_password, created_at, last_seen_at`

func scanUser(r scanner) (User, error) {
	var u User
	var enabled, hasPassword int
	var createdAt string
	var lastSeenAt sql.NullString
	if err := r.Scan(
		&u.ID, &u.ExternalSubject, &u.Email, &u.DisplayName,
		&u.Role, &u.Timezone, &enabled, &hasPassword, &createdAt, &lastSeenAt,
	); err != nil {
		return User{}, err
	}
	u.Enabled = enabled != 0
	u.HasPassword = hasPassword != 0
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

// GetUserAuthBySubject looks up a user and their stored PHC password hash by external_subject.
// Returns (nil, "", nil) if no user matches.
func (s *Store) GetUserAuthBySubject(ctx context.Context, externalSubject string) (*User, string, error) {
	subject := strings.TrimSpace(externalSubject)
	if subject == "" {
		return nil, "", nil
	}
	row := s.db.QueryRowContext(ctx,
		`SELECT id, external_subject, email, display_name, role, timezone, enabled, password_hash, created_at, last_seen_at FROM users WHERE external_subject = ?`,
		subject,
	)
	var u User
	var enabled int
	var passwordHash string
	var createdAt string
	var lastSeenAt sql.NullString
	if err := row.Scan(
		&u.ID, &u.ExternalSubject, &u.Email, &u.DisplayName,
		&u.Role, &u.Timezone, &enabled, &passwordHash, &createdAt, &lastSeenAt,
	); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, "", nil
		}
		return nil, "", err
	}
	u.Enabled = enabled != 0
	u.HasPassword = passwordHash != ""
	u.CreatedAt, _ = time.Parse(time.RFC3339, createdAt)
	if lastSeenAt.Valid && lastSeenAt.String != "" {
		if t, err := time.Parse(time.RFC3339, lastSeenAt.String); err == nil {
			u.LastSeenAt = &t
		}
	}
	return &u, passwordHash, nil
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

// CreateUser inserts a new user account without a local password and returns its assigned ID.
func (s *Store) CreateUser(ctx context.Context, user User) (int64, error) {
	return s.CreateUserWithPassword(ctx, user, "")
}

// CreateUserWithPassword atomically inserts a new user account along with an optional PHC
// password hash in a single statement, preventing partial passwordless accounts on error.
func (s *Store) CreateUserWithPassword(ctx context.Context, user User, passwordHash string) (int64, error) {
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
INSERT INTO users (external_subject, email, display_name, role, timezone, enabled, password_hash, created_at, last_seen_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		norm.ExternalSubject,
		norm.Email,
		norm.DisplayName,
		norm.Role,
		norm.Timezone,
		boolToInt(norm.Enabled),
		passwordHash,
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

// checkNotLastAdminTx verifies that disabling or demoting targetID will not remove the last
// enabled administrator (or the last enabled administrator with a local password).
func checkNotLastAdminTx(ctx context.Context, conn *sql.Conn, targetID int64) error {
	var role string
	var enabled int
	var passwordHash string
	err := conn.QueryRowContext(ctx, `SELECT role, enabled, password_hash FROM users WHERE id = ?`, targetID).Scan(&role, &enabled, &passwordHash)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrUserNotFound
	}
	if err != nil {
		return err
	}
	if role != UserRoleAdmin || enabled == 0 {
		return nil
	}
	var enabledAdmins int
	if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE role = ? AND enabled = 1`, UserRoleAdmin).Scan(&enabledAdmins); err != nil {
		return err
	}
	if enabledAdmins <= 1 {
		return ErrLastAdmin
	}
	if passwordHash != "" {
		var enabledPasswordAdmins int
		if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE role = ? AND enabled = 1 AND password_hash != ''`, UserRoleAdmin).Scan(&enabledPasswordAdmins); err != nil {
			return err
		}
		if enabledPasswordAdmins <= 1 {
			return ErrLastAdmin
		}
	}
	return nil
}

// UpdateUser updates profile, role, timezone, and enabled fields for user.ID.
// If user.ExternalSubject or user.Role is empty, the existing stored value is preserved.
// Returns ErrLastAdmin if the update would disable or demote the last enabled admin.
func (s *Store) UpdateUser(ctx context.Context, user User) error {
	if user.ID <= 0 {
		return ErrUserNotFound
	}
	norm, err := normalizeUserFields(user, false)
	if err != nil {
		return err
	}

	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), `ROLLBACK`)
		}
	}()

	demotingOrDisabling := !norm.Enabled || (norm.Role != "" && norm.Role != UserRoleAdmin)
	if demotingOrDisabling {
		if err := checkNotLastAdminTx(ctx, conn, norm.ID); err != nil {
			return err
		}
	}

	res, err := conn.ExecContext(ctx, `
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

	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		return err
	}
	committed = true
	return nil
}

// SetUserEnabled enables or disables a user account. Returns false if no user with id exists.
// Returns ErrLastAdmin if disabling would remove the last enabled admin.
func (s *Store) SetUserEnabled(ctx context.Context, id int64, enabled bool) (bool, error) {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return false, err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), `ROLLBACK`)
		}
	}()

	if !enabled {
		if err := checkNotLastAdminTx(ctx, conn, id); err != nil {
			if errors.Is(err, ErrUserNotFound) {
				return false, nil
			}
			return false, err
		}
	}

	res, err := conn.ExecContext(ctx, `UPDATE users SET enabled = ? WHERE id = ?`, boolToInt(enabled), id)
	if err != nil {
		return false, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		return false, err
	}
	committed = true
	return affected > 0, nil
}

// SetUserPasswordHash updates the stored PHC Argon2id password hash for user id.
func (s *Store) SetUserPasswordHash(ctx context.Context, id int64, passwordHash string) error {
	if id <= 0 {
		return ErrUserNotFound
	}
	res, err := s.db.ExecContext(ctx, `UPDATE users SET password_hash = ? WHERE id = ?`, passwordHash, id)
	if err != nil {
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

// CountPasswordUsers returns the number of user accounts that have a local password hash set.
func (s *Store) CountPasswordUsers(ctx context.Context) (int, error) {
	var count int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE password_hash != ''`).Scan(&count); err != nil {
		return 0, err
	}
	return count, nil
}

// BootstrapLocalAdmin atomically initializes the first local administrator when zero
// local-password users exist. If the sentinel user (id=1, external_subject='local') has no
// password set, it is upgraded in place so any existing single-user feeds, interests, and
// editions are preserved seamlessly. Otherwise a new admin user is inserted.
func (s *Store) BootstrapLocalAdmin(ctx context.Context, user User, passwordHash string) (int64, error) {
	if strings.TrimSpace(passwordHash) == "" {
		return 0, fmt.Errorf("%w: password hash is required", ErrInvalidUser)
	}
	user.Role = UserRoleAdmin
	user.Enabled = true
	norm, err := normalizeUserFields(user, true)
	if err != nil {
		return 0, err
	}

	conn, err := s.db.Conn(ctx)
	if err != nil {
		return 0, err
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return 0, err
	}
	committed := false
	defer func() {
		if !committed {
			_, _ = conn.ExecContext(context.Background(), `ROLLBACK`)
		}
	}()

	var pwCount int
	if err := conn.QueryRowContext(ctx, `SELECT COUNT(*) FROM users WHERE password_hash != ''`).Scan(&pwCount); err != nil {
		return 0, err
	}
	if pwCount > 0 {
		return 0, ErrSetupAlreadyComplete
	}

	var defaultSubj, defaultPW string
	defaultErr := conn.QueryRowContext(ctx,
		`SELECT external_subject, password_hash FROM users WHERE id = ?`, DefaultUserID,
	).Scan(&defaultSubj, &defaultPW)

	var userID int64
	if defaultErr == nil && defaultSubj == DefaultUserSubject && defaultPW == "" {
		if _, err := conn.ExecContext(ctx, `
UPDATE users
SET external_subject = ?,
    email = ?,
    display_name = ?,
    role = ?,
    timezone = ?,
    enabled = 1,
    password_hash = ?
WHERE id = ?`,
			norm.ExternalSubject,
			norm.Email,
			norm.DisplayName,
			UserRoleAdmin,
			norm.Timezone,
			passwordHash,
			DefaultUserID,
		); err != nil {
			if isSQLiteUniqueErr(err) {
				return 0, fmt.Errorf("%w: %q", ErrUserConflict, norm.ExternalSubject)
			}
			return 0, err
		}
		userID = DefaultUserID
	} else {
		createdAt := norm.CreatedAt
		if createdAt.IsZero() {
			createdAt = s.now().UTC()
		} else {
			createdAt = createdAt.UTC()
		}
		res, err := conn.ExecContext(ctx, `
INSERT INTO users (external_subject, email, display_name, role, timezone, enabled, password_hash, created_at)
VALUES (?, ?, ?, ?, ?, 1, ?, ?)`,
			norm.ExternalSubject,
			norm.Email,
			norm.DisplayName,
			UserRoleAdmin,
			norm.Timezone,
			passwordHash,
			createdAt.Format(time.RFC3339),
		)
		if err != nil {
			if isSQLiteUniqueErr(err) {
				return 0, fmt.Errorf("%w: %q", ErrUserConflict, norm.ExternalSubject)
			}
			return 0, err
		}
		userID, err = res.LastInsertId()
		if err != nil {
			return 0, err
		}
	}

	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		return 0, err
	}
	committed = true
	return userID, nil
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
