package archive

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	log "github.com/sirupsen/logrus"
)

func env(name string) string { return strings.TrimSpace(os.Getenv("STANDIN_ARCHIVE_" + name)) }

func readKeys() (*Keys, error) {
	var domain [32]byte
	if v, err := hex.DecodeString(env("DOMAIN_KEY")); err != nil || len(v) != 32 {
		return nil, errors.New("invalid archive domain key")
	} else {
		domain = [32]byte(v)
	}
	versions := make(map[uint32][32]byte)
	var current uint32
	for _, pair := range strings.Split(env("KEYS"), ",") {
		name, raw, _ := strings.Cut(pair, "=")
		version, err := strconv.ParseUint(name, 10, 32)
		value, errKey := hex.DecodeString(raw)
		if err != nil || version == 0 || errKey != nil || len(value) != 32 {
			return nil, errors.New("invalid archive encryption keyring")
		}
		if _, ok := versions[uint32(version)]; ok {
			return nil, errors.New("duplicate archive key version")
		}
		versions[uint32(version)] = [32]byte(value)
		current = max(current, uint32(version))
	}
	return NewKeys(domain, current, versions)
}

func mib(name string, fallback, low, high int64) (int64, error) {
	value := env(name)
	if value == "" {
		return fallback << 20, nil
	}
	n, err := strconv.ParseInt(value, 10, 64)
	if err != nil || n < low || n > high {
		return 0, fmt.Errorf("invalid archive %s", name)
	}
	return n << 20, nil
}

func spoolFromEnv(keys *Keys) (*spool, error) {
	capacity, err := mib("SPOOL_MIB", 1024, 64, 1<<30)
	if err != nil {
		return nil, err
	}
	return openSpool(filepath.Join(env("DIR"), "spool"), capacity, keys)
}

func storeFromEnv(ctx context.Context, keys *Keys, create bool) (*Store, error) {
	cache, err := mib("CACHE_MIB", 16, 2, 1024)
	if err != nil {
		return nil, err
	}
	maximum, err := mib("MAX_MIB", 32768, 256, 1<<30)
	if err != nil {
		return nil, err
	}
	reserve, err := mib("MIN_FREE_MIB", 20480, 1024, 1<<30)
	if err != nil {
		return nil, err
	}
	store, err := openStore(ctx, env("DIR"), keys, cache>>20, create)
	if err != nil {
		return nil, err
	}
	store.space = &diskBudget{root: env("DIR"), limit: maximum, reserve: reserve}
	return store, nil
}

type Recorder struct {
	memo    memo
	keys    *Keys
	clients map[string]bool
	private map[string]bool
	pause   string
	queue   *spool
	store   *Store
	memory  int64
	used    atomic.Int64
	maxBody int
	broken  atomic.Bool
	cancel  context.CancelFunc
	done    chan struct{}
	stats   counters
}

func (r *Recorder) BodyLimit() int64 { return int64(r.maxBody) }

type counters struct {
	mu                                                                              sync.Mutex
	known                                                                           map[ID]uint32
	turns, requests, streams, executions, tokens, gaps, redactions                  int64
	skipped, interrupted                                                            int64
	incoming, outgoing, providerIn, providerOut, uniqueText, uniqueMedia, encrypted int64
}

func (r *Recorder) noteCapacityLoss(started bool) {
	c := &r.stats
	c.mu.Lock()
	first := c.skipped+c.interrupted == 0
	if started {
		c.interrupted++
	} else {
		c.skipped++
	}
	c.mu.Unlock()
	if first {
		log.WithField("operation", "conversation_archive").Warn("archive: storage full, continuing proxy traffic without complete recording")
	}
}

func (r *Recorder) observe(e event, added blocks) {
	c := &r.stats
	c.mu.Lock()
	defer c.mu.Unlock()
	switch e.Kind {
	case clientRequest:
		c.turns++
		c.incoming += e.Bytes
	case clientEvents:
		c.incoming += e.Bytes
	case clientOutput:
		c.outgoing += e.Written
	case providerRequest:
		c.requests++
		c.providerOut += e.Bytes
	case providerResponse:
		c.providerIn += e.Bytes
	case accounting:
		c.executions++
		if e.Streaming {
			c.streams++
		}
		if e.Usage != nil {
			c.tokens += e.Usage.TotalTokens
		}
	case gap:
		c.gaps++
	}
	c.redactions += int64(e.Redactions)
	if r.queue != nil {
		return
	}
	if c.known == nil {
		c.known = make(map[ID]uint32)
	}
	for id, data := range added {
		if _, ok := c.known[id]; ok {
			continue
		}
		if len(c.known) >= indexLimit {
			clear(c.known)
		}
		c.known[id] = uint32(len(data))
		if data[0] == textBlock {
			c.uniqueText += int64(len(data) - 2)
		}
		if data[0] == mediaBlock {
			c.uniqueMedia += int64(len(data) - 2)
		}
		if frame, err := r.keys.seal("block"+id.String(), data); err == nil {
			c.encrypted += int64(len(frame) + 36)
		}
	}
}

func (r *Recorder) report() {
	c := &r.stats
	c.mu.Lock()
	fields := log.Fields{"operation": "conversation_archive", "turns": c.turns, "provider_requests": c.requests, "executions": c.executions, "streams": c.streams, "tokens": c.tokens,
		"gaps": c.gaps, "redactions": c.redactions, "client_in": c.incoming, "client_out": c.outgoing, "provider_in": c.providerIn, "provider_out": c.providerOut, "buffered_bytes": r.used.Load()}
	if r.queue == nil {
		fields["unique_text_bytes"] = c.uniqueText
		fields["unique_media_bytes"] = c.uniqueMedia
		fields["estimated_pack_bytes"] = c.encrypted
	} else {
		fields["archive_skipped"] = c.skipped
		fields["archive_interrupted"] = c.interrupted
	}
	c.mu.Unlock()
	if r.queue != nil {
		r.queue.mu.Lock()
		fields["queue_bytes"] = r.queue.bytes
		fields["queue_high_water_bytes"] = r.queue.peak
		fields["journal_written_bytes"] = r.queue.total
		fields["queue_records"] = r.queue.pending
		fields["active_turns"] = r.queue.active
		fields["archive_blocked"] = r.queue.atCapacityLocked()
		fields["journal_broken"] = r.queue.broken != nil
		r.queue.mu.Unlock()
		if r.store != nil {
			fields["archive_bytes"] = r.store.space.bytes.Load()
		}
	}
	log.WithFields(fields).Info("archive: aggregate counters")
}

func StartFromEnv(ctx context.Context) (*Recorder, error) {
	mode := env("MODE")
	if mode == "" || mode == "off" {
		return nil, nil
	}
	if mode != "measure" && mode != "record" {
		return nil, errors.New("archive mode must be off, measure or record")
	}
	keys, err := readKeys()
	if err != nil {
		return nil, err
	}
	r := &Recorder{keys: keys, clients: make(map[string]bool), private: make(map[string]bool), pause: env("PAUSE_FILE"), done: make(chan struct{})}
	for name, values := range map[string]map[string]bool{"CLIENTS": r.clients, "EXCLUDE_SESSIONS": r.private} {
		for _, value := range strings.Split(env(name), ",") {
			v := strings.TrimSpace(value)
			if v == "" {
				continue
			}
			var id ID
			if id.UnmarshalText([]byte(v)) != nil {
				return nil, errors.New("invalid archive selector")
			}
			values[id.String()] = true
		}
	}
	if len(r.clients) == 0 || !filepath.IsAbs(r.pause) {
		return nil, errors.New("archive requires explicit clients and an absolute pause file path")
	}
	if r.memory, err = mib("BUFFER_MIB", 128, 8, 16384); err != nil {
		return nil, err
	}
	maxBody, err := mib("BODY_MIB", 16, 1, 32)
	if err != nil || maxBody > r.memory/2 {
		return nil, errors.New("invalid archive body budget")
	}
	r.maxBody = int(maxBody)
	if mode == "record" {
		if env("STREAM_POLICY") != "buffered" {
			return nil, errors.New("archive requires explicit buffered stream policy")
		}
		if err = r.openStorage(ctx); err != nil {
			if storageCapacityError(err, env("DIR")) {
				log.WithFields(log.Fields{"operation": "conversation_archive", "archive_blocked": true}).Error("archive: no space to open storage, proxy running without recording until restart")
				return nil, nil
			}
			return nil, err
		}
	}
	// Decide before publishing the recorder. Only an explicitly requested
	// upgrade of a drained store can defer its first journal delivery.
	upgrade := r.store != nil && r.store.version == 1 && env("MIGRATE_ON_START") == "1"
	if upgrade && (r.queue.pending != 0 || r.queue.active != 0) {
		log.WithField("operation", "conversation_archive").Warn("archive: migration skipped, recovering existing journal first")
		upgrade = false
	}
	run, cancel := context.WithCancel(ctx)
	r.cancel = cancel
	go func() {
		defer close(r.done)
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		var workers sync.WaitGroup
		if r.store != nil {
			workers.Go(func() {
				if upgrade {
					r.store.upgradeBeforeDelivery(run, r.queue.limit)
				}
				_ = r.queue.ship(run, r.store, true)
			})
		}
		for {
			select {
			case <-run.Done():
				workers.Wait()
				return
			case <-ticker.C:
				r.report()
			}
		}
	}()
	return r, nil
}

func (r *Recorder) openStorage(ctx context.Context) error {
	store, err := storeFromEnv(ctx, r.keys, false)
	if err != nil {
		return err
	}
	// Keep the worker alive at the high-water mark, even with an empty
	// journal. It will recheck space before admitting new recordings.
	if err = store.space.check(2 << 20); err != nil && !capacityError(err) {
		return errors.Join(err, store.Close())
	}
	q, err := spoolFromEnv(r.keys)
	if err != nil {
		return errors.Join(err, store.Close())
	}
	q.space = store.space
	r.queue, r.store = q, store
	return nil
}

func (r *Recorder) Close() error {
	if r == nil {
		return nil
	}
	if r.cancel != nil {
		r.cancel()
		<-r.done
	}
	r.report()
	if r.queue != nil {
		err := r.queue.close()
		if r.store != nil {
			return errors.Join(err, r.store.Close())
		}
		return err
	}
	return nil
}

func (r *Recorder) reserve(n int) bool {
	if r.used.Add(int64(n)) > r.memory {
		r.used.Add(-int64(n))
		return false
	}
	return true
}
func (r *Recorder) release(n int) { r.used.Add(-int64(n)) }

func (r *Recorder) allowed(client string) bool {
	if r == nil || client == "" || !r.clients[r.keys.identifier("client", client)] {
		return false
	}
	if r.pause != "" {
		if _, err := os.Stat(r.pause); !errors.Is(err, os.ErrNotExist) {
			return false
		}
	}
	return true
}

// Fingerprint reads a principal or session from a pipe, never a command argument.
func Fingerprint(kind string, in io.Reader) (string, error) {
	if kind != "client" && kind != "session" {
		return "", errInvalid
	}
	keys, err := readKeys()
	if err != nil {
		return "", err
	}
	value, err := io.ReadAll(io.LimitReader(in, 8193))
	if err != nil || len(value) > 8192 || len(strings.TrimSpace(string(value))) == 0 {
		return "", errInvalid
	}
	return keys.identifier(kind, strings.TrimSpace(string(value))), nil
}
