package archive

import (
	"bytes"
	"encoding/binary"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/usage"
)

const (
	clientRequest    = "client_request"
	clientEvents     = "client_events"
	providerRequest  = "provider_request"
	providerResponse = "provider_response"
	clientOutput     = "client_output"
	accounting       = "usage"
	t3Thread         = "t3_thread"
	finish           = "finish"
	gap              = "gap"
)

// event contains only approved metadata. IDs from headers and opaque upstream
// identifiers use keyed pseudonyms. Execution UUIDs match Insights directly.
type event struct {
	ID          string                `json:"id"`
	Turn        string                `json:"turn"`
	Seq         int64                 `json:"seq"`
	Time        time.Time             `json:"time"`
	Kind        string                `json:"kind"`
	Root        string                `json:"root,omitempty"`
	Execution   string                `json:"execution,omitempty"`
	Request     int                   `json:"request,omitempty"`
	Session     string                `json:"session,omitempty"`
	Parent      string                `json:"parent_session,omitempty"`
	Previous    string                `json:"previous_response,omitempty"`
	Response    string                `json:"response,omitempty"`
	Route       string                `json:"route,omitempty"`
	Transport   string                `json:"transport,omitempty"`
	Model       string                `json:"model,omitempty"`
	Provider    string                `json:"provider,omitempty"`
	Outcome     string                `json:"outcome,omitempty"`
	Status      int                   `json:"status,omitempty"`
	Redactions  int                   `json:"redactions,omitempty"`
	Bytes       int64                 `json:"bytes,omitempty"`
	Written     int64                 `json:"written,omitempty"`
	Frames      int                   `json:"frames,omitempty"`
	Streaming   bool                  `json:"streaming,omitempty"`
	Started     time.Time             `json:"started,omitzero"`
	Usage       *usage.TokenBreakdown `json:"usage,omitempty"`
	UsageSource string                `json:"usage_source,omitempty"`
}

type packet struct {
	Event  event
	Blocks blocks
}

func (e event) validate() error {
	if uuid.Validate(e.ID) != nil || uuid.Validate(e.Turn) != nil || e.Time.IsZero() || e.Seq < 1 || (e.Execution != "" && uuid.Validate(e.Execution) != nil) {
		return errInvalid
	}
	for _, s := range []string{e.Root, e.Session, e.Parent, e.Previous, e.Response} {
		var id ID
		if s != "" && id.UnmarshalText([]byte(s)) != nil {
			return errInvalid
		}
	}
	if e.Kind == accounting && (e.Execution == "" || e.Started.IsZero() || e.Usage != nil && !e.Usage.Valid()) {
		return errInvalid
	}
	switch e.Kind {
	case t3Thread:
		if e.Session == "" || e.Root == "" || e.Transport != "import" || e.Route != t3Route || e.Execution != "" || e.Usage != nil {
			return errInvalid
		}
	case clientRequest, clientEvents, providerRequest, providerResponse, clientOutput, accounting, finish, gap:
	default:
		return errInvalid
	}
	if (e.Seq == 1) != (e.Kind == clientRequest || e.Kind == t3Thread) {
		return errInvalid
	}
	return nil
}

func packEvent(e event, content blocks, known map[ID]uint32) ([]byte, error) {
	if err := e.validate(); err != nil {
		return nil, err
	}
	meta, err := json.Marshal(e)
	if err != nil {
		return nil, err
	}
	// Reserve once for a cold history. Growing the packet progressively
	// copies megabytes while other turns wait to append to the journal.
	size := len(meta) + binary.MaxVarintLen64
	for id, block := range content {
		if _, ok := known[id]; !ok {
			size += len(block) + binary.MaxVarintLen32
		}
	}
	raw := binary.AppendUvarint(make([]byte, 0, min(size, maxFrame)), uint64(len(meta)))
	raw = append(raw, meta...)

	for id, block := range content {
		if n, ok := known[id]; ok {
			if n != uint32(len(block)) {
				return nil, errCorrupt
			}
			continue
		}

		raw = binary.AppendUvarint(raw, uint64(len(block)))
		raw = append(raw, block...)
		if len(raw) > maxFrame {
			return nil, errLimit
		}
	}
	return raw, nil
}

func (k *Keys) decodePacket(frame []byte) (packet, error) {
	raw, err := k.open("queue", frame)
	if err != nil {
		return packet{}, err
	}
	var p packet
	size, n := binary.Uvarint(raw)
	if n <= 0 || size > uint64(len(raw)-n) || size > 64<<10 {
		return p, errCorrupt
	}
	if err = json.Unmarshal(raw[n:n+int(size)], &p.Event); err != nil {
		return p, errCorrupt
	}
	if err = p.Event.validate(); err != nil {
		return p, err
	}
	raw = raw[n+int(size):]
	p.Blocks = make(blocks)
	for len(raw) > 0 {
		size, n = binary.Uvarint(raw)
		if n <= 0 || size > uint64(len(raw)-n) || len(p.Blocks) >= maxBlocks {
			return p, errCorrupt
		}
		data := raw[n : n+int(size)]
		if _, err = unpack(data); err != nil {
			return p, err
		}
		id := k.digest("block", data)
		if old, ok := p.Blocks[id]; ok && !bytes.Equal(old, data) {
			return p, errCorrupt
		}
		p.Blocks[id] = data
		raw = raw[n+int(size):]
	}
	return p, nil
}
