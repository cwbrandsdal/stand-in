package archive

import (
	"bytes"
	"context"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

const TestPrincipal = "fixture-authorized"

func FixtureRequest(ctx context.Context, r *Recorder) *http.Request {
	req, _ := http.NewRequestWithContext(usage.WithAPIKey(r.Context(ctx), TestPrincipal), http.MethodPost, "http://localhost/v1/responses", nil)
	return req
}

func Fixture(t testing.TB) *Recorder {
	t.Helper()
	k := testKeys(t)
	dir := t.TempDir()
	q := testSpool(t, filepath.Join(dir, "queue.db"), k)
	return &Recorder{keys: k, queue: q, memory: 128 << 20, maxBody: 16 << 20, pause: filepath.Join(dir, "pause"), clients: map[string]bool{k.identifier("client", TestPrincipal): true}}
}

// FillFixture blocks new recordings without touching the host filesystem.
func (r *Recorder) FillFixture() {
	r.queue.mu.Lock()
	defer r.queue.mu.Unlock()
	r.queue.full = true
}

type TestRecord struct {
	Event   event
	Content []byte
}

// Compare the journal replay against a fresh, isolated SQLite archive.
func (r *Recorder) ReplayFixture(t *testing.T) []TestRecord {
	t.Helper()
	var result []TestRecord
	s := testStore(t, r.keys)
	all := make(blocks)
	turns := make(map[string]bool)
	for {
		n, err := r.queue.drainOnce(func(frames [][]byte) error {
			if errIngest := s.ingest(t.Context(), frames); errIngest != nil {
				return errIngest
			}
			for _, frame := range frames {
				p, errDecode := r.keys.decodePacket(frame)
				if errDecode != nil {
					return errDecode
				}
				for id, raw := range p.Blocks {
					all[id] = raw
				}
				rec := TestRecord{Event: p.Event}
				turns[p.Event.Turn] = true
				if p.Event.Root != "" {
					var root ID
					if errID := root.UnmarshalText([]byte(p.Event.Root)); errID != nil {
						return errID
					}
					var errReplay error
					rec.Content, errReplay = reconstruct(all.get, root)
					if errReplay != nil {
						return errReplay
					}
				}
				result = append(result, rec)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			break
		}
	}
	if err := s.Verify(t.Context()); err != nil {
		t.Fatal(err)
	}
	for turn := range turns {
		var out bytes.Buffer
		if err := s.Export(t.Context(), turn, &out); err != nil {
			t.Fatal(err)
		}
		for line := range bytes.Lines(out.Bytes()) {
			id := ojson.GetBytesNoCopy(line, "event.id").Str
			var found bool
			for _, rec := range result {
				if rec.Event.ID == id {
					found = true
					if rec.Content != nil {
						assertJSON(t, rec.Content, []byte(ojson.GetBytesNoCopy(line, "content").Raw))
					}
					break
				}
			}
			if !found {
				t.Fatal("unknown exported event")
			}
		}
	}
	return result
}
