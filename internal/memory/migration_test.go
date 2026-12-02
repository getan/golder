package memory

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
)

func TestOpenMigratesLegacyFTS(t *testing.T) {
	dir := t.TempDir()
	root := filepath.Join(dir, "memory")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(dir, "memory.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`
CREATE TABLE memory_index (
  id INTEGER PRIMARY KEY,
  path TEXT NOT NULL UNIQUE,
  scope TEXT NOT NULL,
  scope_id TEXT NOT NULL DEFAULT '',
  type TEXT NOT NULL,
  body TEXT NOT NULL,
  fingerprint TEXT NOT NULL,
  last_indexed_at INTEGER NOT NULL
);
CREATE VIRTUAL TABLE memory_fts USING fts5(
  body, content='memory_index', content_rowid='id',
  tokenize='unicode61 remove_diacritics 1'
);
INSERT INTO memory_index (path, scope, scope_id, type, body, fingerprint, last_indexed_at)
VALUES ('/legacy/cjk.md', 'global', '', 'notes', '修改配置文件后重启服务', 'legacy', 1);
`); err != nil {
		db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	st, err := Open(dbPath, root, "")
	if err != nil {
		t.Fatalf("Open legacy db: %v", err)
	}
	defer st.Close()
	res, err := st.Search("配置", SearchOptions{ScoreFloor: -1})
	if err != nil {
		t.Fatal(err)
	}
	if len(res) != 1 || res[0].Snippet == "" {
		t.Fatalf("legacy CJK row was not migrated/indexed: %+v", res)
	}
}
