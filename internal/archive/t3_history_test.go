package archive

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
)

func sampleHistory() t3Snapshot {
	at := time.Date(2026, 10, 1, 20, 30, 0, 0, time.UTC)
	body := strings.Repeat("shared words æøå 世界\n", 300)
	secret := "Authorization: Bearer sample-value-for-omission"
	n := 3
	return t3Snapshot{Version: 1, EnvironmentID: "private-env-id", Environment: "test", ThreadID: "private-thread-id", ProjectID: "private-project",
		Archived: true, Title: "generated test", Model: "some-model", Created: at, Updated: at.Add(time.Minute), Count: &n,
		Messages: []t3Message{
			{Position: 0, Item: "item-original", Message: "message-original", Run: "run-original", Type: "user_message", Text: &body, Updated: at},
			{Position: 8, Item: "item-second", Type: "assistant_message", Text: &body, Updated: at.Add(time.Second), Executed: "actual-model"},
			{Position: 15, Item: "item-third", Type: "assistant_message", Text: &secret, Updated: at.Add(2 * time.Second)},
		}}
}

func runHistory(t *testing.T, s *Store, check bool, input ...t3Snapshot) t3Report {
	t.Helper()
	var in, out bytes.Buffer
	for _, snap := range input {
		if err := json.NewEncoder(&in).Encode(snap); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.t3History(t.Context(), &in, &out, check); err != nil {
		t.Fatal(err)
	}
	var result t3Report
	if err := json.Unmarshal(out.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	return result
}

func TestT3HistoryImport(t *testing.T) {
	k := testKeys(t)
	s := testStore(t, k)
	snap := sampleHistory()
	parsed, err := s.decodeT3(mustJSON(t, snap))
	if err != nil {
		t.Fatal(err)
	}
	turn := s.historyID(parsed.ThreadID)
	got := runHistory(t, s, false, snap)
	if got.Inserted != 1 || got.Archived != 1 || got.User != 1 || got.Assistant != 2 || got.Redactions != 1 {
		t.Fatalf("%+v", got)
	}
	size, err := diskUsage(s.dir)
	if err != nil {
		t.Fatal(err)
	}
	if repeat := runHistory(t, s, false, snap); repeat.Unchanged != 1 || repeat.Inserted != 0 {
		t.Fatal(repeat)
	}
	if now, err := diskUsage(s.dir); err != nil || size != now {
		t.Fatal("replay wrote new pack bytes")
	}
	if replay := runHistory(t, s, true, snap); replay.Checked != 1 {
		t.Fatal(replay)
	}
	var out bytes.Buffer
	if err := s.Export(t.Context(), turn, &out); err != nil {
		t.Fatal(err)
	}
	for _, unwanted := range []string{"private-env-id", "private-thread-id", "private-project", "item-original", "run-original", "message-original", "sample-value-for-omission"} {
		if strings.Contains(out.String(), unwanted) {
			t.Fatal("unscreened value in export")
		}
	}
	parts := bytes.Split(bytes.TrimSpace(out.Bytes()), []byte("\n"))
	if len(parts) != 2 {
		t.Fatal("unexpected import event count")
	}
	for i := range 2 {
		if ojson.GetBytesNoCopy(parts[0], "content.messages."+string(rune('0'+i))+".text").Str != *snap.Messages[0].Text {
			t.Fatal("lost repeated content")
		}
	}
	if ojson.GetBytesNoCopy(parts[0], "event.kind").Str != t3Thread || ojson.GetBytesNoCopy(parts[1], "event.outcome").Str != "imported" ||
		ojson.GetBytesNoCopy(parts[0], "content.messages.2.text").Str != "[omitted: sensitive text]" {
		t.Fatal("replay metadata or omission")
	}
	var turns, execs, blocks int
	if err := s.db.QueryRow("SELECT (SELECT count(*) FROM archive_turns),(SELECT count(*) FROM archive_executions),(SELECT count(*) FROM archive_blocks WHERE kind=1)").Scan(&turns, &execs, &blocks); err != nil || turns != 1 || execs != 0 || blocks != 2 {
		t.Fatalf("counts %d %d %d %v", turns, execs, blocks, err)
	}

	fork := sampleHistory()
	fork.ThreadID = "branch"
	fork.ParentID = snap.ThreadID
	fork.Relationship = "fork"
	for i := range fork.Messages {
		fork.Messages[i].Visibility = "inherited"
		fork.Messages[i].Origin = snap.ThreadID
	}
	if got := runHistory(t, s, false, fork); got.Forks != 1 || got.Inherited != 3 {
		t.Fatal(got)
	}
	var children int
	if err := s.db.QueryRow("SELECT count(*) FROM archive_turns WHERE parent_session=? AND session_id<>?", parsed.ThreadID, parsed.ThreadID).Scan(&children); err != nil || children != 1 {
		t.Fatal("missing fork relationship")
	}
	other := sampleHistory()
	other.EnvironmentID = "elsewhere"
	if got := runHistory(t, s, false, other); got.Inserted != 1 {
		t.Fatal("cross-environment identity collision")
	}
	if err := s.db.QueryRow("SELECT count(*) FROM archive_blocks WHERE kind=1").Scan(&blocks); err != nil || blocks != 2 {
		t.Fatal("identical text stored twice")
	}
	if err := s.Verify(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n, err := s.DeleteTurn(t.Context(), turn); err != nil || n != 1 {
		t.Fatal(err)
	}
	if got := runHistory(t, s, false, snap); got.Deleted != 1 || got.Inserted != 0 {
		t.Fatal("resurrected deleted history")
	}
	if err := s.t3History(t.Context(), bytes.NewReader(mustJSON(t, snap)), &out, true); err == nil {
		t.Fatal("validated deleted thread")
	}
	if err := s.Compact(t.Context(), 0); err != nil {
		t.Fatal(err)
	}
	if got := runHistory(t, s, true, fork, other); got.Checked != 2 {
		t.Fatal(got)
	}
}

func TestT3HistoryAppendAndResume(t *testing.T) {
	s := testStore(t, testKeys(t))
	snap := sampleHistory()
	var out bytes.Buffer
	broken := append(mustJSON(t, snap), '\n', '{')
	if err := s.t3History(t.Context(), bytes.NewReader(broken), &out, false); err == nil || out.Len() != 0 {
		t.Fatal("accepted a partial row")
	}
	empty := sampleHistory()
	empty.ThreadID = "empty"
	empty.Messages = []t3Message{}
	*empty.Count = 0
	if got := runHistory(t, s, false, snap, empty); got.Unchanged != 1 || got.Empty != 1 || got.Inserted != 1 {
		t.Fatal(got)
	}
	update := sampleHistory()
	update.Updated = update.Updated.Add(time.Second)
	text := "one more occurrence"
	update.Messages = append(update.Messages, t3Message{Position: 16, Item: "new", Text: &text, Type: "user_message", Updated: update.Updated})
	*update.Count++
	if err := s.t3History(t.Context(), bytes.NewReader(mustJSON(t, update)), &out, true); err == nil {
		t.Fatal("accepted an unseen message")
	}
	if got := runHistory(t, s, false, update); got.Updated != 1 || got.Messages != 4 {
		t.Fatal(got)
	}
	if err := s.t3History(t.Context(), bytes.NewReader(mustJSON(t, snap)), &out, false); err == nil {
		t.Fatal("accepted stale snapshot")
	}
	changed := sampleHistory()
	changed.Messages = append(changed.Messages, update.Messages[3])
	*changed.Count = 4
	changed.Updated = update.Updated.Add(2 * time.Second)
	changed.Messages[0].Text = &text
	if err := s.t3History(t.Context(), bytes.NewReader(mustJSON(t, changed)), &out, false); err == nil {
		t.Fatal("rewrote an earlier message")
	}
	s.space = &diskBudget{root: filepath.Dir(s.path), limit: 1}
	update.Title = "changed"
	if err := s.t3History(t.Context(), bytes.NewReader(mustJSON(t, update)), &out, false); !errors.Is(err, errFull) {
		t.Fatal(err)
	}
	update.Title = snap.Title
	if got := runHistory(t, s, true, update, empty); got.Checked != 2 {
		t.Fatal("failed update displaced a committed snapshot")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := s.t3History(ctx, bytes.NewReader(mustJSON(t, update)), &out, false); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestT3HistoryRejectsInvalidInput(t *testing.T) {
	s := testStore(t, testKeys(t))
	for _, mutate := range []func(*t3Snapshot){
		func(t *t3Snapshot) { t.Version = 2 },
		func(t *t3Snapshot) { t.Relationship = "subagent" },
		func(t *t3Snapshot) { t.Relationship = "fork" },
		func(t *t3Snapshot) { t.Messages[1].Type = "command" },
		func(t *t3Snapshot) { t.Messages[1].Position = 0 },
		func(t *t3Snapshot) { t.Messages[1].Item = t.Messages[0].Item },
		func(t *t3Snapshot) { t.Messages[2].Text = nil },
		func(t *t3Snapshot) { t.Messages[0].Visibility = "private" },
		func(t *t3Snapshot) { *t.Count = 4 },
		func(t *t3Snapshot) { t.EnvironmentID = "" },
	} {
		snap := sampleHistory()
		mutate(&snap)
		if _, err := s.decodeT3(mustJSON(t, snap)); err == nil {
			t.Fatal("malformed input accepted")
		}
	}
	raw := mustJSON(t, sampleHistory())
	bad := bytes.Replace(raw, []byte("{"), []byte(`{"commandOutput":"unwanted",`), 1)
	if _, err := s.decodeT3(bad); err == nil {
		t.Fatal("unknown fields accepted")
	}
	if _, err := s.decodeT3(append(raw, raw...)); err == nil {
		t.Fatal("accepted trailing input")
	}
}

func TestT3OfflineCLI(t *testing.T) {
	root := filepath.Join(t.TempDir(), "store")
	t.Setenv("STANDIN_ARCHIVE_DOMAIN_KEY", strings.Repeat("01", 32))
	t.Setenv("STANDIN_ARCHIVE_KEYS", "1="+strings.Repeat("02", 32))
	t.Setenv("STANDIN_ARCHIVE_DIR", root)
	t.Setenv("STANDIN_ARCHIVE_MIN_FREE_MIB", "1024")
	input := mustJSON(t, sampleHistory())
	for _, cmd := range []string{"init", "import-t3", "check-t3", "verify", "stats"} {
		var out bytes.Buffer
		if err := Command(t.Context(), []string{cmd}, bytes.NewReader(input), &out); err != nil {
			t.Fatalf("%s: %v", cmd, err)
		}
		if bytes.Contains(out.Bytes(), []byte("private-")) || bytes.Contains(out.Bytes(), []byte("shared words")) {
			t.Fatal("unsafe CLI output")
		}
	}
	keys, err := readKeys()
	if err != nil {
		t.Fatal(err)
	}
	q, err := spoolFromEnv(keys)
	if err != nil {
		t.Fatal(err)
	}
	err = Command(t.Context(), []string{"import-t3"}, bytes.NewReader(input), &bytes.Buffer{})
	if errClose := q.close(); errClose != nil {
		t.Fatal(errClose)
	}
	if err == nil {
		t.Fatal("second writer was accepted")
	}
	if err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		buf, err := os.ReadFile(path)
		for _, plain := range []string{"shared words", "private-thread-id", "sample-value-for-omission", "item-original", "generated test"} {
			if bytes.Contains(buf, []byte(plain)) {
				t.Fatal("plaintext persisted")
			}
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}
