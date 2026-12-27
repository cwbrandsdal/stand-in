package archive

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"reflect"
	"time"
	"unicode/utf8"

	"github.com/MoeForge/moego/json"
	"github.com/google/uuid"
)

const t3Route = "t3/history"

// The adapter exports one complete regular thread per line. Deliberately
// exclude commands, credentials, hidden activity and billing records.
type t3Snapshot struct {
	Version       int         `json:"version"`
	EnvironmentID string      `json:"environmentId"`
	Environment   string      `json:"environment"`
	ThreadID      string      `json:"threadId"`
	ProjectID     string      `json:"projectId,omitempty"`
	ParentID      string      `json:"parentThreadId,omitempty"`
	Relationship  string      `json:"relationshipToParent,omitempty"`
	Title         string      `json:"title"`
	Model         string      `json:"model,omitempty"`
	Archived      bool        `json:"archived"`
	Created       time.Time   `json:"createdAt"`
	Updated       time.Time   `json:"updatedAt"`
	Count         *int        `json:"messageCount"`
	Messages      []t3Message `json:"messages"`
}

type t3Message struct {
	Position   int       `json:"position"`
	Item       string    `json:"itemId"`
	Message    string    `json:"messageId,omitempty"`
	Run        string    `json:"runId,omitempty"`
	Origin     string    `json:"sourceThreadId,omitempty"`
	Visibility string    `json:"visibility,omitempty"`
	Type       string    `json:"type"`
	Updated    time.Time `json:"updatedAt"`
	Requested  string    `json:"requestedModel,omitempty"`
	Executed   string    `json:"executedModel,omitempty"`
	Text       *string   `json:"text"`
}

type t3Report struct {
	Threads, Archived, Empty, Forks, Messages, User, Assistant, Inherited int
	Inserted, Updated, Unchanged, Deleted, Checked, Redactions            int
}

func (s *Store) decodeT3(line []byte) (*t3Snapshot, error) {
	var t t3Snapshot
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.DisallowUnknownFields()
	if !utf8.Valid(line) || !json.Valid(line) || dec.Decode(&t) != nil {
		return nil, errInvalid
	}
	if t.Version != 1 || t.EnvironmentID == "" || t.ThreadID == "" || t.Environment == "" ||
		t.Created.IsZero() || t.Updated.IsZero() || t.Count == nil || t.Messages == nil || *t.Count != len(t.Messages) ||
		t.ParentID == t.ThreadID || (t.Relationship != "" && t.Relationship != "fork") ||
		(t.Relationship == "fork") != (t.ParentID != "") {
		return nil, errInvalid
	}

	// Scope opaque identifiers to the source installation. A fork keeps
	// its own identity and points at the original session where known.
	env := s.keys.identifier("t3/environment", t.EnvironmentID)
	scoped := func(kind, v string) string {
		if v == "" {
			return ""
		}
		return s.keys.identifier("t3/"+kind, env+v)
	}
	t.EnvironmentID = env
	t.ThreadID = scoped("thread", t.ThreadID)
	t.ParentID = scoped("thread", t.ParentID)
	t.ProjectID = scoped("project", t.ProjectID)
	seen := make(map[string]bool, len(t.Messages))
	last := -1
	for i := range t.Messages {
		m := &t.Messages[i]
		if m.Item == "" || m.Text == nil || m.Position <= last || m.Updated.IsZero() ||
			(m.Type != "user_message" && m.Type != "assistant_message") ||
			(m.Visibility != "" && m.Visibility != "local" && m.Visibility != "inherited" && m.Visibility != "synthetic") {
			return nil, errInvalid
		}
		last = m.Position
		m.Origin = scoped("thread", m.Origin)
		source := m.Origin
		if source == "" {
			source = t.ThreadID
		}
		m.Item = s.keys.identifier("t3/item", source+m.Item)
		if seen[m.Item] {
			return nil, errInvalid
		}
		seen[m.Item] = true
		m.Message = scoped("message", m.Message)
		m.Run = scoped("run", m.Run)
	}
	return &t, nil
}

// Use the same turn UUID across retries, appends and deletion tombstones.
// The UUID is an RFC 9562 version 8 value derived from a private digest.
func (s *Store) historyID(session string) string {
	digest := s.keys.digest("t3/turn", []byte(session))
	id := uuid.UUID(digest[:16])
	id[6] = (id[6] & 0x0f) | 0x80
	id[8] = (id[8] & 0x3f) | 0x80
	return id.String()
}

func (s *Store) t3History(ctx context.Context, in io.Reader, out io.Writer, check bool) error {
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 64<<10), 32<<20)
	var report t3Report
	for scanner.Scan() {
		if err := ctx.Err(); err != nil {
			return err
		}
		t, err := s.decodeT3(scanner.Bytes())
		if err != nil {
			return err
		}
		if err = s.importT3(ctx, t, check, &report); err != nil {
			return err
		}
		report.Threads++
		if t.Archived {
			report.Archived++
		}
		if t.ParentID != "" {
			report.Forks++
		}
		if len(t.Messages) == 0 {
			report.Empty++
		}
		for _, m := range t.Messages {
			report.Messages++
			if m.Type == "user_message" {
				report.User++
			} else {
				report.Assistant++
			}
			if m.Visibility == "inherited" {
				report.Inherited++
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	if report.Threads == 0 {
		return errInvalid
	}
	return json.NewEncoder(out).Encode(report)
}

func (s *Store) historyDocument(t *t3Snapshot) (*builder, ID, error) {
	raw, err := json.Marshal(t)
	if err != nil {
		return nil, ID{}, err
	}
	b := newBuilder(s.keys)
	b.history = true
	root := b.document(raw)
	if b.err != nil {
		return nil, ID{}, b.err
	}
	return b, root, nil
}

func (s *Store) importT3(ctx context.Context, t *t3Snapshot, check bool, report *t3Report) error {
	turn := s.historyID(t.ThreadID)
	b, root, err := s.historyDocument(t)
	if err != nil {
		return err
	}
	report.Redactions += b.redactions
	return s.transaction(ctx, func(tx *sql.Tx) error {
		var deleted bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM archive_deletions WHERE id=?)", turn).Scan(&deleted); err != nil {
			return err
		}
		if deleted {
			if check {
				return sql.ErrNoRows
			}
			report.Deleted++
			return nil
		}
		var id, session, state, route string
		var meta, digest []byte
		var seq int
		err := tx.QueryRowContext(ctx, `SELECT t.session_id,t.state,t.route,t.last_seq,e.id,e.meta,b.digest
			FROM archive_turns t LEFT JOIN archive_events e ON e.turn_id=t.turn_id AND e.seq=1
			LEFT JOIN archive_blocks b ON e.root=b.block_id WHERE t.id=?`, turn).
			Scan(&session, &state, &route, &seq, &id, &meta, &digest)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			if check {
				return err
			}
			report.Inserted++
		case err != nil:
			return err
		default:
			old, errRead := s.readEvent(id, meta, digest)
			if errRead != nil || old.Kind != t3Thread || old.Turn != turn || old.Seq != 1 || old.Session != t.ThreadID ||
				session != t.ThreadID || route != t3Route || state != "imported" || seq != 2 {
				return errCorrupt
			}
			if !check && old.Root == root.String() {
				report.Unchanged++
				return nil
			}
			if errRead = s.compareT3(ctx, tx, ID(digest), b, root, t, check); errRead != nil {
				return errRead
			}
			if check {
				report.Checked++
				return audit(ctx, tx, "check-t3", turn, int64(len(t.Messages)))
			}
			// Only a verified extension of the same source can replace this
			// snapshot. The original remains readable until the commit.
			if _, err = tx.ExecContext(ctx, "DELETE FROM archive_turns WHERE id=?", turn); err != nil {
				return err
			}
			report.Updated++
		}

		if err = s.space.check(int64(b.size+len(b.added)*128) + 2<<20); err != nil {
			return err
		}
		writer, err := s.writer(ctx, tx)
		if err != nil {
			return err
		}
		header := event{ID: uuid.NewString(), Turn: turn, Seq: 1, Time: t.Created.UTC(), Kind: t3Thread,
			Session: t.ThreadID, Parent: t.ParentID, Root: root.String(), Route: t3Route, Transport: "import",
			Frames: len(t.Messages), Redactions: b.redactions}
		end := event{ID: uuid.NewString(), Turn: turn, Seq: 2, Time: t.Updated.UTC(), Kind: finish, Outcome: "imported"}
		if header.validate() != nil || end.validate() != nil {
			return errInvalid
		}
		ids, err := s.persist(ctx, tx, writer, []packet{{Event: header, Blocks: b.added}})
		if err != nil {
			return err
		}
		if err = s.metadata(ctx, tx, header, ids); err != nil {
			return err
		}
		if err = s.metadata(ctx, tx, end, ids); err != nil {
			return err
		}
		return audit(ctx, tx, "import-t3", turn, int64(len(t.Messages)))
	})
}

func (s *Store) compareT3(ctx context.Context, tx *sql.Tx, oldRoot ID, b *builder, root ID, source *t3Snapshot, check bool) (err error) {
	r := s.reader()
	defer func() { err = errors.Join(err, r.close()) }()
	prior, err := s.readDocument(ctx, tx, r, oldRoot)
	if err != nil {
		return err
	}
	next, err := reconstruct(b.added.get, root)
	if err != nil {
		return err
	}
	var old, current t3Snapshot
	if json.Unmarshal(prior, &old) != nil || json.Unmarshal(next, &current) != nil {
		return errCorrupt
	}
	if check {
		if oldRoot != root || !reflect.DeepEqual(old, current) || len(old.Messages) != len(source.Messages) {
			return errCorrupt
		}
		// Checking only equal roots would miss a parser that drops text
		// on both paths. Compare with the original visible messages too.
		for i, m := range source.Messages {
			got := old.Messages[i]
			if m.Item != got.Item || m.Position != got.Position || m.Type != got.Type || got.Text == nil {
				return errCorrupt
			}
			if *m.Text != *got.Text && !t3Omission(*m.Text, *got.Text) {
				return errCorrupt
			}
		}
		return nil
	}
	if old.ThreadID != current.ThreadID || old.ParentID != current.ParentID || !old.Created.Equal(current.Created) ||
		current.Updated.Before(old.Updated) || len(old.Messages) > len(current.Messages) {
		return errInvalid
	}
	for i, m := range old.Messages {
		n := current.Messages[i]
		if m.Item != n.Item || m.Type != n.Type || m.Position != n.Position || m.Text == nil || n.Text == nil || *m.Text != *n.Text {
			return errInvalid
		}
	}
	return nil
}

func t3Omission(original, result string) bool {
	if result == "[omitted: sensitive text]" {
		return sensitive(original)
	}
	if result == "[omitted: sensitive attachment]" {
		prefix, data, ok := attachment("text", original)
		return ok && (secretText.Match(data) || signedText.Match(data) || sensitive(prefix))
	}
	return false
}
