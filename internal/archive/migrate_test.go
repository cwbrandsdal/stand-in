package archive

import (
	"bytes"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"
)

// Recreate the original table verbatim in an otherwise empty archive. The
// other tables, keys, pack files and queue format are shared by both layouts.
func legacyStore(t *testing.T, keys *Keys) *Store {
	t.Helper()
	s := testStore(t, keys)
	_, err := s.db.ExecContext(t.Context(), `
 DROP TABLE archive_blocks;
 DROP TABLE archive_packs;
 CREATE TABLE archive_blocks (
    block_id INTEGER PRIMARY KEY,
    digest BLOB UNIQUE NOT NULL CHECK (length(digest)=32),
    kind INTEGER NOT NULL,
    pack TEXT NOT NULL,
    pos INTEGER NOT NULL,
    frame_bytes INTEGER NOT NULL,
    plain_bytes INTEGER NOT NULL,
    key_version INTEGER NOT NULL
 );
 CREATE INDEX archive_blocks_pack ON archive_blocks (pack, pos);
 UPDATE archive_state SET version=1;`)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = openStore(t.Context(), filepath.Dir(s.path), keys, 4, true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if s.version != 1 {
		t.Fatal("init silently migrated the store")
	}
	return s
}

func TestMigratePacks(t *testing.T) {
	ctx := t.Context()
	k := testKeys(t)
	s := legacyStore(t, k)
	q := testSpool(t, filepath.Join(t.TempDir(), "queue"), k)
	a := testConversation(t, q, "first")
	if err := q.ship(ctx, s, false); err != nil {
		t.Fatal(err)
	}
	// Force a fresh pack for the second group and exercise old-schema lookups.
	if _, err := s.db.ExecContext(ctx, "UPDATE archive_state SET active_pack='',pack_size=0"); err != nil {
		t.Fatal(err)
	}
	b := testConversation(t, q, "second")
	if err := q.ship(ctx, s, false); err != nil {
		t.Fatal(err)
	}
	snap := sampleHistory()
	runHistory(t, s, false, snap)
	if err := s.Verify(ctx); err != nil {
		t.Fatal(err)
	}
	var original bytes.Buffer
	if err := s.Export(ctx, a.Turn, &original); err != nil {
		t.Fatal(err)
	}
	before, err := diskUsage(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.db.ExecContext(ctx, "CREATE TEMP TABLE original AS SELECT * FROM archive_blocks"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err = s.migrate(ctx); err != nil {
			t.Fatal(err)
		}
	}
	var valid bool
	err = s.db.QueryRowContext(ctx, `SELECT
  (SELECT count(*) FROM archive_packs)=2 AND
  (SELECT count(*) FROM archive_audit WHERE operation='migrate')=1 AND
  (SELECT count(*) FROM archive_blocks)=(SELECT count(*) FROM original) AND
  (SELECT count(*) FROM original o JOIN archive_blocks b USING(block_id,digest,kind,pos,frame_bytes,plain_bytes,key_version)
    JOIN archive_packs p ON p.pack_id=b.pack_id AND p.pack=o.pack WHERE typeof(b.pack_id)='integer')=(SELECT count(*) FROM original) AND
  (SELECT "notnull" FROM pragma_table_info('archive_blocks') WHERE name='pack_id')=1 AND
  (SELECT count(*) FROM pragma_foreign_key_list('archive_blocks') WHERE "table"='archive_packs')=1 AND
  (SELECT group_concat(name) FROM pragma_index_info('archive_blocks_pack'))='pack_id,pos' AND
  (SELECT version FROM archive_state)=2`).Scan(&valid)
	if err != nil || !valid {
		t.Fatal("migration changed block identities, indexes or locations", err)
	}
	if after, errSize := diskUsage(s.dir); errSize != nil || after != before {
		t.Fatal("migration rewrote pack files", errSize)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = openStore(ctx, filepath.Dir(s.path), k, 4, false)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err = s.Verify(ctx); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err = s.Export(ctx, a.Turn, &out); err != nil || !bytes.Equal(original.Bytes(), out.Bytes()) {
		t.Fatal("migrated replay changed", err)
	}
	runHistory(t, s, true, snap)
	testConversation(t, q, "third")
	if err = q.ship(ctx, s, false); err != nil {
		t.Fatal(err)
	}
	if n, errDelete := s.DeleteTurn(ctx, a.Turn); errDelete != nil || n != 1 {
		t.Fatal("delete", errDelete)
	}
	if err = s.Compact(ctx, 0); err != nil {
		t.Fatal(err)
	}
	if err = s.Verify(ctx); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err = s.Export(ctx, b.Turn, &out); err != nil || !strings.Contains(out.String(), "shared text") {
		t.Fatal("lost references", err)
	}
	runHistory(t, s, true, snap)
}

func TestMigrationRollback(t *testing.T) {
	ctx := t.Context()
	k := testKeys(t)
	s := legacyStore(t, k)
	q := testSpool(t, filepath.Join(t.TempDir(), "queue"), k)
	a := testConversation(t, q, "retained")
	if err := q.ship(ctx, s, false); err != nil {
		t.Fatal(err)
	}
	s.space = &diskBudget{root: filepath.Dir(s.path), limit: 1}
	if err := s.migrate(ctx); !errors.Is(err, errFull) {
		t.Fatal("ignored disk guard", err)
	}
	s.space = nil
	if _, err := s.db.ExecContext(ctx, `CREATE TRIGGER fail_migration BEFORE INSERT ON archive_audit WHEN NEW.operation='migrate'
 BEGIN SELECT RAISE(ABORT,'forced rollback'); END`); err != nil {
		t.Fatal(err)
	}
	if err := s.migrate(ctx); err == nil || !strings.Contains(err.Error(), "forced rollback") {
		t.Fatal("expected failure before commit", err)
	}
	var version int
	if err := s.db.QueryRowContext(ctx, "SELECT version FROM archive_state").Scan(&version); err != nil || version != 1 || s.version != 1 {
		t.Fatal("version advanced", err)
	}
	if err := s.Verify(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Export(ctx, a.Turn, io.Discard); err != nil {
		t.Fatal(err)
	}
	testConversation(t, q, "after rollback")
	if err := q.ship(ctx, s, false); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.ExecContext(ctx, "DROP TRIGGER fail_migration"); err != nil {
		t.Fatal(err)
	}
	if err := s.migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.Verify(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestMigrateCommandRequiresDrainedWriter(t *testing.T) {
	ctx := t.Context()
	t.Setenv("STANDIN_ARCHIVE_DOMAIN_KEY", strings.Repeat("12", 32))
	t.Setenv("STANDIN_ARCHIVE_KEYS", "1="+strings.Repeat("34", 32))
	t.Setenv("STANDIN_ARCHIVE_MIN_FREE_MIB", "1024")
	k, err := readKeys()
	if err != nil {
		t.Fatal(err)
	}
	s := legacyStore(t, k)
	dir := filepath.Dir(s.path)
	t.Setenv("STANDIN_ARCHIVE_DIR", dir)
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	run := func(op string) error { return Command(ctx, []string{op}, strings.NewReader(""), io.Discard) }
	q, err := spoolFromEnv(k)
	if err != nil {
		t.Fatal(err)
	}
	if err = run("migrate"); err == nil {
		t.Fatal("ignored active writer")
	}
	testConversation(t, q, "pending")
	if err = q.close(); err != nil {
		t.Fatal(err)
	}
	if err = run("migrate"); err == nil {
		t.Fatal("ignored pending queue")
	}
	for _, op := range []string{"drain", "migrate", "migrate", "verify"} {
		if err = run(op); err != nil {
			t.Fatal(op, err)
		}
	}
	db, err := openStore(ctx, dir, k, 4, false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if db.version != schemaVersion {
		t.Fatal("command did not upgrade the archive")
	}
}
