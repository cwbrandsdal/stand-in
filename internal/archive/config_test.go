package archive

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

func TestLocalRecorderLifecycle(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "private-archive")
	for name, value := range map[string]string{
		"DOMAIN_KEY": strings.Repeat("12", 32), "KEYS": "1=" + strings.Repeat("34", 32),
		"MODE": "record", "STREAM_POLICY": "buffered", "PAUSE_FILE": filepath.Join(dir, "pause"),
		"EXCLUDE_SESSIONS": "", "DIR": dir, "MIN_FREE_MIB": "1024", "BUFFER_MIB": "64",
		"SPOOL_MIB": "64", "MAX_MIB": "256", "CACHE_MIB": "4", "BODY_MIB": "8",
	} {
		t.Setenv("STANDIN_ARCHIVE_"+name, value)
	}
	client, err := Fingerprint("client", strings.NewReader(TestPrincipal))
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("STANDIN_ARCHIVE_CLIENTS", client)
	if _, err = StartFromEnv(ctx); err == nil {
		t.Fatal("uninitialized recording")
	}
	var out bytes.Buffer
	run := func(args ...string) error {
		out.Reset()
		return Command(ctx, args, strings.NewReader(""), &out)
	}
	if err = run("init"); err != nil {
		t.Fatal(err)
	}
	r, err := StartFromEnv(ctx)
	if err != nil {
		t.Fatal(err)
	}
	req := FixtureRequest(ctx, r)
	body := []byte(`{"messages":[{"content":"only inside encrypted archive"}]}`)
	turn, err := r.Begin(req, "/v1/messages", "http", body)
	if err != nil {
		t.Fatal(err)
	}
	tc := turn.Context(ctx)
	id := uuid.NewString()
	StartExecution(tc, id)
	if err = Provider(tc, "claude", body, nil, 0); err != nil {
		t.Fatal(err)
	}
	Report(tc, usage.Record{RequestID: id, Provider: "claude", Detail: usage.Detail{TokenBreakdown: usage.NewIndependentTokenBreakdown(1, 200, 5, 10, 4, 216)}})
	turn.Finish(200, false)
	if err = run("compact"); err == nil {
		t.Fatal("concurrent compaction allowed")
	}
	if err = r.Close(); err != nil {
		t.Fatal(err)
	}
	for _, command := range []string{"drain", "verify", "stats"} {
		if err = run(command); err != nil {
			t.Fatal(command, err)
		}
	}
	if ojson.GetBytesNoCopy(out.Bytes(), "ReportedTokens").Int() != 216 || ojson.GetBytesNoCopy(out.Bytes(), "Turns").Int() != 1 {
		t.Fatal(out.String())
	}
	t.Setenv("STANDIN_ARCHIVE_KEYS", "1="+strings.Repeat("ab", 32))
	if err = run("stats"); err == nil {
		t.Fatal("accepted a changed encryption key")
	}
	t.Setenv("STANDIN_ARCHIVE_KEYS", "1="+strings.Repeat("34", 32)+",2="+strings.Repeat("56", 32))
	if err = run("compact"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("STANDIN_ARCHIVE_KEYS", "2="+strings.Repeat("56", 32))
	if err = run("verify"); err != nil {
		t.Fatal(err)
	}
	if err = run("export", turn.id); err != nil || !strings.Contains(out.String(), "only inside encrypted archive") {
		t.Fatal("failed export", err)
	}
	if err = run("recent"); err != nil || ojson.GetBytesNoCopy(out.Bytes(), "ID").Str != turn.id || strings.Contains(out.String(), "only inside encrypted archive") {
		t.Fatal("metadata listing", err)
	}
	if err = run("delete-turn", turn.id); err != nil {
		t.Fatal(err)
	}
	if err = run("export", turn.id); err == nil {
		t.Fatal("deleted turn readable")
	}
	if err = filepath.WalkDir(dir, func(path string, e os.DirEntry, err error) error {
		if err != nil || e.IsDir() {
			return err
		}
		data, errRead := os.ReadFile(path)
		if bytes.Contains(data, []byte("only inside encrypted archive")) || bytes.Contains(data, []byte(TestPrincipal)) {
			return errors.New("plaintext persisted")
		}
		return errRead
	}); err != nil {
		t.Fatal(err)
	}
}

func TestMissingArchiveDatabase(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "archive")
	k := testKeys(t)
	s, err := openStore(t.Context(), dir, k, 8, true)
	if err != nil {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	if err = os.Rename(s.path, filepath.Join(filepath.Dir(dir), "backup")); err != nil {
		t.Fatal(err)
	}
	if bad, errOpen := openStore(t.Context(), dir, k, 8, true); errOpen == nil {
		_ = bad.Close()
		t.Fatal("initialized a new database over an existing pack identity")
	}
	if _, err = os.Stat(s.path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("mutated incomplete archive")
	}
}

func TestSpaceAdmission(t *testing.T) {
	r := Fixture(t)
	q := r.queue
	d := &diskBudget{root: q.dir, limit: 1 << 30, reserve: 1 << 60}
	q.space = d
	if err := q.append(testEvent(uuid.NewString(), clientRequest, 1), nil); !errors.Is(err, errFull) || q.pending != 0 {
		t.Fatal("admitted below free-space floor", err)
	}
	d.reserve = 0
	d.limit = 1
	if err := d.check(1); !errors.Is(err, errFull) || !d.blocked.Load() {
		t.Fatal("size limit ignored")
	}
	if err := q.append(testEvent(uuid.NewString(), clientRequest, 1), nil); !errors.Is(err, errFull) {
		t.Fatal("admitted despite blocked writer")
	}
	d.limit = 1 << 30
	if err := d.check(1); err != nil || d.blocked.Load() {
		t.Fatal("did not recover", err)
	}
	if err := q.append(testEvent(uuid.NewString(), clientRequest, 1), nil); err != nil {
		t.Fatal(err)
	}
}

func TestModeAndPause(t *testing.T) {
	t.Setenv("STANDIN_ARCHIVE_MODE", "")
	if r, err := StartFromEnv(t.Context()); r != nil || err != nil {
		t.Fatal("unexpected activation")
	}
	t.Setenv("STANDIN_ARCHIVE_DOMAIN_KEY", strings.Repeat("12", 32))
	t.Setenv("STANDIN_ARCHIVE_KEYS", "1="+strings.Repeat("34", 32))
	t.Setenv("STANDIN_ARCHIVE_MODE", "record")
	t.Setenv("STANDIN_ARCHIVE_CLIENTS", "")
	if _, err := StartFromEnv(t.Context()); err == nil {
		t.Fatal("unscoped capture permitted")
	}
	id, err := Fingerprint("client", strings.NewReader(TestPrincipal))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	pause := filepath.Join(dir, "pause")
	t.Setenv("STANDIN_ARCHIVE_CLIENTS", id)
	t.Setenv("STANDIN_ARCHIVE_PAUSE_FILE", pause)
	t.Setenv("STANDIN_ARCHIVE_MODE", "measure")
	t.Setenv("STANDIN_ARCHIVE_EXCLUDE_SESSIONS", "")
	r, err := StartFromEnv(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	req := FixtureRequest(t.Context(), r)
	if !r.Eligible(req) || r.queue != nil {
		t.Fatal("unexpected measure mode")
	}
	body := []byte(`{"messages":[{"role":"user","content":"abc"}]}`)
	for range 2 {
		turn, errStart := r.Begin(req, "/v1/messages", "http", body)
		if errStart != nil {
			t.Fatal(errStart)
		}
		turn.Finish(200, false)
	}
	if r.stats.turns != 2 || r.stats.uniqueText != 3 {
		t.Fatal("unexpected aggregate counters")
	}
	if err = os.WriteFile(pause, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if r.Eligible(req) {
		t.Fatal("pause ignored")
	}
}
