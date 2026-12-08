package store

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

func TestMigrateV1MultiUserToV2AuthZeroDataLoss(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "v1_multiuser.db")

	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open raw db: %v", err)
	}

	// Simulate an existing v1 (Phase 3B / #39) database before password_hash and sessions existed.
	conn, err := rawDB.Conn(ctx)
	if err != nil {
		rawDB.Close()
		t.Fatal(err)
	}
	nowStr := time.Date(2026, 6, 1, 8, 0, 0, 0, time.UTC).Format(time.RFC3339)
	if err := applyFreshMultiUserSchemaTx(ctx, conn, nowStr); err != nil {
		conn.Close()
		rawDB.Close()
		t.Fatalf("apply v1 schema: %v", err)
	}
	if _, err := conn.ExecContext(ctx,
		`INSERT INTO schema_migrations (version, name, applied_at) VALUES (?, ?, ?)`,
		migrationMultiUserVersion, migrationMultiUserName, nowStr,
	); err != nil {
		conn.Close()
		rawDB.Close()
		t.Fatalf("record v1 migration: %v", err)
	}
	if _, err := conn.ExecContext(ctx,
		`INSERT INTO sources (user_id, name, url, kind, created_at) VALUES (1, 'Existing V1 Feed', 'https://v1.example/rss.xml', 'rss', ?)`,
		nowStr,
	); err != nil {
		conn.Close()
		rawDB.Close()
		t.Fatalf("insert v1 source: %v", err)
	}
	conn.Close()
	rawDB.Close()

	// Opening with store.Open must apply v2 cleanly with zero data loss.
	st, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open upgraded v1->v2 db: %v", err)
	}
	defer st.Close()

	// Existing v1 source and sentinel user are preserved.
	sources, err := st.ListSources(ctx, false)
	if err != nil || len(sources) != 1 || sources[0].Name != "Existing V1 Feed" {
		t.Fatalf("expected v1 source preserved, got (%+v, %v)", sources, err)
	}
	localU, err := st.GetUser(ctx, DefaultUserID)
	if err != nil || localU == nil || localU.ExternalSubject != DefaultUserSubject || localU.HasPassword {
		t.Fatalf("unexpected sentinel user after v2 migration: (%+v, %v)", localU, err)
	}

	// Both migration versions 1 and 2 are recorded.
	var maxVer int
	if err := st.db.QueryRowContext(ctx, `SELECT MAX(version) FROM schema_migrations`).Scan(&maxVer); err != nil || maxVer != migrationAuthVersion {
		t.Fatalf("expected schema_migrations max version %d, got (%d, %v)", migrationAuthVersion, maxVer, err)
	}

	// Sessions table works and enforces FK to users.
	if _, err := st.CreateSession(ctx, Session{
		UserID:    DefaultUserID,
		TokenHash: "sha256-test-token-hash",
		ExpiresAt: time.Now().UTC().Add(time.Hour),
	}); err != nil {
		t.Fatalf("CreateSession after v2 migration: %v", err)
	}
	if _, err := st.CreateSession(ctx, Session{
		UserID:    9999,
		TokenHash: "sha256-bogus-user-hash",
		ExpiresAt: time.Now().UTC().Add(time.Hour),
	}); err == nil {
		t.Fatalf("expected foreign key error creating session for nonexistent user")
	}
}
