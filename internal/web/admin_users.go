package web

import (
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jcucci/openlede/internal/auth"
	"github.com/jcucci/openlede/internal/config"
	"github.com/jcucci/openlede/internal/store"
)

var adminUsersStatusMessages = map[string]string{
	"created":        "Family member account created.",
	"updated":        "User settings updated.",
	"password_reset": "Password updated and existing sessions revoked.",
	"enabled":        "User account enabled.",
	"disabled":       "User account disabled and sessions revoked.",
}

type adminUserRow struct {
	store.User
	IsCurrentUser bool
	LastSeenStr   string
	CreatedAtStr  string
}

func (s *Server) requireAdmin(w http.ResponseWriter, r *http.Request) (store.User, bool) {
	if !s.authActive() {
		http.NotFound(w, r)
		return store.User{}, false
	}
	user, ok := UserFromContext(r.Context())
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return store.User{}, false
	}
	if user.Role != store.UserRoleAdmin {
		http.Error(w, "forbidden: administrator access required", http.StatusForbidden)
		return store.User{}, false
	}
	return user, true
}

func (s *Server) handleAdminUsersPage(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	flash := adminUsersStatusMessages[strings.TrimSpace(r.URL.Query().Get("status"))]
	s.renderAdminUsers(w, r, http.StatusOK, flash, "")
}

func (s *Server) renderAdminUsers(w http.ResponseWriter, r *http.Request, status int, flash, errMsg string) {
	currentUser, _ := UserFromContext(r.Context())
	users, err := s.Store.ListUsers(r.Context(), false)
	if err != nil {
		s.internalError(w, "list users", err)
		return
	}
	bv, loc := s.buildBaseViewWithLoc(r, "Family Accounts", "admin", "/admin/users", flash)
	bv.LayoutClass = "wrap-wide"

	rows := make([]adminUserRow, 0, len(users))
	enabledCount := 0
	adminCount := 0
	for _, u := range users {
		if u.Enabled {
			enabledCount++
			if u.Role == store.UserRoleAdmin {
				adminCount++
			}
		}
		lastSeen := ""
		if u.LastSeenAt != nil && !u.LastSeenAt.IsZero() {
			lastSeen = u.LastSeenAt.In(loc).Format("Jan 2, 2006 15:04 MST")
		}
		created := ""
		if !u.CreatedAt.IsZero() {
			created = u.CreatedAt.In(loc).Format("Jan 2, 2006")
		}
		rows = append(rows, adminUserRow{
			User:          u,
			IsCurrentUser: u.ID == currentUser.ID,
			LastSeenStr:   lastSeen,
			CreatedAtStr:  created,
		})
	}

	data := struct {
		baseView
		Users        []adminUserRow
		EnabledCount int
		AdminCount   int
		Error        string
		LocalAuth    bool
		MinPWLen     int
	}{
		baseView:     bv,
		Users:        rows,
		EnabledCount: enabledCount,
		AdminCount:   adminCount,
		Error:        errMsg,
		LocalAuth:    s.authMode() == config.AuthModeLocal,
		MinPWLen:     auth.MinPasswordLength,
	}
	s.renderStatus(w, status, "admin_users.html", data)
}

func (s *Server) handleAdminCreateUser(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	w.Header().Set("Cache-Control", "no-store")

	r.Body = http.MaxBytesReader(w, r.Body, maxAuthFormBytes)
	if err := r.ParseForm(); err != nil {
		s.renderAdminUsers(w, r, http.StatusBadRequest, "", "Invalid form submission.")
		return
	}

	rawUsername := r.FormValue("username")
	displayName := strings.TrimSpace(r.FormValue("display_name"))
	email := strings.TrimSpace(r.FormValue("email"))
	timezone := strings.TrimSpace(r.FormValue("timezone"))
	role := strings.ToLower(strings.TrimSpace(r.FormValue("role")))
	password := r.FormValue("password")

	if role == "" {
		role = store.UserRoleMember
	}
	if role != store.UserRoleAdmin && role != store.UserRoleMember {
		s.renderAdminUsers(w, r, http.StatusBadRequest, "", "Role must be admin or member.")
		return
	}

	var subject string
	if s.authMode() == config.AuthModeLocal {
		var err error
		subject, err = auth.NormalizeUsername(rawUsername)
		if err != nil {
			s.renderAdminUsers(w, r, http.StatusBadRequest, "", err.Error())
			return
		}
		if err := auth.ValidatePassword(password); err != nil {
			s.renderAdminUsers(w, r, http.StatusBadRequest, "", err.Error())
			return
		}
	} else {
		subject = strings.TrimSpace(rawUsername)
		if subject == "" || containsControlChars(subject) {
			s.renderAdminUsers(w, r, http.StatusBadRequest, "", "Username / subject is required.")
			return
		}
		if password != "" {
			if err := auth.ValidatePassword(password); err != nil {
				s.renderAdminUsers(w, r, http.StatusBadRequest, "", err.Error())
				return
			}
		}
	}

	if timezone != "" {
		if _, err := time.LoadLocation(strings.TrimPrefix(timezone, ":")); err != nil {
			s.renderAdminUsers(w, r, http.StatusBadRequest, "", fmt.Sprintf("Invalid timezone %q.", timezone))
			return
		}
	}
	if displayName == "" {
		displayName = subject
	}

	var pwHash string
	if password != "" {
		releaseHash, acquired := s.acquireHashSlot()
		if !acquired {
			w.Header().Set("Retry-After", "2")
			s.renderAdminUsers(w, r, http.StatusTooManyRequests, "", "Server is busy processing password requests. Please try again in a moment.")
			return
		}
		var err error
		pwHash, err = s.hashPassword(password)
		releaseHash()
		if err != nil {
			s.internalError(w, "hash new user password", err)
			return
		}
	}

	_, err := s.Store.CreateUserWithPassword(r.Context(), store.User{
		ExternalSubject: subject,
		DisplayName:     displayName,
		Email:           email,
		Role:            role,
		Timezone:        timezone,
		Enabled:         true,
		CreatedAt:       s.now().UTC(),
	}, pwHash)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrUserConflict):
			s.renderAdminUsers(w, r, http.StatusConflict, "", fmt.Sprintf("Username %q already exists.", subject))
		case errors.Is(err, store.ErrInvalidUser):
			s.renderAdminUsers(w, r, http.StatusBadRequest, "", err.Error())
		default:
			s.internalError(w, "create user", err)
		}
		return
	}
	http.Redirect(w, r, "/admin/users?status=created", http.StatusSeeOther)
}

func (s *Server) handleAdminUpdateUser(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	w.Header().Set("Cache-Control", "no-store")

	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		http.NotFound(w, r)
		return
	}
	existing, err := s.Store.GetUser(r.Context(), id)
	if err != nil {
		s.internalError(w, "lookup user for update", err)
		return
	}
	if existing == nil {
		http.NotFound(w, r)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxAuthFormBytes)
	if err := r.ParseForm(); err != nil {
		s.renderAdminUsers(w, r, http.StatusBadRequest, "", "Invalid form submission.")
		return
	}

	displayName := strings.TrimSpace(r.FormValue("display_name"))
	email := strings.TrimSpace(r.FormValue("email"))
	timezone := strings.TrimSpace(r.FormValue("timezone"))
	role := strings.ToLower(strings.TrimSpace(r.FormValue("role")))
	if displayName == "" {
		displayName = existing.ExternalSubject
	}
	if role == "" {
		role = existing.Role
	}

	err = s.Store.UpdateUser(r.Context(), store.User{
		ID:          id,
		Email:       email,
		DisplayName: displayName,
		Role:        role,
		Timezone:    timezone,
		Enabled:     existing.Enabled,
	})
	if err != nil {
		switch {
		case errors.Is(err, store.ErrUserNotFound):
			http.NotFound(w, r)
		case errors.Is(err, store.ErrLastAdmin):
			s.renderAdminUsers(w, r, http.StatusConflict, "", "Cannot demote the last enabled administrator.")
		case errors.Is(err, store.ErrInvalidUser):
			s.renderAdminUsers(w, r, http.StatusBadRequest, "", err.Error())
		default:
			s.internalError(w, "update user", err)
		}
		return
	}
	http.Redirect(w, r, "/admin/users?status=updated", http.StatusSeeOther)
}

func (s *Server) handleAdminResetPassword(w http.ResponseWriter, r *http.Request) {
	currentUser, ok := s.requireAdmin(w, r)
	if !ok {
		return
	}
	w.Header().Set("Cache-Control", "no-store")

	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		http.NotFound(w, r)
		return
	}
	target, err := s.Store.GetUser(r.Context(), id)
	if err != nil {
		s.internalError(w, "lookup user for password reset", err)
		return
	}
	if target == nil {
		http.NotFound(w, r)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxAuthFormBytes)
	if err := r.ParseForm(); err != nil {
		s.renderAdminUsers(w, r, http.StatusBadRequest, "", "Invalid form submission.")
		return
	}

	password := r.FormValue("password")
	if err := auth.ValidatePassword(password); err != nil {
		s.renderAdminUsers(w, r, http.StatusBadRequest, "", err.Error())
		return
	}

	releaseHash, acquired := s.acquireHashSlot()
	if !acquired {
		w.Header().Set("Retry-After", "2")
		s.renderAdminUsers(w, r, http.StatusTooManyRequests, "", "Server is busy processing password requests. Please try again in a moment.")
		return
	}
	pwHash, err := s.hashPassword(password)
	releaseHash()
	if err != nil {
		s.internalError(w, "hash reset password", err)
		return
	}
	if err := s.Store.SetUserPasswordHash(r.Context(), id, pwHash); err != nil {
		if errors.Is(err, store.ErrUserNotFound) {
			http.NotFound(w, r)
			return
		}
		s.internalError(w, "update password hash", err)
		return
	}

	// Revoke all existing sessions for the target user; if resetting own password in local mode,
	// immediately mint a fresh session so the admin stays signed in cleanly.
	if err := s.Store.DeleteUserSessions(r.Context(), id); err != nil {
		s.internalError(w, "revoke user sessions", err)
		return
	}
	if id == currentUser.ID && s.authMode() == config.AuthModeLocal {
		if err := s.issueSession(w, r, currentUser.ID); err != nil {
			s.internalError(w, "reissue admin session", err)
			return
		}
	}
	http.Redirect(w, r, "/admin/users?status=password_reset", http.StatusSeeOther)
}

func (s *Server) handleAdminToggleUser(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireAdmin(w, r); !ok {
		return
	}
	w.Header().Set("Cache-Control", "no-store")

	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		http.NotFound(w, r)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxAuthFormBytes)
	if err := r.ParseForm(); err != nil {
		s.renderAdminUsers(w, r, http.StatusBadRequest, "", "Invalid form submission.")
		return
	}

	enabled, ok := parseBoolFormValue(r.FormValue("enabled"))
	if !ok {
		s.renderAdminUsers(w, r, http.StatusBadRequest, "", "Invalid enabled flag.")
		return
	}

	found, err := s.Store.SetUserEnabled(r.Context(), id, enabled)
	if err != nil {
		if errors.Is(err, store.ErrLastAdmin) {
			s.renderAdminUsers(w, r, http.StatusConflict, "", "Cannot disable the last enabled administrator.")
			return
		}
		s.internalError(w, "toggle user enabled", err)
		return
	}
	if !found {
		http.NotFound(w, r)
		return
	}
	if !enabled {
		_ = s.Store.DeleteUserSessions(r.Context(), id)
		http.Redirect(w, r, "/admin/users?status=disabled", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/admin/users?status=enabled", http.StatusSeeOther)
}
