package archive

import (
	"bytes"
	"crypto/rand"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
)

func testEvent(turn, kind string, seq int64) event {
	return event{ID: uuid.NewString(), Turn: turn, Seq: seq, Time: time.Now().UTC(), Kind: kind}
}

func testSpool(t testing.TB, path string, k *Keys) *spool {
	t.Helper()
	q, err := openSpool(path, 128<<20, k)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if errClose := q.close(); errClose != nil {
			t.Error(errClose)
		}
	})
	return q
}

func TestQueueRecovery(t *testing.T) {
	k := testKeys(t)
	path := filepath.Join(t.TempDir(), "queue.db")
	q := testSpool(t, path, k)
	turn := uuid.NewString()
	e := testEvent(turn, clientRequest, 1)
	b := newBuilder(k)
	e.Root = b.document([]byte(`{"input":"never in the plaintext spool"}`)).String()
	if err := q.append(e, b.added); err != nil {
		t.Fatal(err)
	}
	if err := q.invalidate(); err == nil {
		t.Fatal("invalidated with pending writes")
	}
	offline := errors.New("offline")
	if n, err := q.drainOnce(func([][]byte) error { return offline }); n != 0 || !errors.Is(err, offline) {
		t.Fatal("failed commit acknowledged")
	}
	if err := q.close(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(path, "00000000000000000001.wal"))
	if err != nil || bytes.Contains(raw, []byte("never in the plaintext")) {
		t.Fatal("unencrypted spool")
	}
	q = testSpool(t, path, k)
	if q.active != 0 || q.pending != 2 || len(q.known) != len(b.added) {
		t.Fatal("missing recovered data")
	}
	var got []packet
	receive := func(batch [][]byte) error {
		for _, frame := range batch {
			p, errDecode := k.decodePacket(frame)
			if errDecode != nil {
				return errDecode
			}
			got = append(got, p)
		}
		return nil
	}
	if n, errDrain := q.drainOnce(receive); errDrain != nil || n != 1 || q.pending != 1 {
		t.Fatalf("first segment: %d %v", n, errDrain)
	}
	if n, errDrain := q.drainOnce(func([][]byte) error { return offline }); n != 0 || !errors.Is(errDrain, offline) {
		t.Fatal("offline after segment boundary")
	}
	if err = q.close(); err != nil {
		t.Fatal(err)
	}
	q = testSpool(t, path, k)
	if n, errDrain := q.drainOnce(receive); errDrain != nil || n != 1 || q.pending != 0 || q.bytes != 0 {
		t.Fatalf("ack: %d %v", n, errDrain)
	}
	if got[0].Event.ID != e.ID || len(got[0].Blocks) != len(b.added) || got[1].Event.Outcome != "interrupted" || got[1].Event.Seq != 2 {
		t.Fatal("interrupted turn")
	}
	if err = q.close(); err != nil {
		t.Fatal(err)
	}
	q = testSpool(t, path, k)
	e.Turn = uuid.NewString()
	e.ID = uuid.NewString()
	if err = q.append(e, b.added); err != nil {
		t.Fatal(err)
	}
	if err = q.append(testEvent(e.Turn, finish, 2), nil); err != nil {
		t.Fatal(err)
	}
	if _, err = q.drainOnce(receive); err != nil || len(got[2].Blocks) != 0 || got[2].Event.Root != e.Root {
		t.Fatal("rewrote acknowledged blocks after restart")
	}
	if err = q.invalidate(); err != nil || len(q.known) != 0 {
		t.Fatal("reset")
	}
}

func TestQueueReserveAndDomain(t *testing.T) {
	k := testKeys(t)
	path := filepath.Join(t.TempDir(), "queue.db")
	q := testSpool(t, path, k)
	turn := uuid.NewString()
	q.limit = reservePerTurn
	if err := q.append(testEvent(turn, clientRequest, 1), nil); !errors.Is(err, errFull) || q.full {
		t.Fatal("one oversized record blocked an empty spool")
	}
	q.limit = reservePerTurn + 512
	if err := q.append(testEvent(turn, clientRequest, 1), nil); err != nil {
		t.Fatal(err)
	}
	if err := q.append(testEvent(uuid.NewString(), clientRequest, 1), nil); !errors.Is(err, errFull) {
		t.Fatalf("admitted with full queue: %v", err)
	}
	if err := q.append(testEvent(turn, finish, 2), nil); err != nil {
		t.Fatalf("reserved finish: %v", err)
	}
	if err := q.close(); err != nil {
		t.Fatal(err)
	}
	other, err := NewKeys([32]byte{4}, 1, map[uint32][32]byte{1: {2}})
	if err != nil {
		t.Fatal(err)
	}
	if wrong, err := openSpool(path, 128<<20, other); err == nil {
		_ = wrong.close()
		t.Fatal("wrong domain")
	}
}

func TestQueueGroupBarriers(t *testing.T) {
	q := testSpool(t, filepath.Join(t.TempDir(), "spool"), testKeys(t))
	turn := uuid.NewString()
	write := func(kind string, seq int64, barrier bool) {
		t.Helper()
		if err := q.appendFrame(testEvent(turn, kind, seq), nil, barrier); err != nil {
			t.Fatal(err)
		}
	}
	drain := func(want int) {
		t.Helper()
		n, err := q.drainOnce(func([][]byte) error { return nil })
		if n != want || err != nil {
			t.Fatalf("published %d, want %d: %v", n, want, err)
		}
	}
	write(clientRequest, 1, false)
	drain(0)
	write(providerRequest, 2, true)
	write(providerResponse, 3, false)
	drain(2)
	drain(0)
	write(clientOutput, 4, false)
	write(finish, 5, true)
	drain(3)
}

func TestQueueTornTailAndCorruption(t *testing.T) {
	k := testKeys(t)
	path := filepath.Join(t.TempDir(), "spool")
	q := testSpool(t, path, k)
	if err := q.append(testEvent(uuid.NewString(), clientRequest, 1), nil); err != nil {
		t.Fatal(err)
	}
	name, size := q.tail.path, q.tail.size
	if err := q.close(); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(name)
	if err != nil {
		t.Fatal(err)
	}
	truncated := append(header(2, []byte("unfinished")), 'u')
	if err = os.WriteFile(name, append(raw, truncated...), 0600); err != nil {
		t.Fatal(err)
	}
	q = testSpool(t, path, k)
	if info, errStat := os.Stat(name); errStat != nil || info.Size() != size || q.pending != 2 || q.active != 0 {
		t.Fatal("expected a complete original record and interrupted finish")
	}
	if err = q.close(); err != nil {
		t.Fatal(err)
	}
	raw[len(raw)-1] ^= 1
	if err = os.WriteFile(name, raw, 0600); err != nil {
		t.Fatal(err)
	}
	if other, errOpen := openSpool(path, 128<<20, k); !errors.Is(errOpen, errCorrupt) {
		if other != nil {
			_ = other.close()
		}
		t.Fatal("accepted corrupted journal")
	}
}

func TestQueueConcurrentPublish(t *testing.T) {
	q := testSpool(t, filepath.Join(t.TempDir(), "spool"), testKeys(t))
	const writers = 32
	var wg sync.WaitGroup
	for range writers {
		wg.Go(func() {
			turn := uuid.NewString()
			for i, kind := range []string{clientRequest, providerRequest, providerResponse, finish} {
				if err := q.appendFrame(testEvent(turn, kind, int64(i+1)), nil, i%2 == 1); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	drained := 0
	for {
		n, err := q.drainOnce(func([][]byte) error { return nil })
		if err != nil {
			t.Fatal(err)
		}
		drained += n
		if n == 0 {
			select {
			case <-q.wake:
				continue
			case <-done:
				q.mu.Lock()
				left := q.pending
				q.mu.Unlock()
				if left == 0 {
					if drained != 4*writers || len(q.confirmed.open) != 0 {
						t.Fatalf("drained %d records", drained)
					}
					return
				}
			}
		}
	}
}

func TestQueueRotationWithUnflushedPredecessor(t *testing.T) {
	k := testKeys(t)
	path := filepath.Join(t.TempDir(), "spool")
	q := testSpool(t, path, k)
	turn := uuid.NewString()
	if err := q.appendFrame(testEvent(turn, clientRequest, 1), nil, false); err != nil {
		t.Fatal(err)
	}
	data := make([]byte, segmentSize+1)
	if _, err := rand.Read(data); err != nil {
		t.Fatal(err)
	}
	b := newBuilder(k)
	e := testEvent(turn, providerRequest, 2)
	e.Root = b.content(mediaBlock, data).String()
	if err := q.appendFrame(e, b.added, false); err != nil {
		t.Fatal(err)
	}
	if len(q.segments) != 2 || q.tail.durable != 0 {
		t.Fatal("missing rotation or premature publication")
	}
	if n, err := q.drainOnce(func([][]byte) error { return nil }); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if n, err := q.drainOnce(func([][]byte) error { return nil }); err != nil || n != 0 {
		t.Fatal("reclaimed an unflushed tail", n, err)
	}
	if err := q.close(); err != nil {
		t.Fatal(err)
	}
	q = testSpool(t, path, k)
	if n, err := q.drainOnce(func(batch [][]byte) error {
		p, errDecode := k.decodePacket(batch[0])
		if errDecode != nil || p.Event.ID != e.ID || len(p.Blocks) != len(b.added) {
			return errCorrupt
		}
		return nil
	}); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if q.pending != 1 || q.active != 0 {
		t.Fatal("lost interruption marker")
	}
}
