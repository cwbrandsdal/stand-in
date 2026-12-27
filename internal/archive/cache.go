package archive

import (
	"runtime"
	"sync"
)

const fingerprintPage = 64 << 10

// An exact page hash plus range identifies all bytes of an item wholly
// inside it. Moving or editing a page falls back to a full item fingerprint.
type memoKey struct {
	id     ID
	offset int
}

// This fingerprint is only a local lookup key. Use independent ranges for
// large inputs so a full history scan can use more than one core. The block
// IDs used in the journal and database never depend on available CPUs.
func (b *builder) payloadDigest(p []byte) ID {
	k := b.keys
	b.pages = nil
	if len(p) < 512<<10 || runtime.GOMAXPROCS(0) < 2 {
		return k.digest("payload", p)
	}
	b.pages = make([]ID, (len(p)+fingerprintPage-1)/fingerprintPage)
	var wg sync.WaitGroup
	for i := range 4 {
		run := func() {
			for j := i; j < len(b.pages); j += 4 {
				lo := j * fingerprintPage
				b.pages[j] = k.digest("range", p[lo:min(lo+fingerprintPage, len(p))])
			}
		}
		if i == 3 {
			run()
		} else {
			wg.Go(run)
		}
	}
	wg.Wait()
	parts := make([]byte, 0, len(b.pages)*32)
	for _, id := range b.pages {
		parts = append(parts, id[:]...)
	}
	return k.digest("payload-ranges", parts)
}

// This cache contains keyed fingerprints and immutable IDs, never raw input.
// Only publish entries after their blocks have a prior position in the journal.
// Two bounded generations keep recent branches without a lock per LRU move.
type memo struct {
	mu               sync.RWMutex
	recent, previous map[memoKey]memoEntry
}

type memoEntry struct {
	root             ID
	size, redactions int
}

func (m *memo) get(id memoKey, size int) (memoEntry, bool) {
	m.mu.RLock()
	entry, ok := m.recent[id]
	if !ok {
		entry, ok = m.previous[id]
	}
	m.mu.RUnlock()
	return entry, ok && entry.size == size
}

func (b *builder) remember(id memoKey, root ID, size, redactions int) {
	if b.err != nil || b.memo == nil || len(b.staged) >= indexLimit/2 {
		return
	}
	if b.staged == nil {
		b.staged = make(map[memoKey]memoEntry)
	}
	b.staged[id] = memoEntry{root, size, redactions}
}

func (b *builder) publish() {
	if b == nil || b.memo == nil || b.err != nil || len(b.staged) == 0 {
		return
	}
	m := b.memo
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.recent == nil || len(m.recent)+len(b.staged) > indexLimit/2 {
		m.previous = m.recent
		m.recent = make(map[memoKey]memoEntry)
	}
	for id, entry := range b.staged {
		m.recent[id] = entry
	}
}

func (r *Recorder) builder(n int) *builder {
	b := newBuilder(r.keys)
	b.memo = &r.memo
	b.owner = r
	// Allow for decoding and the temporary packet, in addition to the
	// actual block bytes charged in put. The caller owns the original input.
	if n > r.maxBody || !b.charge(2*n) {
		b.err = errLimit
	}
	return b
}
