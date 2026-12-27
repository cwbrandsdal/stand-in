// Package archive implements opt-in, content-addressed conversation recording.
// Nothing here depends on diagnostic request logs or the Insights database.
package archive

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"sync"

	"github.com/klauspost/compress/zstd"
)

const (
	format    = 1
	maxFrame  = 64 << 20
	maxBlocks = 131072
	maxDepth  = 128
)

const (
	textBlock byte = 1 + iota
	mediaBlock
	concatBlock
	documentBlock
	listBlock
	branchBlock
)

var (
	errCorrupt = errors.New("archive integrity check failed")
	errLimit   = errors.New("archive size limit exceeded")
	errInvalid = errors.New("unsupported archive content")
)

type ID [32]byte

func (id ID) String() string { return hex.EncodeToString(id[:]) }

func (id *ID) UnmarshalText(src []byte) error {
	if len(src) != 64 {
		return errCorrupt
	}
	_, err := hex.Decode(id[:], src)
	return err
}

// Keys separates the stable private deduplication domain from rotating storage keys.
type Keys struct {
	domain  [32]byte
	current uint32
	aead    map[uint32]cipher.AEAD
	hashes  sync.Pool
}

func NewKeys(domain [32]byte, current uint32, encryption map[uint32][32]byte) (*Keys, error) {
	k := &Keys{domain: domain, current: current, aead: make(map[uint32]cipher.AEAD)}
	if domain == [32]byte{} || current == 0 {
		return nil, errors.New("missing archive domain or key version")
	}
	for version, key := range encryption {
		if version == 0 || key == domain || key == [32]byte{} {
			return nil, errors.New("invalid archive key")
		}
		block, err := aes.NewCipher(key[:])
		if err != nil {
			return nil, err
		}
		aead, err := cipher.NewGCMWithRandomNonce(block)
		if err != nil {
			return nil, err
		}
		k.aead[version] = aead
	}
	if k.aead[current] == nil {
		return nil, errors.New("missing current archive key")
	}
	return k, nil
}

func (k *Keys) digest(label string, data []byte) (id ID) {
	m, ok := k.hashes.Get().(hash.Hash)
	if !ok {
		m = hmac.New(sha256.New, k.domain[:])
	}
	m.Reset()
	_, _ = io.WriteString(m, label)
	_, _ = m.Write([]byte{0, format})
	_, _ = m.Write(data)
	m.Sum(id[:0])
	k.hashes.Put(m)
	return id
}

func (k *Keys) identifier(label, value string) string {
	if value == "" {
		return ""
	}
	return k.digest(label, []byte(value)).String()
}

var encoders = sync.Pool{New: func() any {
	e, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1), zstd.WithEncoderLevel(zstd.SpeedFastest), zstd.WithWindowSize(1<<20))
	if err != nil {
		panic(err)
	}
	return e
}}
var decoders = sync.Pool{New: func() any {
	d, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(maxFrame), zstd.WithDecoderMaxWindow(1<<20))
	if err != nil {
		panic(err)
	}
	return d
}}

// The header, purpose and record identity are authenticated. The standard
// library generates and prepends a new random nonce for every frame.
func (k *Keys) seal(purpose string, raw []byte) ([]byte, error) {
	if len(raw) > maxFrame {
		return nil, errLimit
	}
	header := binary.BigEndian.AppendUint32([]byte{format, 0}, k.current)
	if len(raw) >= 192 {
		encoder := encoders.Get().(*zstd.Encoder)
		compressed := encoder.EncodeAll(raw, nil)
		encoders.Put(encoder)
		if len(compressed) < len(raw) {
			header[1] = 1
			raw = compressed
		}
	}
	return k.aead[k.current].Seal(header, nil, raw, append([]byte(purpose), header...)), nil
}

func (k *Keys) open(purpose string, frame []byte) ([]byte, error) {
	if len(frame) < 6 || len(frame) > maxFrame+64 || frame[0] != format || frame[1] > 1 {
		return nil, errCorrupt
	}
	aead := k.aead[binary.BigEndian.Uint32(frame[2:6])]
	if aead == nil {
		return nil, errors.New("archive key version unavailable")
	}
	raw, err := aead.Open(nil, nil, frame[6:], append([]byte(purpose), frame[:6]...))
	if err != nil {
		return nil, errCorrupt
	}
	if frame[1] == 1 {
		decoder := decoders.Get().(*zstd.Decoder)
		raw, err = decoder.DecodeAll(raw, nil)
		decoders.Put(decoder)
		if err != nil {
			return nil, errCorrupt
		}
	}
	if len(raw) > maxFrame {
		return nil, errLimit
	}
	return raw, nil
}

type block struct {
	kind byte
	refs []ID
	data []byte
}

func (b block) pack() []byte {
	raw := make([]byte, 0, 6+len(b.refs)*32+len(b.data))
	raw = binary.AppendUvarint(append(raw, b.kind), uint64(len(b.refs)))
	for _, id := range b.refs {
		raw = append(raw, id[:]...)
	}
	return append(raw, b.data...)
}

func unpack(raw []byte) (block, error) {
	if len(raw) < 2 || raw[0] < textBlock || raw[0] > branchBlock {
		return block{}, errCorrupt
	}
	n, p := binary.Uvarint(raw[1:])
	if p <= 0 || n > maxBlocks || len(raw) < 1+p+int(n)*32 {
		return block{}, errCorrupt
	}
	b := block{kind: raw[0], refs: make([]ID, n)}
	raw = raw[1+p:]
	for i := range b.refs {
		b.refs[i] = ID(raw[:32])
		raw = raw[32:]
	}
	b.data = raw
	return b, nil
}

type blocks map[ID][]byte

type builder struct {
	history    bool
	memo       *memo
	owner      *Recorder
	held       int
	staged     map[memoKey]memoEntry
	pages      []ID
	source     []byte
	nodes      int
	keys       *Keys
	added      blocks
	size       int
	err        error
	redactions int
}

func newBuilder(k *Keys) *builder { return &builder{keys: k, added: make(blocks)} }

// Charge both retained bytes and construction work before allocating. This
// limits concurrent parsing separately from the fixed-size fingerprint cache.
func (b *builder) charge(n int) bool {
	if b.err != nil {
		return false
	}
	if b.owner != nil {
		if !b.owner.reserve(n) {
			b.err = errLimit
			return false
		}
		b.held += n
	}
	return true
}

func (b *builder) release() {
	if b.owner != nil {
		b.owner.release(b.held)
		b.held = 0
	}
}

func (b *builder) put(kind byte, refs []ID, data []byte) ID {
	if b.err != nil {
		return ID{}
	}
	if len(refs) > maxBlocks || len(data) > maxFrame || !b.charge(128+len(refs)*32+len(data)) {
		b.err = errLimit
		return ID{}
	}
	raw := block{kind, refs, data}.pack()
	id := b.keys.digest("block", raw)
	if old, ok := b.added[id]; ok {
		if !bytes.Equal(old, raw) {
			b.err = errCorrupt
		}
		return id
	}
	b.size += len(raw)
	if len(b.added) >= maxBlocks || b.size > maxFrame {
		b.err = errLimit
		return ID{}
	}
	b.added[id] = raw
	return id
}

// A deterministic gear hash picks boundaries by content, so inserting bytes
// near the start of a long tool result only changes nearby chunks.
var gear = func() (table [256]uint64) {
	for i := range table {
		h := sha256.Sum256([]byte{format, byte(i)})
		table[i] = binary.LittleEndian.Uint64(h[:])
	}
	return
}()

func (b *builder) content(kind byte, data []byte) ID {
	const minSize, maxSize = 8 << 10, 96 << 10
	if len(data) <= minSize {
		return b.put(kind, nil, data)
	}
	var refs []ID
	for len(data) > 0 {
		end := min(len(data), maxSize)
		var h uint64
		for i := minSize; i < end; i++ {
			h = (h << 1) + gear[data[i]]
			mask := uint64(65535)
			if i >= 32<<10 {
				mask = 16383
			}
			if h&mask == 0 {
				end = i + 1
				break
			}
		}
		refs = append(refs, b.put(kind, nil, data[:end]))
		data = data[end:]
	}
	if len(refs) == 1 {
		return refs[0]
	}
	return b.put(concatBlock, refs, nil)
}

// Pages end on item fingerprints, independently of their absolute position.
// Appends rewrite only the open page and its path to the root. Every occurrence
// retains its own slot, even if two adjacent IDs are equal.
func (b *builder) list(ids []ID) ID {
	kind := listBlock
	for len(ids) > 48 {
		var pages []ID
		start := 0
		for i, id := range ids {
			n := i + 1 - start
			if n >= 48 || n >= 8 && id[0]&15 == 0 {
				pages = append(pages, b.put(kind, ids[start:i+1], nil))
				start = i + 1
			}
		}
		if start < len(ids) {
			pages = append(pages, b.put(kind, ids[start:], nil))
		}
		ids, kind = pages, branchBlock
	}
	return b.put(kind, ids, nil)
}

func (m blocks) get(id ID) (block, error) {
	if data, ok := m[id]; ok {
		return unpack(data)
	}
	return block{}, fmt.Errorf("%w: missing block", errCorrupt)
}
