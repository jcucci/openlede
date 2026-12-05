package store_test

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jcucci/openlede/internal/config"
	"github.com/jcucci/openlede/internal/store"
	"github.com/jcucci/openlede/internal/store/storetest"
)

func TestOpenFromConfigDefaultsAndErrors(t *testing.T) {
	ctx := context.Background()

	// Zero-config StorageConfig defaults to SQLite without needing Driver set.
	dbPath := filepath.Join(t.TempDir(), "zero-config.db")
	repo, err := store.OpenFromConfig(config.StorageConfig{SQLitePath: dbPath})
	if err != nil {
		t.Fatalf("OpenFromConfig(default sqlite) failed: %v", err)
	}
	if _, err := repo.AddSource(ctx, store.Source{
		Name:    "Zero Config Feed",
		URL:     "https://example.org/rss.xml",
		Enabled: true,
	}); err != nil {
		_ = repo.Close()
		t.Fatalf("AddSource via zero-config repo failed: %v", err)
	}
	if err := repo.Close(); err != nil {
		t.Fatalf("Close failed: %v", err)
	}

	// Explicit Driver (case-insensitive / trimmed) opens SQLite.
	memRepo, err := store.OpenFromConfig(config.StorageConfig{
		Driver:     "  SQLite  ",
		SQLitePath: ":memory:",
	})
	if err != nil {
		t.Fatalf("OpenFromConfig(explicit sqlite) failed: %v", err)
	}
	_ = memRepo.Close()

	// Planned Postgres driver returns ErrUnsupportedDriver with guidance.
	if _, err := store.OpenFromConfig(config.StorageConfig{Driver: "postgres"}); !errors.Is(err, store.ErrUnsupportedDriver) || !strings.Contains(err.Error(), "0001-multi-user-and-postgres-storage.md") {
		t.Errorf("expected ErrUnsupportedDriver mentioning ADR for postgres, got %v", err)
	}

	// Unknown driver returns ErrUnsupportedDriver.
	if _, err := store.OpenFromConfig(config.StorageConfig{Driver: "mysql"}); !errors.Is(err, store.ErrUnsupportedDriver) {
		t.Errorf("expected ErrUnsupportedDriver for unknown driver, got %v", err)
	}
}

func TestSQLiteRepositoryContract(t *testing.T) {
	storetest.RunRepositoryContract(t, func(t *testing.T) store.Repository {
		t.Helper()
		repo, err := store.OpenFromConfig(config.StorageConfig{SQLitePath: ":memory:"})
		if err != nil {
			t.Fatalf("OpenFromConfig(:memory:): %v", err)
		}
		t.Cleanup(func() { _ = repo.Close() })
		return repo
	})
}
