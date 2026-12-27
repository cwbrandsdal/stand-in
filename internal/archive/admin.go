package archive

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/google/uuid"
)

func audit(ctx context.Context, db interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, operation, target string, n int64) error {
	actor, err := user.Current()
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, "INSERT INTO archive_audit(actor,operation,target,affected) VALUES(?,?,?,?)", actor.Username, operation, target, n)
	return err
}

// Reads are local administrative operations. No management or viewer API
// serves content. The audit entry commits before any data is emitted.
func (s *Store) Export(ctx context.Context, turn string, out io.Writer) error {
	if uuid.Validate(turn) != nil {
		return errInvalid
	}
	if err := audit(ctx, s.db, "read", turn, 1); err != nil {
		return err
	}
	return s.snapshot(ctx, func(tx *sql.Tx) (err error) {
		rows, err := tx.QueryContext(ctx, `SELECT e.id,e.meta,b.digest FROM archive_turns t JOIN archive_events e USING(turn_id)
            LEFT JOIN archive_blocks b ON e.root=b.block_id WHERE t.id=? ORDER BY e.seq`, turn)
		if err != nil {
			return err
		}
		defer rows.Close()
		var records []event
		for rows.Next() {
			var id string
			var frame, digest []byte
			if err = rows.Scan(&id, &frame, &digest); err != nil {
				return err
			}
			e, errRead := s.readEvent(id, frame, digest)
			if errRead != nil || e.Turn != turn || e.Seq != int64(len(records)+1) {
				return errCorrupt
			}
			records = append(records, e)
		}
		if err = rows.Err(); err != nil {
			return err
		}
		if len(records) == 0 {
			return sql.ErrNoRows
		}
		r := s.reader()
		defer func() { err = errors.Join(err, r.close()) }()
		enc := json.NewEncoder(out)
		for _, e := range records {
			var data json.RawMessage
			if e.Root != "" {
				var root ID
				if err = root.UnmarshalText([]byte(e.Root)); err != nil {
					return err
				}
				if data, err = s.readDocument(ctx, tx, r, root); err != nil {
					return err
				}
			}
			if err = enc.Encode(struct {
				Event   event           `json:"event"`
				Content json.RawMessage `json:"content,omitempty"`
			}{e, data}); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) readEvent(id string, frame, digest []byte) (event, error) {
	var e event
	raw, err := s.keys.open("event"+id, frame)
	if err != nil {
		return e, err
	}
	if json.Unmarshal(raw, &e) != nil || e.validate() != nil || e.ID != id {
		return e, errCorrupt
	}
	if (len(digest) == 0 && e.Root != "") || (len(digest) > 0 && (len(digest) != 32 || ID(digest).String() != e.Root)) {
		return e, errCorrupt
	}
	return e, nil
}

func (s *Store) readDocument(ctx context.Context, tx *sql.Tx, r *packReader, root ID) ([]byte, error) {
	rows, err := tx.QueryContext(ctx, `WITH RECURSIVE needed(id) AS (
        SELECT block_id FROM archive_blocks WHERE digest=? UNION
        SELECT child FROM archive_edges JOIN needed ON parent=id LIMIT ?
    ) SELECT digest,pack,pos,frame_bytes,plain_bytes FROM `+s.locations()+` JOIN needed ON block_id=id ORDER BY pack,pos`, root[:], maxBlocks+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	all := make(blocks)
	var total int
	for rows.Next() {
		var id []byte
		var loc location
		if err = rows.Scan(&id, &loc.pack, &loc.offset, &loc.size, &loc.plain); err != nil {
			return nil, err
		}
		total += loc.plain
		if len(id) != 32 || loc.plain <= 0 || len(all) >= maxBlocks || total > maxFrame {
			return nil, errLimit
		}
		data, errRead := r.read(ID(id), loc)
		if errRead != nil {
			return nil, errRead
		}
		all[ID(id)] = data
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return reconstruct(all.get, root)
}

// Commit deletion markers and removal of all readable references atomically.
func (s *Store) Delete(ctx context.Context, session string, before time.Time) (int64, error) {
	if (session == "") == before.IsZero() {
		return 0, errInvalid
	}
	var id ID
	if session != "" && id.UnmarshalText([]byte(session)) != nil {
		return 0, errInvalid
	}
	if session != "" {
		return s.remove(ctx, "delete", id.String(), "session_id=?", id.String())
	}
	return s.remove(ctx, "expire", before.UTC().Format(time.RFC3339), "started_us<?", before.UnixMicro())
}

func (s *Store) DeleteTurn(ctx context.Context, turn string) (int64, error) {
	id, err := uuid.Parse(turn)
	if err != nil {
		return 0, errInvalid
	}
	return s.remove(ctx, "delete-turn", id.String(), "id=?", id.String())
}

func (s *Store) remove(ctx context.Context, op, target, where string, arg any) (int64, error) {
	var n int64
	err := s.transaction(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO archive_deletions(id) SELECT id FROM archive_turns WHERE "+where, arg); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, "DELETE FROM archive_turns WHERE "+where, arg)
		if err != nil {
			return err
		}
		n, err = result.RowsAffected()
		if err != nil {
			return err
		}
		return audit(ctx, tx, op, target, n)
	})
	return n, err
}

func (s *Store) Tombstones(ctx context.Context, out io.Writer) error {
	if err := audit(ctx, s.db, "tombstones", "all", 0); err != nil {
		return err
	}
	rows, err := s.db.QueryContext(ctx, "SELECT id FROM archive_deletions ORDER BY deleted_at,id")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			return err
		}
		if _, err = io.WriteString(out, id+"\n"); err != nil {
			return err
		}
	}
	return rows.Err()
}

func (s *Store) RestoreDeletions(ctx context.Context, in io.Reader) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		stmt, err := tx.PrepareContext(ctx, "INSERT OR IGNORE INTO archive_deletions(id) VALUES(?)")
		if err != nil {
			return err
		}
		defer stmt.Close()
		scanner := bufio.NewScanner(in)
		for scanner.Scan() {
			if uuid.Validate(scanner.Text()) != nil {
				return errInvalid
			}
			if _, err = stmt.ExecContext(ctx, scanner.Text()); err != nil {
				return err
			}
		}
		if err = scanner.Err(); err != nil {
			return err
		}
		result, err := tx.ExecContext(ctx, "DELETE FROM archive_turns WHERE id IN (SELECT id FROM archive_deletions)")
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		return audit(ctx, tx, "restore-deletions", "all", n)
	})
}

func checkMetadata(ctx context.Context, tx *sql.Tx) error {
	var check string
	if err := tx.QueryRowContext(ctx, "PRAGMA quick_check").Scan(&check); err != nil {
		return err
	}
	if check != "ok" {
		return errCorrupt
	}
	var invalid bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pragma_foreign_key_check)
            OR EXISTS(SELECT 1 FROM archive_edges e LEFT JOIN archive_blocks b ON b.block_id=e.child WHERE b.block_id IS NULL)
            OR EXISTS(SELECT 1 FROM archive_turns t LEFT JOIN archive_events e USING(turn_id)
                GROUP BY t.turn_id HAVING count(e.id)<>t.last_seq OR max(e.seq)<>t.last_seq)`).Scan(&invalid); err != nil {
		return err
	}
	if invalid {
		return errCorrupt
	}
	return nil
}

func (s *Store) Verify(ctx context.Context) error {
	return s.transaction(ctx, func(tx *sql.Tx) (err error) {
		if err = checkMetadata(ctx, tx); err != nil {
			return err
		}
		events, err := tx.QueryContext(ctx, `SELECT e.id,e.meta,b.digest,t.id,e.seq FROM archive_events e JOIN archive_turns t USING(turn_id)
            LEFT JOIN archive_blocks b ON b.block_id=e.root`)
		if err != nil {
			return err
		}
		defer events.Close()
		for events.Next() {
			var id, turn string
			var frame, digest []byte
			var seq int64
			if err = events.Scan(&id, &frame, &digest, &turn, &seq); err != nil {
				return err
			}
			e, errRead := s.readEvent(id, frame, digest)
			if errRead != nil || e.Seq != seq || e.Turn != turn {
				return errCorrupt
			}
		}
		if err = events.Err(); err != nil {
			return err
		}
		r := s.reader()
		defer func() { err = errors.Join(err, r.close()) }()
		// Most blocks are leaves. Prove they have no edges in the scan
		// rather than issuing millions of separate empty child queries.
		rows, err := tx.QueryContext(ctx, `SELECT block_id,digest,pack,pos,frame_bytes,plain_bytes,
			EXISTS(SELECT 1 FROM archive_edges WHERE parent=block_id)
			FROM `+s.locations()+" ORDER BY "+s.packColumn()+",pos")
		if err != nil {
			return err
		}
		defer rows.Close()
		children, err := tx.PrepareContext(ctx, "SELECT digest FROM archive_edges e JOIN archive_blocks b ON b.block_id=e.child WHERE parent=?")
		if err != nil {
			return err
		}
		defer children.Close()
		for rows.Next() {
			var id []byte
			var key int64
			var loc location
			var hasEdges bool
			if err = rows.Scan(&key, &id, &loc.pack, &loc.offset, &loc.size, &loc.plain, &hasEdges); err != nil {
				return err
			}
			if len(id) != 32 {
				return errCorrupt
			}
			raw, errRead := r.read(ID(id), loc)
			if errRead != nil {
				return errRead
			}
			b, errUnpack := unpack(raw)
			if errUnpack != nil {
				return errUnpack
			}
			if hasEdges != (len(b.refs) > 0) {
				return errCorrupt
			}
			if !hasEdges {
				continue
			}
			if err = checkEdges(ctx, children, key, b.refs); err != nil {
				return err
			}
		}
		return rows.Err()
	})
}

func checkEdges(ctx context.Context, stmt *sql.Stmt, key int64, refs []ID) error {
	wanted := make(map[ID]bool, len(refs))
	for _, child := range refs {
		wanted[child] = true
	}
	rows, err := stmt.QueryContext(ctx, key)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var child []byte
		if err = rows.Scan(&child); err != nil {
			return err
		}
		if len(child) != 32 || !wanted[ID(child)] {
			return errCorrupt
		}
		delete(wanted, ID(child))
	}
	if len(wanted) != 0 {
		return errCorrupt
	}
	return rows.Err()
}

// Compact runs offline with the spool locked, drained and invalidated.
// Move one pack per transaction to limit SQLite WAL growth.
func (s *Store) Compact(ctx context.Context, grace time.Duration) error {
	if grace < 0 {
		return errInvalid
	}
	if err := s.Verify(ctx); err != nil {
		return err
	}
	if err := s.transaction(ctx, func(tx *sql.Tx) error {
		if err := s.validateKeys(ctx, tx); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `WITH RECURSIVE live(id) AS (
            SELECT root FROM archive_events WHERE root IS NOT NULL UNION
            SELECT child FROM archive_edges JOIN live ON parent=id
        ) DELETE FROM archive_blocks WHERE block_id NOT IN (SELECT id FROM live)`); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, "UPDATE archive_state SET active_pack='',pack_size=0")
		return err
	}); err != nil {
		return err
	}
	rows, err := s.db.QueryContext(ctx, "SELECT pack,sum(frame_bytes),min(key_version),max(key_version) FROM "+s.locations()+" GROUP BY "+s.packColumn())
	if err != nil {
		return err
	}
	defer rows.Close()
	var rewrite []string
	for rows.Next() {
		var name string
		var size int64
		var low, high uint32
		if err = rows.Scan(&name, &size, &low, &high); err != nil {
			return err
		}
		if uuid.Validate(name) != nil {
			return errCorrupt
		}
		info, errStat := os.Stat(filepath.Join(s.dir, name+".pack"))
		if errStat != nil {
			return errStat
		}
		if info.Size() != size || low != s.keys.current || high != s.keys.current {
			rewrite = append(rewrite, name)
		}
	}
	if err = rows.Err(); err != nil {
		return err
	}
	for _, name := range rewrite {
		if err = s.movePack(ctx, name); err != nil {
			return err
		}
	}
	if err = s.rotateEvents(ctx); err != nil {
		return err
	}
	return s.reap(ctx, time.Now().Add(-grace))
}

func (s *Store) rotateEvents(ctx context.Context) error {
	var turn, seq int64
	const limit = 512
	for {
		type record struct {
			turn, seq int64
			id        string
			frame     []byte
		}
		var batch []record
		err := s.transaction(ctx, func(tx *sql.Tx) error {
			rows, err := tx.QueryContext(ctx, `SELECT turn_id,seq,id,meta FROM archive_events
				WHERE (turn_id,seq)>(?,?) AND key_version<>? ORDER BY turn_id,seq LIMIT ?`, turn, seq, s.keys.current, limit)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var e record
				if err = rows.Scan(&e.turn, &e.seq, &e.id, &e.frame); err != nil {
					return err
				}
				batch = append(batch, e)
			}
			if err = rows.Err(); err != nil {
				return err
			}
			for _, e := range batch {
				raw, errOpen := s.keys.open("event"+e.id, e.frame)
				if errOpen != nil {
					return errOpen
				}
				frame, errSeal := s.keys.seal("event"+e.id, raw)
				if errSeal != nil {
					return errSeal
				}
				turn, seq = e.turn, e.seq
				if _, err = tx.ExecContext(ctx, "UPDATE archive_events SET meta=?,key_version=? WHERE turn_id=? AND seq=?", frame, s.keys.current, turn, seq); err != nil {
					return err
				}
			}
			if len(batch) < limit {
				_, err = tx.ExecContext(ctx, "DELETE FROM archive_keys WHERE version<>?", s.keys.current)
			}
			return err
		})
		if err != nil || len(batch) < limit {
			return err
		}
	}
}

func (s *Store) movePack(ctx context.Context, name string) error {
	if err := s.space.check(packLimit + maxFrame); err != nil {
		return err
	}
	return s.transaction(ctx, func(tx *sql.Tx) (err error) {
		w, err := s.writer(ctx, tx)
		if err != nil {
			return err
		}
		r := s.reader()
		defer func() { err = errors.Join(err, r.close(), w.close()) }()
		rows, err := tx.QueryContext(ctx, "SELECT block_id,digest,pos,frame_bytes,plain_bytes FROM "+s.locations()+" WHERE pack=? ORDER BY pos", name)
		if err != nil {
			return err
		}
		defer rows.Close()
		type moved struct {
			key int64
			loc location
		}
		var updates []moved
		for rows.Next() {
			var key int64
			var id []byte
			loc := location{pack: name}
			if err = rows.Scan(&key, &id, &loc.offset, &loc.size, &loc.plain); err != nil {
				return err
			}
			if len(id) != 32 {
				return errCorrupt
			}
			raw, errRead := r.read(ID(id), loc)
			if errRead != nil {
				return errRead
			}
			next, errWrite := w.append(ID(id), raw)
			if errWrite != nil {
				return errWrite
			}
			updates = append(updates, moved{key, next})
		}
		if err = rows.Err(); err != nil {
			return err
		}
		if err = w.close(); err != nil {
			return err
		}
		stmt, err := tx.PrepareContext(ctx, "UPDATE archive_blocks SET "+s.packColumn()+"=?,pos=?,frame_bytes=?,key_version=? WHERE block_id=?")
		if err != nil {
			return err
		}
		defer stmt.Close()
		for _, u := range updates {
			ref, errRef := s.packRef(ctx, tx, w, u.loc.pack)
			if errRef != nil {
				return errRef
			}
			if _, err = stmt.ExecContext(ctx, ref, u.loc.offset, u.loc.size, s.keys.current, u.key); err != nil {
				return err
			}
		}
		if _, err = tx.ExecContext(ctx, "UPDATE archive_state SET active_pack=?,pack_size=?", w.name, w.size); err != nil {
			return err
		}
		return audit(ctx, tx, "compact", name, int64(len(updates)))
	})
}

func (s *Store) reap(ctx context.Context, before time.Time) error {
	return s.transaction(ctx, func(tx *sql.Tx) error {
		if _, err := s.writer(ctx, tx); err != nil {
			return err
		}
		query := "SELECT DISTINCT pack FROM archive_blocks"
		if s.version == schemaVersion {
			if _, err := tx.ExecContext(ctx, "DELETE FROM archive_packs WHERE NOT EXISTS (SELECT 1 FROM archive_blocks WHERE archive_blocks.pack_id=archive_packs.pack_id)"); err != nil {
				return err
			}
			query = "SELECT pack FROM archive_packs"
		}
		rows, err := tx.QueryContext(ctx, query)
		if err != nil {
			return err
		}
		defer rows.Close()
		live := make(map[string]bool)
		for rows.Next() {
			var name string
			if err = rows.Scan(&name); err != nil {
				return err
			}
			live[name] = true
		}
		if err = rows.Err(); err != nil {
			return err
		}
		entries, err := os.ReadDir(s.dir)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			name, ok := strings.CutSuffix(entry.Name(), ".pack")
			if !ok || live[name] || len(name) != 36 || uuid.Validate(name) != nil || !entry.Type().IsRegular() {
				continue
			}
			info, errInfo := entry.Info()
			if errInfo != nil {
				return errInfo
			}
			if info.ModTime().Before(before) {
				if err = os.Remove(filepath.Join(s.dir, entry.Name())); err != nil {
					return err
				}
			}
		}
		return syncDirectory(s.dir)
	})
}
