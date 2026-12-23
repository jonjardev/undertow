// Package storetest gives each test its own empty database.
package storetest

import (
	"database/sql"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"undertow/internal/store"
)

// Open uses SQLite, or the Postgres server at TEST_DATABASE_URL when set.
func Open(t *testing.T) *store.Store {
	t.Helper()
	target := filepath.Join(t.TempDir(), "test db.sqlite")
	if base := os.Getenv("TEST_DATABASE_URL"); base != "" {
		target = postgresSchema(t, base)
	}
	s, err := store.Open(target)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func postgresSchema(t *testing.T, base string) string {
	t.Helper()
	db, err := sql.Open("pgx", base)
	if err != nil {
		t.Fatal(err)
	}
	name := "t_" + strings.ReplaceAll(store.NewID(), "-", "")
	if _, err := db.Exec("CREATE SCHEMA " + name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		db.Exec("DROP SCHEMA " + name + " CASCADE")
		db.Close()
	})
	u, err := url.Parse(base)
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	q.Set("search_path", name)
	u.RawQuery = q.Encode()
	return u.String()
}
