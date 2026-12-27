package archive

import (
	"context"
	"database/sql"
	"errors"
)

// migrate runs only under the offline journal lock. Keep the parent table in
// place so foreign keys stay enforced and no edge or event can be cascaded
// away. SQLite 3.53+ (bundled) can enforce NOT NULL after the backfill.
func (s *Store) migrate(ctx context.Context) error {
	if s.version == schemaVersion {
		return nil
	}
	if s.version != 1 {
		return errInvalid
	}
	var size int64
	if err := s.db.QueryRowContext(ctx, "SELECT page_size*page_count FROM pragma_page_size,pragma_page_count").Scan(&size); err != nil {
		return err
	}
	// Allow for the WAL, replacement index and sort workspace.
	if err := s.space.check(2*size + 16<<20); err != nil {
		return err
	}
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		if _, err := s.writer(ctx, tx); err != nil {
			return err
		}
		var open bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM archive_turns WHERE state='open')").Scan(&open); err != nil {
			return err
		}
		if open {
			return errors.New("drain open archive turns before migration")
		}
		if err := checkMetadata(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			CREATE TABLE archive_packs(pack_id INTEGER PRIMARY KEY, pack TEXT UNIQUE NOT NULL);
			INSERT INTO archive_packs(pack) SELECT DISTINCT pack FROM archive_blocks;
			ALTER TABLE archive_blocks ADD COLUMN pack_id INTEGER REFERENCES archive_packs(pack_id);
			UPDATE archive_blocks SET pack_id=(SELECT pack_id FROM archive_packs p WHERE p.pack=archive_blocks.pack);
		`); err != nil {
			return err
		}
		var blocks, mismatched int64
		if err := tx.QueryRowContext(ctx, `SELECT count(*),count(*) FILTER(WHERE p.pack IS NOT b.pack)
			FROM archive_blocks b LEFT JOIN archive_packs p USING(pack_id)`).Scan(&blocks, &mismatched); err != nil {
			return err
		}
		if mismatched != 0 {
			return errCorrupt
		}
		if _, err := tx.ExecContext(ctx, `
			ALTER TABLE archive_blocks ALTER COLUMN pack_id SET NOT NULL;
			DROP INDEX archive_blocks_pack;
			ALTER TABLE archive_blocks DROP COLUMN pack;
			CREATE INDEX archive_blocks_pack ON archive_blocks(pack_id,pos);
		`); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE archive_state SET version=? WHERE singleton=1", schemaVersion); err != nil {
			return err
		}
		if err := checkMetadata(ctx, tx); err != nil {
			return err
		}
		return audit(ctx, tx, "migrate", "v1-to-v2", blocks)
	})
	if err == nil {
		s.version = schemaVersion
	}
	return err
}
