package archive

import (
	"bytes"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

// TestStoreCapacity measures the local writer independently from request
// parsing. The offline queue gives each run the same batch boundaries.
func TestStoreCapacity(t *testing.T) {
	if os.Getenv("STANDIN_ARCHIVE_LOAD") != "1" {
		t.Skip("set STANDIN_ARCHIVE_LOAD=1 for the synthetic storage report")
	}
	runCapacity(t, 320, 512, 100000)
}

// Exercise aggregate counts beyond uint32 with a near-maximum context.
// The usage numbers are synthetic provider reports, never local tokenization.
func TestBillionTokenAccounting(t *testing.T) {
	if os.Getenv("STANDIN_ARCHIVE_SCALE") != "1" {
		t.Skip("set STANDIN_ARCHIVE_SCALE=1 for the 5,000-turn replay")
	}
	runCapacity(t, 5000, 2160, 980000)
}

func runCapacity(t *testing.T, turns, messages int, cached int64) {
	t.Helper()
	ctx := t.Context()
	r := Fixture(t)
	s := testStore(t, r.keys)
	req := FixtureRequest(ctx, r)
	body := mustJSON(t, map[string]any{"messages": syntheticHistory(messages), "model": "fixture"})
	offset := bytes.LastIndex(body, []byte("field=")) + 6
	total := cached + 16 + 128
	usagePerTurn := usage.NewIndependentTokenBreakdown(16, cached, 0, 128, 0, total)
	captureStart := time.Now()
	var last string
	for i := range turns {
		copy(body[offset:offset+6], fmt.Sprintf("%06d", i))
		req.Header.Set("X-Claude-Code-Session-Id", fmt.Sprintf("session-%d", i%10))
		turn, err := r.Begin(req, "/v1/messages", "http", body)
		if err != nil {
			t.Fatal(err)
		}
		last = turn.id
		tc := turn.Context(ctx)
		id := uuid.NewString()
		StartExecution(tc, id)
		if err = Provider(tc, "claude", body, nil, 0); err != nil {
			t.Fatal(err)
		}
		for j := range 128 {
			line := []byte(fmt.Sprintf("data: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"turn %d word %d \"}}\n\n", i, j))
			ProviderData(tc, line, false)
			turn.Delivered(line, len(line), nil, false)
		}
		Report(tc, usage.Record{RequestID: id, Provider: "claude", Model: "fixture", Stream: true, Detail: usage.Detail{TokenBreakdown: usagePerTurn}})
		turn.Finish(200, false)
		if (i+1)%1000 == 0 {
			t.Logf("journaled %d turns in %s", i+1, time.Since(captureStart))
		}
	}
	spoolBytes := r.queue.bytes
	start := time.Now()
	var records, batches int
	for {
		n, err := r.queue.drainOnce(func(batch [][]byte) error { return s.ingest(ctx, batch) })
		if err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			break
		}
		batches++
		records += n
	}
	elapsed := time.Since(start)
	if records != 6*turns || r.stats.gaps != 0 || r.used.Load() != 0 || r.queue.pending != 0 || r.stats.tokens != int64(turns)*total {
		t.Fatal("incomplete recording", records, r.stats.gaps, r.used.Load())
	}
	reportStorage(t, s, turns, int64(turns)*total)
	var exported bytes.Buffer
	at := time.Now()
	if err := s.Export(ctx, last, &exported); err != nil {
		t.Fatal(err)
	}
	reading := time.Since(at)
	if err := s.Verify(ctx); err != nil {
		t.Fatal(err)
	}
	t.Logf("turns=%d events=%d batches=%d client_input=%d provider_input=%d journal=%d ingest=%s rate=%.1f/s export=%s", turns, records, batches, r.stats.incoming, r.stats.providerOut, spoolBytes, elapsed, float64(turns)/elapsed.Seconds(), reading)
}

func reportStorage(t *testing.T, s *Store, turns int, expected int64) {
	t.Helper()
	ctx := t.Context()
	var blocks, pack, db, stored, tokens int64
	if err := s.db.QueryRowContext(ctx, "SELECT count(*),sum(frame_bytes) FROM archive_blocks").Scan(&blocks, &pack); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRowContext(ctx, "SELECT page_count*page_size FROM pragma_page_count,pragma_page_size").Scan(&db); err != nil {
		t.Fatal(err)
	}
	if err := s.db.QueryRowContext(ctx, "SELECT count(*),sum(total_tokens) FROM archive_executions").Scan(&stored, &tokens); err != nil || stored != int64(turns) || tokens != expected {
		t.Fatal(err, stored, tokens)
	}
	var stats bytes.Buffer
	if err := s.Stats(ctx, &stats); err != nil || ojson.GetBytesNoCopy(stats.Bytes(), "ReportedTokens").Int() != expected || ojson.GetBytesNoCopy(stats.Bytes(), "Gaps").Int() != 0 {
		t.Fatal("inconsistent CLI statistics", err)
	}
	t.Logf("blocks=%d pack=%d db=%d tokens=%d", blocks, pack, db, tokens)
}
