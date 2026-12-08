package web

import (
	"context"
	"net/http"

	"github.com/jcucci/openlede/internal/pipeline"
	"github.com/jcucci/openlede/internal/store"
)

type userContextKey struct{}
type userIDContextKey struct{}

// WithUser returns a copy of ctx carrying the authenticated user for the request.
func WithUser(ctx context.Context, user store.User) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx = context.WithValue(ctx, userContextKey{}, user)
	return context.WithValue(ctx, userIDContextKey{}, user.ID)
}

// UserFromContext returns the authenticated user bound to ctx, if any.
func UserFromContext(ctx context.Context) (store.User, bool) {
	if ctx == nil {
		return store.User{}, false
	}
	u, ok := ctx.Value(userContextKey{}).(store.User)
	return u, ok
}

// WithUserID returns a copy of ctx scoped to userID.
func WithUserID(ctx context.Context, userID int64) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, userIDContextKey{}, userID)
}

// UserIDFromContext returns the user ID bound to ctx, defaulting to store.DefaultUserID.
func UserIDFromContext(ctx context.Context) int64 {
	if uid, ok := requestUserID(ctx); ok && uid > 0 {
		return uid
	}
	return store.DefaultUserID
}

func requestUserID(ctx context.Context) (int64, bool) {
	if ctx == nil {
		return 0, false
	}
	if uid, ok := ctx.Value(userIDContextKey{}).(int64); ok && uid > 0 {
		return uid, true
	}
	if u, ok := ctx.Value(userContextKey{}).(store.User); ok && u.ID > 0 {
		return u.ID, true
	}
	return 0, false
}

func isUnscopedOrDefaultUser(r *http.Request) bool {
	if r == nil {
		return true
	}
	uid, ok := requestUserID(r.Context())
	return !ok || uid == store.DefaultUserID
}

// storeForRequest returns the tenant-scoped Repository handle for r.
// When no user context is attached (single-user default), it returns s.Store directly
// so single-user callers and minimal test doubles incur zero overhead.
func (s *Server) storeForRequest(r *http.Request) store.Repository {
	if s == nil || s.Store == nil {
		return nil
	}
	if r != nil {
		if uid, ok := requestUserID(r.Context()); ok && uid > 0 {
			return s.Store.ForUser(uid)
		}
	}
	return s.Store
}

// pipelineForRequest resolves the in-process Pipeline for the request's user.
// In multi-user mode without PipelineForUser wired, returns nil for non-default users
// so POST /ingest queues a per-user remote refresh instead of running the default user's pipeline.
func (s *Server) pipelineForRequest(r *http.Request) *pipeline.Pipeline {
	if s == nil {
		return nil
	}
	uid := store.DefaultUserID
	scoped := false
	if r != nil {
		if id, ok := requestUserID(r.Context()); ok && id > 0 {
			uid = id
			scoped = true
		}
	}
	if s.PipelineForUser != nil {
		return s.PipelineForUser(uid)
	}
	if s.Pipeline != nil && (!scoped || uid == store.DefaultUserID) {
		return s.Pipeline
	}
	return nil
}
