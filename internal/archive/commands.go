package archive

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"time"

	"github.com/MoeForge/moego/json"
)

func (s *Store) Stats(ctx context.Context, out io.Writer) error {
	var report struct {
		Turns, Open, Gaps, Redactions                                            int64
		Blocks, UniqueBytes, PackBytes, DatabaseBytes, DirectoryBytes, FreeBytes int64
		Executions, UnknownUsage, ReportedTokens                                 int64
		InputTokens, UncachedTokens, CacheReadTokens, CacheWriteTokens           int64
		OutputTokens, ReasoningTokens, UnclassifiedTokens                        int64
	}
	err := s.snapshot(ctx, func(tx *sql.Tx) error {
		if err := tx.QueryRowContext(ctx, `SELECT count(*),count(*) FILTER(WHERE state='open'),coalesce(sum(gaps),0),coalesce(sum(redactions),0) FROM archive_turns`).Scan(&report.Turns, &report.Open, &report.Gaps, &report.Redactions); err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, `SELECT count(*),coalesce(sum(plain_bytes),0),coalesce(sum(frame_bytes),0),
		(SELECT page_count*page_size FROM pragma_page_count,pragma_page_size) FROM archive_blocks`).Scan(&report.Blocks, &report.UniqueBytes, &report.PackBytes, &report.DatabaseBytes); err != nil {
			return err
		}
		return tx.QueryRowContext(ctx, `SELECT count(*),count(*) FILTER(WHERE total_tokens IS NULL),coalesce(sum(total_tokens),0),
		coalesce(sum(input_tokens),0),coalesce(sum(uncached_tokens),0),coalesce(sum(cache_read_tokens),0),coalesce(sum(cache_write_tokens),0),
		coalesce(sum(output_tokens),0),coalesce(sum(reasoning_tokens),0),coalesce(sum(unclassified_tokens),0) FROM archive_executions`).Scan(
			&report.Executions, &report.UnknownUsage, &report.ReportedTokens, &report.InputTokens, &report.UncachedTokens, &report.CacheReadTokens,
			&report.CacheWriteTokens, &report.OutputTokens, &report.ReasoningTokens, &report.UnclassifiedTokens)
	})
	if err != nil {
		return err
	}
	report.DirectoryBytes, err = diskUsage(filepath.Dir(s.path))
	if err != nil {
		return err
	}
	report.FreeBytes, err = diskFree(filepath.Dir(s.path))
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(report)
}

func (s *Store) Recent(ctx context.Context, out io.Writer) error {
	if err := audit(ctx, s.db, "recent", "latest", 0); err != nil {
		return err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id,started_us,coalesce(session_id,''),route,transport,state,gaps
		FROM archive_turns ORDER BY started_us DESC,turn_id DESC LIMIT 50`)
	if err != nil {
		return err
	}
	defer rows.Close()
	enc := json.NewEncoder(out)
	for rows.Next() {
		var item struct {
			ID                               string
			Started                          time.Time
			Session, Route, Transport, State string
			Gaps                             int
		}
		var at int64
		if err = rows.Scan(&item.ID, &at, &item.Session, &item.Route, &item.Transport, &item.State, &item.Gaps); err != nil {
			return err
		}
		item.Started = time.UnixMicro(at).UTC()
		if err = enc.Encode(item); err != nil {
			return err
		}
	}
	return rows.Err()
}

const Help = `stand-in-archive <command>
  init                       create schema and bind an empty pack directory
  stats                      aggregate counts and sizes for this database
  recent                     list the latest 50 turn IDs and metadata
  verify                     check all pack frames and references offline
  migrate                    upgrade the SQLite pack index offline after backup
  import-t3                  import regular T3 thread snapshots from JSONL
  check-t3                   replay and compare snapshots from JSONL
  export TURN_UUID           audited JSONL replay to standard output
  delete SESSION_DIGEST      remove all turns for a keyed session
  delete-turn TURN_UUID      remove one turn, including sessionless turns
  expire RFC3339             delete turns started strictly before a cutoff
  tombstones                 export deletion journal to standard output
  restore-deletions          apply deletion journal from standard input
  compact                    offline mark, sweep and re-encrypt
  drain                      ingest pending records with proxy stopped
  fingerprint client|session read one identifier from standard input`

func Command(ctx context.Context, args []string, in io.Reader, out io.Writer) (err error) {
	if len(args) == 0 || args[0] == "help" || args[0] == "-h" || args[0] == "--help" {
		_, err := fmt.Fprintln(out, Help)
		return err
	}
	name := args[0]
	switch name {
	case "export", "delete", "delete-turn", "expire", "fingerprint":
		if len(args) != 2 {
			return errInvalid
		}
	case "init", "stats", "recent", "verify", "migrate", "tombstones", "restore-deletions", "compact", "drain", "import-t3", "check-t3":
		if len(args) != 1 {
			return errInvalid
		}
	default:
		return errInvalid
	}
	if name == "fingerprint" {
		id, err := Fingerprint(args[1], in)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(out, id)
		return err
	}
	keys, err := readKeys()
	if err != nil {
		return err
	}
	store, err := storeFromEnv(ctx, keys, name == "init")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, store.Close()) }()
	switch name {
	case "verify", "migrate", "drain", "delete", "delete-turn", "expire", "restore-deletions", "compact", "import-t3", "check-t3":
		q, errSpool := spoolFromEnv(keys)
		if errSpool != nil {
			return errSpool
		}
		defer func() { err = errors.Join(err, q.close()) }()
		if name == "drain" {
			return q.ship(ctx, store, false)
		}
		if q.pending != 0 || q.active != 0 {
			return errors.New("drain the archive journal first")
		}
		if name == "compact" {
			if err = q.invalidate(); err != nil {
				return err
			}
		}
	}
	switch name {
	case "init":
		return nil
	case "stats":
		return store.Stats(ctx, out)
	case "recent":
		return store.Recent(ctx, out)
	case "verify":
		return store.Verify(ctx)
	case "migrate":
		return store.migrate(ctx)
	case "import-t3", "check-t3":
		return store.t3History(ctx, in, out, name == "check-t3")
	case "export":
		return store.Export(ctx, args[1], out)
	case "tombstones":
		return store.Tombstones(ctx, out)
	case "restore-deletions":
		return store.RestoreDeletions(ctx, in)
	case "compact":
		return store.Compact(ctx, 24*time.Hour)
	case "delete-turn":
		n, errDelete := store.DeleteTurn(ctx, args[1])
		if errDelete != nil {
			return errDelete
		}
		_, err = fmt.Fprintf(out, "removed %d turns\n", n)
		return err
	case "delete", "expire":
		var before time.Time
		var session string
		if name == "delete" {
			session = args[1]
		} else {
			before, err = time.Parse(time.RFC3339, args[1])
			if err != nil {
				return errInvalid
			}
		}
		n, errDelete := store.Delete(ctx, session, before)
		if errDelete != nil {
			return errDelete
		}
		_, err = fmt.Fprintf(out, "removed %d turns\n", n)
		return err
	}
	return errInvalid
}
