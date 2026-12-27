package archive

import (
	"bytes"
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/MoeForge/moego/json"
	"github.com/google/uuid"
	_ "modernc.org/sqlite"
)

//go:embed schema.sql
var schema string

// SQL layout only. The authenticated block and journal format is independent.
const schemaVersion = 2

// Store has a single SQLite writer. Request handlers only append to the
// encrypted journal. The writer consumes durable groups on a background loop.
type Store struct {
	db        *sql.DB
	keys      *Keys
	dir, path string
	domain    ID
	space     *diskBudget
	version   int
}

func openStore(ctx context.Context, root string, k *Keys, cacheMiB int64, create bool) (*Store, error) {
	if !filepath.IsAbs(root) || k == nil || cacheMiB < 2 || cacheMiB > 1024 {
		return nil, errors.New("archive requires a private absolute directory, keys and a valid cache size")
	}
	root = filepath.Clean(root)
	path := filepath.Join(root, "archive.sqlite3")
	dir := filepath.Join(root, "packs")
	if create {
		if err := os.MkdirAll(root, 0700); err != nil {
			return nil, err
		}
	}
	if err := checkPrivate(root); err != nil {
		return nil, err
	}
	if create {
		entries, err := os.ReadDir(root)
		if err != nil {
			return nil, err
		}
		for _, entry := range entries {
			switch entry.Name() {
			case "archive.sqlite3", "archive.sqlite3-shm", "archive.sqlite3-wal", "packs", "spool", ".lock", "pause":
			default:
				return nil, errors.New("archive directory must be dedicated")
			}
		}
		if err = os.MkdirAll(dir, 0700); err != nil {
			return nil, err
		}
		if _, err = os.Lstat(path); errors.Is(err, os.ErrNotExist) {
			packs, errDir := os.ReadDir(dir)
			if errDir != nil || len(packs) != 0 {
				return nil, errors.New("existing archive packs require the original database")
			}
			if _, errSpool := os.Lstat(filepath.Join(root, "spool")); !errors.Is(errSpool, os.ErrNotExist) {
				return nil, errors.New("existing archive spool requires the original database")
			}
		}
		file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
		if err != nil {
			return nil, err
		}
		if err = errors.Join(file.Sync(), file.Close(), syncDirectory(root)); err != nil {
			return nil, err
		}
	}
	if err := checkPrivate(dir); err != nil {
		return nil, err
	}
	if err := checkPrivate(path); err != nil {
		return nil, err
	}
	filename := filepath.ToSlash(path)
	if !strings.HasPrefix(filename, "/") {
		filename = "/" + filename
	}
	uri := url.URL{Scheme: "file", Path: filename}
	dsn := uri.String() + fmt.Sprintf("?mode=rw&_txlock=immediate&_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)&_pragma=trusted_schema(0)&_pragma=journal_mode(WAL)&_pragma=synchronous(FULL)&_pragma=cache_size(-%d)&_pragma=wal_autocheckpoint(1000)", cacheMiB*1024)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	s := &Store{db: db, keys: k, path: path, dir: dir, domain: k.digest("store", nil)}
	err = s.transaction(ctx, func(tx *sql.Tx) error {
		if create {
			var initialized bool
			if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='archive_state')").Scan(&initialized); err != nil {
				return err
			}
			if !initialized {
				if _, err := tx.ExecContext(ctx, schema); err != nil {
					return err
				}
			}
			storeID := uuid.NewString()
			marker := filepath.Join(dir, ".archive-id")
			identity, err := os.ReadFile(marker)
			if err == nil {
				storeID = string(identity)
				var existing string
				if uuid.Validate(storeID) != nil || tx.QueryRowContext(ctx, "SELECT store_id FROM archive_state WHERE singleton=1").Scan(&existing) != nil || existing != storeID {
					return errCorrupt
				}
			} else if errors.Is(err, os.ErrNotExist) {
				entries, errDir := os.ReadDir(dir)
				if errDir != nil || len(entries) != 0 {
					return errors.New("archive pack directory is not empty")
				}
				var existing int
				if err = tx.QueryRowContext(ctx, "SELECT count(*) FROM archive_state").Scan(&existing); err != nil || existing != 0 {
					return errCorrupt
				}
				f, errFile := os.OpenFile(marker, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
				if errFile != nil {
					return errFile
				}
				_, errFile = f.WriteString(storeID)
				if errFile = errors.Join(errFile, f.Sync(), f.Close(), syncDirectory(dir)); errFile != nil {
					return errFile
				}
			} else {
				return err
			}
			if _, err = tx.ExecContext(ctx, "INSERT OR IGNORE INTO archive_state(singleton,version,domain,store_id) VALUES(1,?,?,?)", schemaVersion, s.domain[:], storeID); err != nil {
				return err
			}
		}
		if err := tx.QueryRowContext(ctx, "SELECT version FROM archive_state WHERE singleton=1").Scan(&s.version); err != nil {
			return err
		}
		if _, err := s.writer(ctx, tx); err != nil {
			return err
		}
		return s.validateKeys(ctx, tx)
	})
	if err != nil {
		return nil, errors.Join(err, db.Close())
	}
	return s, nil
}

func (s *Store) Close() error { return s.db.Close() }

func (s *Store) validateKeys(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, "SELECT version,proof FROM archive_keys")
	if err != nil {
		return err
	}
	defer rows.Close()
	var latest uint32
	for rows.Next() {
		var version uint32
		var proof []byte
		if err = rows.Scan(&version, &proof); err != nil {
			return err
		}
		raw, errOpen := s.keys.open("key-check", proof)
		if errOpen != nil || !bytes.Equal(raw, s.domain[:]) {
			return errors.New("missing or incorrect archive storage key")
		}
		latest = max(version, latest)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	if s.keys.current < latest {
		return errors.New("archive key version rollback")
	}
	if s.keys.current > latest {
		proof, errSeal := s.keys.seal("key-check", s.domain[:])
		if errSeal != nil {
			return errSeal
		}
		_, err = tx.ExecContext(ctx, "INSERT INTO archive_keys(version,proof) VALUES(?,?)", s.keys.current, proof)
	}
	return err
}

func (s *Store) transaction(ctx context.Context, fn func(*sql.Tx) error) error {
	return s.withTx(ctx, nil, fn)
}

// An export may wait on its output pipe. A deferred read snapshot lets
// the background writer keep committing while a separate CLI is reading.
func (s *Store) snapshot(ctx context.Context, fn func(*sql.Tx) error) error {
	return s.withTx(ctx, &sql.TxOptions{ReadOnly: true}, fn)
}

func (s *Store) withTx(ctx context.Context, opts *sql.TxOptions, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, opts)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) writer(ctx context.Context, tx *sql.Tx) (*packWriter, error) {
	w := &packWriter{dir: s.dir, keys: s.keys}
	var domain []byte
	var version int
	var storeID string
	if err := tx.QueryRowContext(ctx, "SELECT version,domain,active_pack,pack_size,store_id FROM archive_state WHERE singleton=1").Scan(&version, &domain, &w.name, &w.size, &storeID); err != nil {
		return nil, err
	}
	if version != s.version || (version != 1 && version != schemaVersion) || !bytes.Equal(domain, s.domain[:]) {
		return nil, errors.New("wrong archive domain or schema")
	}
	marker, err := os.ReadFile(filepath.Join(s.dir, ".archive-id"))
	if err != nil || string(marker) != storeID {
		return nil, errors.New("wrong archive block directory")
	}
	if w.name != "" {
		if uuid.Validate(w.name) != nil || w.size < 0 {
			return nil, errCorrupt
		}
		info, errStat := os.Stat(filepath.Join(w.dir, w.name+".pack"))
		if errStat != nil {
			return nil, errStat
		}
		if info.Size() < w.size {
			return nil, errCorrupt
		}
	}
	return w, nil
}

func (s *Store) reader() *packReader { return &packReader{dir: s.dir, keys: s.keys} }

func (s *Store) locations() string {
	if s.version == 1 {
		return "archive_blocks"
	}
	return "archive_blocks JOIN archive_packs USING(pack_id)"
}

func (s *Store) packColumn() string {
	if s.version == 1 {
		return "pack"
	}
	return "pack_id"
}

// Appends and compaction visit packs sequentially. Resolve each UUID only
// once per pack per transaction, including when a write rotates the file.
func (s *Store) packRef(ctx context.Context, tx *sql.Tx, w *packWriter, name string) (any, error) {
	if s.version == 1 {
		return name, nil
	}
	if w.resolved != name {
		if _, err := tx.ExecContext(ctx, "INSERT INTO archive_packs(pack) VALUES(?) ON CONFLICT(pack) DO NOTHING", name); err != nil {
			return nil, err
		}
		if err := tx.QueryRowContext(ctx, "SELECT pack_id FROM archive_packs WHERE pack=?", name).Scan(&w.packID); err != nil {
			return nil, err
		}
		w.resolved = name
	}
	return w.packID, nil
}

func (s *Store) ingest(ctx context.Context, frames [][]byte) error {
	if len(frames) == 0 || len(frames) > 64 {
		return errInvalid
	}
	packets := make([]packet, 0, len(frames))
	total := 0
	for _, frame := range frames {
		p, err := s.keys.decodePacket(frame)
		if err != nil {
			return err
		}
		for _, block := range p.Blocks {
			total += len(block)
		}
		if total > maxFrame && len(frames) > 1 {
			n := len(frames) / 2
			if err = s.ingest(ctx, frames[:n]); err != nil {
				return err
			}
			return s.ingest(ctx, frames[n:])
		}
		packets = append(packets, p)
	}
	if err := s.space.check(int64(total) + 2<<20); err != nil {
		return err
	}
	return s.transaction(ctx, func(tx *sql.Tx) error {
		writer, err := s.writer(ctx, tx)
		if err != nil {
			return err
		}
		ready, err := s.uncommitted(ctx, tx, packets)
		if err != nil || len(ready) == 0 {
			return err
		}
		ids, err := s.persist(ctx, tx, writer, ready)
		if err != nil {
			return err
		}
		for _, p := range ready {
			if err = s.metadata(ctx, tx, p.Event, ids); err != nil {
				return err
			}
		}
		return nil
	})
}

// A crash between SQL commit and journal checkpoint replays a prefix.
// Check exact event identity before accepting a duplicate.
func (s *Store) uncommitted(ctx context.Context, tx *sql.Tx, packets []packet) ([]packet, error) {
	stmt, err := tx.PrepareContext(ctx, "SELECT EXISTS(SELECT 1 FROM archive_deletions WHERE id=?),(SELECT meta FROM archive_events WHERE id=?)")
	if err != nil {
		return nil, err
	}
	defer stmt.Close()
	seen := make(map[string][]byte)
	var ready []packet
	for _, p := range packets {
		var deleted bool
		var frame []byte
		if err = stmt.QueryRowContext(ctx, p.Event.Turn, p.Event.ID).Scan(&deleted, &frame); err != nil {
			return nil, err
		}
		if deleted {
			continue
		}
		raw, errMarshal := json.Marshal(p.Event)
		if errMarshal != nil {
			return nil, errMarshal
		}
		previous := seen[p.Event.ID]
		if frame != nil {
			previous, err = s.keys.open("event"+p.Event.ID, frame)
			if err != nil {
				return nil, err
			}
		}
		if previous != nil {
			if !bytes.Equal(raw, previous) {
				return nil, errCorrupt
			}
			continue
		}
		seen[p.Event.ID] = raw
		ready = append(ready, p)
	}
	return ready, nil
}

// Insert missing blocks and their compact reachability index. Files are
// flushed before the SQL transaction can publish a reference to them.
func (s *Store) persist(ctx context.Context, tx *sql.Tx, w *packWriter, packets []packet) (ids map[ID]int64, err error) {
	all := make(blocks)
	ids = make(map[ID]int64)
	// SQLite rowids start at one. Collect all required IDs before resolving
	// existing rows and inserting new ones in the same transaction.
	const unresolved int64 = 0
	for _, p := range packets {
		if p.Event.Root != "" {
			var root ID
			if err = root.UnmarshalText([]byte(p.Event.Root)); err != nil {
				return nil, err
			}
			ids[root] = unresolved
		}
		for id, data := range p.Blocks {
			if prior, ok := all[id]; ok && !bytes.Equal(prior, data) {
				return nil, errCorrupt
			}
			all[id] = data
			ids[id] = unresolved
			node, errNode := unpack(data)
			if errNode != nil {
				return nil, errNode
			}
			for _, child := range node.refs {
				ids[child] = unresolved
			}
		}
	}
	if len(ids) == 0 {
		return ids, nil
	}
	reader := s.reader()
	defer func() { err = errors.Join(err, reader.close(), w.close()) }()
	lookup, err := tx.PrepareContext(ctx, "SELECT block_id,pack,pos,frame_bytes,plain_bytes FROM "+s.locations()+" WHERE digest=?")
	if err != nil {
		return nil, err
	}
	defer lookup.Close()
	for id := range ids {
		var key int64
		var loc location
		err = lookup.QueryRowContext(ctx, id[:]).Scan(&key, &loc.pack, &loc.offset, &loc.size, &loc.plain)
		if errors.Is(err, sql.ErrNoRows) {
			if _, ok := all[id]; !ok {
				return nil, errors.New("archive dependency missing")
			}
			continue
		}
		if err != nil {
			return nil, err
		}
		ids[id] = key
		if incoming, ok := all[id]; ok {
			old, errOld := reader.read(id, loc)
			if errOld != nil {
				return nil, errOld
			}
			if !bytes.Equal(old, incoming) {
				return nil, errCorrupt
			}
			delete(all, id)
		}
	}
	if len(all) == 0 {
		return ids, nil
	}
	insert, err := tx.PrepareContext(ctx, "INSERT INTO archive_blocks(digest,kind,"+s.packColumn()+",pos,frame_bytes,plain_bytes,key_version) VALUES(?,?,?,?,?,?,?)")
	if err != nil {
		return nil, err
	}
	defer insert.Close()
	edge, err := tx.PrepareContext(ctx, "INSERT OR IGNORE INTO archive_edges(parent,child) VALUES(?,?)")
	if err != nil {
		return nil, err
	}
	defer edge.Close()
	for id, data := range all {
		loc, errWrite := w.append(id, data)
		if errWrite != nil {
			return nil, errWrite
		}
		ref, errRef := s.packRef(ctx, tx, w, loc.pack)
		if errRef != nil {
			return nil, errRef
		}
		result, errInsert := insert.ExecContext(ctx, id[:], data[0], ref, loc.offset, loc.size, loc.plain, s.keys.current)
		if errInsert != nil {
			return nil, errInsert
		}
		if ids[id], err = result.LastInsertId(); err != nil {
			return nil, err
		}
	}
	if err = w.close(); err != nil {
		return nil, err
	}
	for id, data := range all {
		node, errNode := unpack(data)
		if errNode != nil {
			return nil, errNode
		}
		for _, child := range node.refs {
			if _, err = edge.ExecContext(ctx, ids[id], ids[child]); err != nil {
				return nil, err
			}
		}
	}
	_, err = tx.ExecContext(ctx, "UPDATE archive_state SET active_pack=?,pack_size=?", w.name, w.size)
	return ids, err
}

func (s *Store) metadata(ctx context.Context, tx *sql.Tx, e event, ids map[ID]int64) error {
	raw, err := json.Marshal(e)
	if err != nil {
		return err
	}
	meta, err := s.keys.seal("event"+e.ID, raw)
	if err != nil {
		return err
	}
	if e.Kind == clientRequest || e.Kind == t3Thread {
		if _, err = tx.ExecContext(ctx, "INSERT INTO archive_turns(id,started_us,route,transport) VALUES(?,?,?,?)", e.Turn, e.Time.UnixMicro(), e.Route, e.Transport); err != nil {
			return err
		}
	}
	var root any
	if e.Root != "" {
		var id ID
		if err = id.UnmarshalText([]byte(e.Root)); err != nil {
			return err
		}
		if ids[id] == 0 {
			return errCorrupt
		}
		root = ids[id]
	}
	gaps := 0
	if e.Kind == gap || e.Outcome == "interrupted" {
		gaps = 1
	}
	state := ""
	if e.Kind == finish {
		state = e.Outcome
	}
	var turnID int64
	err = tx.QueryRowContext(ctx, `UPDATE archive_turns SET last_seq=?,written=max(written,?),
        session_id=coalesce(session_id,nullif(?,'')),parent_session=coalesce(parent_session,nullif(?,'')),
        previous_response=coalesce(nullif(?,''),previous_response),response_id=coalesce(nullif(?,''),response_id),
        state=coalesce(nullif(?,''),state),gaps=gaps+?,redactions=redactions+?
        WHERE id=? AND last_seq=? AND (state='open' OR ?='usage') RETURNING turn_id`,
		e.Seq, e.Written, e.Session, e.Parent, e.Previous, e.Response, state, gaps, e.Redactions, e.Turn, e.Seq-1, e.Kind).Scan(&turnID)
	if err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, "INSERT INTO archive_events(turn_id,seq,id,root,key_version,meta) VALUES(?,?,?,?,?,?)", turnID, e.Seq, e.ID, root, s.keys.current, meta); err != nil {
		return err
	}
	if e.Kind == accounting {
		var counts [10]any
		if u := e.Usage; u != nil {
			counts = [10]any{u.SchemaVersion, string(u.Quality), u.Input.TotalTokens, u.Input.UncachedTokens, u.Input.CacheReadTokens, u.Input.CacheWriteTokens, u.Output.TotalTokens, u.Output.ReasoningTokens, u.UnclassifiedTokens, u.TotalTokens}
		}
		args := []any{e.Started.UnixMicro(), e.Execution, turnID, e.Provider, e.Model, e.Outcome, e.Status, e.Streaming, e.UsageSource}
		_, err = tx.ExecContext(ctx, "INSERT INTO archive_executions VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)", append(args, counts[:]...)...)
	}
	return err
}
