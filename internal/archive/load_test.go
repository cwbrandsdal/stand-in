package archive

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

func BenchmarkRequestScan(b *testing.B) {
	for _, n := range []int{512, 2160} {
		body := mustJSON(b, map[string]any{"messages": syntheticHistory(n)})
		b.Run(fmt.Sprintf("messages-%d", n), func(b *testing.B) {
			r := Fixture(b)
			req := FixtureRequest(b.Context(), r)
			b.SetBytes(int64(len(body)))
			b.ReportAllocs()
			for b.Loop() {
				turn, err := r.Begin(req, "/v1/messages", "http", body)
				if err != nil {
					b.Fatal(err)
				}
				turn.Finish(200, false)
			}
		})
	}
}

// TestOfferedLoad runs against synthetic payloads only. It measures work added
// by the archive before a mock first byte, separate from any provider latency.
func TestOfferedLoad(t *testing.T) {
	if os.Getenv("STANDIN_ARCHIVE_LOAD") != "1" {
		t.Skip("set STANDIN_ARCHIVE_LOAD=1 for the paced load test")
	}
	const turns = 120
	history := syntheticHistory(2160)
	raw := mustJSON(t, map[string]any{"messages": history, "model": "fixture"})
	base := mustJSON(t, map[string]any{"messages": history[:512], "model": "fixture"})
	run := func(name string, enabled bool, body []byte, offset int) {
		t.Helper()
		r := Fixture(t)
		req := FixtureRequest(t.Context(), r)
		var store *Store
		if enabled {
			store = testStore(t, r.keys)
			space := &diskBudget{root: store.dir, limit: 32 << 30, reserve: 8 << 20}
			store.space = space
			r.queue.space = space
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		if enabled {
			go func() { done <- r.queue.ship(ctx, store, true) }()
		}
		sample := make([]time.Duration, turns)
		input := make([]time.Duration, turns)
		output := make([]time.Duration, turns)
		var wg sync.WaitGroup
		var peak uint64
		var stats runtime.MemStats
		start := time.Now()
		ticker := time.NewTicker(time.Second / 30)
		defer ticker.Stop()
		for i := range turns {
			if i > 0 {
				<-ticker.C
			}
			if i%10 == 0 {
				runtime.ReadMemStats(&stats)
				peak = max(peak, stats.HeapAlloc)
			}
			wg.Go(func() {
				at := time.Now()
				p := bytes.Clone(body)
				copy(p[offset:offset+6], fmt.Sprintf("%06d", i))
				if !enabled {
					sample[i] = time.Since(at)
					runtime.KeepAlive(p)
					return
				}
				turn, err := r.Begin(req, "/v1/messages", "http", p)
				if err != nil {
					t.Error(err)
					return
				}
				ctx := turn.Context(t.Context())
				input[i] = time.Since(at)
				id := uuid.NewString()
				StartExecution(ctx, id)
				if err = Provider(ctx, "claude", p, nil, 0); err != nil {
					t.Error(err)
					return
				}
				output[i] = time.Since(at) - input[i]
				for j := range 32 {
					line := []byte(`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"answer "}}` + "\n\n")
					ProviderData(ctx, line, false)
					turn.Delivered(line, len(line), nil, false)
					if j == 0 {
						sample[i] = time.Since(at)
					}
				}
				Report(ctx, usage.Record{RequestID: id, Provider: "claude", Model: "fixture", Stream: true, Detail: usage.Detail{TokenBreakdown: usage.NewIndependentTokenBreakdown(16, 100000, 0, 32, 0, 100048)}})
				turn.Finish(200, false)
			})
		}
		wg.Wait()
		elapsed := time.Since(start)
		cancel()
		if enabled {
			if err := <-done; err != nil && !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
			if err := r.queue.ship(t.Context(), store, false); err != nil {
				t.Fatal(err)
			}
			var count, total int64
			if err := store.db.QueryRowContext(t.Context(), "SELECT count(*),sum(total_tokens) FROM archive_executions").Scan(&count, &total); err != nil || count != turns || total != turns*100048 {
				t.Fatalf("usage count=%d total=%d %v", count, total, err)
			}
			if err := store.Verify(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		if enabled {
			// Keep the cold start in the main result. Show the last three
			// seconds separately to expose bursts while the cache fills.
			warm := slices.Clone(sample[turns/4:])
			slices.Sort(warm)
			t.Logf("first turn=%s first 10 inputs=%v last 90 turns p95=%s", sample[0], input[:10], warm[(len(warm)*95+99)/100-1])
		}
		slices.Sort(sample)
		slices.Sort(input)
		slices.Sort(output)
		if enabled {
			t.Logf("before dispatch p95 input=%s provider_including_sync=%s", input[turns*95/100-1], output[turns*95/100-1])
		}
		if r.queue.active != 0 || r.used.Load() != 0 || r.stats.gaps != 0 || enabled && r.stats.turns != turns {
			t.Fatalf("incomplete run active=%d buffered=%d gaps=%d", r.queue.active, r.used.Load(), r.stats.gaps)
		}
		t.Logf("%s bytes=%d rate=%.2f/s p50=%s p95=%s p99=%s heap_sample_max=%d journal=%d backlog_max=%d pending=%d", name, len(body), float64(turns)/elapsed.Seconds(), sample[turns/2-1], sample[turns*95/100-1], sample[turns*99/100], peak, r.queue.total, r.queue.peak, r.queue.pending)
	}
	for _, body := range [][]byte{base, raw} {
		offset := bytes.LastIndex(body, []byte("field=")) + 6
		run("disabled", false, body, offset)
		run("record", true, body, offset)
	}
}

func TestJournalLatency(t *testing.T) {
	if os.Getenv("STANDIN_ARCHIVE_LOAD") != "1" {
		t.Skip("set STANDIN_ARCHIVE_LOAD=1 for a local durable write measurement")
	}
	q := Fixture(t).queue
	sample := make([]time.Duration, 128)
	for i := range sample {
		turn := uuid.NewString()
		at := time.Now()
		if err := q.appendFrame(testEvent(turn, clientRequest, 1), nil, false); err != nil {
			t.Fatal(err)
		}
		if err := q.append(testEvent(turn, finish, 2), nil); err != nil {
			t.Fatal(err)
		}
		sample[i] = time.Since(at)
	}
	slices.Sort(sample)
	t.Logf("two journal frames with one sync p50=%s p95=%s", sample[len(sample)/2], sample[len(sample)*95/100])
}
