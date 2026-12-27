package archive

import (
	"bytes"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

// A delta is a byte range of the combined text, never an inferred model token.
// Keep each event for exact replay, sharing the text with terminal snapshots.
type span struct {
	id          ID
	start, size int
	redacted    bool
}

type lane struct {
	text  strings.Builder
	parts []part
}
type part struct{ frame, index, size int }

func (b *builder) stream(frames [][]byte) ID {
	if len(frames) > maxBlocks || !b.charge(256*len(frames)) {
		b.err = errLimit
		return ID{}
	}
	events := make([]ojson.Result, 0, len(frames))
	lanes := make(map[string]*lane)
	seen := make(map[string]ID)
	var responseID string
	var total int
	for _, raw := range frames {
		total += len(raw)
		if total > maxFrame || len(events) >= maxBlocks {
			b.err = errLimit
			return ID{}
		}
		if !utf8.Valid(raw) || !json.Valid(raw) {
			b.err = errInvalid
			return ID{}
		}
		event := util.ParseGJSONBytesNoCopy(raw)
		kind := event.Get("type").Str
		if id := event.Get("response.id").Str; id != "" {
			responseID = id
		}
		if id := event.Get("response_id").Str; id != "" {
			responseID = id
		}
		if id, seq := event.Get("event_id").Str, event.Get("sequence_number"); id != "" && seq.Exists() {
			key := responseID + "\x00" + id + "\x00" + seq.Raw
			digest := b.keys.digest("event", raw)
			if prior, ok := seen[key]; ok {
				if prior != digest {
					b.err = errInvalid
					return ID{}
				}
				continue
			}
			seen[key] = digest
		}
		add := func(key string, v ojson.Result) {
			if v.Type != ojson.String || !b.charge(128+len(key)+len(responseID)) {
				return
			}
			if len(key)+len(responseID) > 4096 {
				b.err = errLimit
				return
			}
			key = responseID + "\x00" + key
			group := lanes[key]
			if group == nil {
				group = &lane{}
				lanes[key] = group
			}
			group.parts = append(group.parts, part{len(events), v.Index, len(v.Str)})
			group.text.WriteString(v.Str)
		}
		switch {
		case kind == "content_block_delta":
			for _, name := range []string{"text", "partial_json", "thinking"} {
				add("block:"+event.Get("index").Raw+":"+name, event.Get("delta."+name))
			}
		case strings.HasSuffix(kind, ".delta") || event.Get("delta").Type == ojson.String:
			// The item ID can disappear between deltas. The output position
			// remains stable for parallel tool calls on Responses streams.
			item := event.Get("output_index").Raw
			if item == "" {
				item = event.Get("item_id").Str
			}
			key := strings.Join([]string{kind, item, event.Get("content_index").Raw, event.Get("summary_index").Raw}, "/")
			add(key, event.Get("delta"))
		}
		event.Get("choices").ForEach(func(i, c ojson.Result) bool {
			key := "choice:" + indexOf(c, i)
			for _, name := range []string{"text", "delta.content", "delta.reasoning_content", "delta.function_call.arguments"} {
				add(key+":"+name, c.Get(name))
			}
			c.Get("delta.tool_calls").ForEach(func(j, tool ojson.Result) bool {
				add(key+":tool:"+indexOf(tool, j), tool.Get("function.arguments"))
				return true
			})
			return true
		})
		event.Get("candidates").ForEach(func(i, c ojson.Result) bool {
			c.Get("content.parts").ForEach(func(j, p ojson.Result) bool {
				add("candidate:"+indexOf(c, i)+":"+indexOf(p, j), p.Get("text"))
				return true
			})
			return true
		})
		if b.err != nil {
			return ID{}
		}
		events = append(events, event)
	}
	slices := make([]map[int]span, len(events))
	for _, group := range lanes {
		text := group.text.String()
		redacted := sensitive(text)
		var id ID
		if !redacted {
			id = b.content(textBlock, []byte(text))
		}
		offset := 0
		for _, p := range group.parts {
			if slices[p.frame] == nil {
				slices[p.frame] = make(map[int]span)
			}
			slices[p.frame][p.index] = span{id, offset, p.size, redacted}
			offset += p.size
		}
	}
	// A row and an authenticated frame per delta would dominate the text
	// itself. Compress the repeated event structure together and reference
	// each joined lane only once per page. Keep each event and slice in order.
	const pageSize = 256
	var pages []ID
	for first := 0; first < len(events); first += pageSize {
		r := recipe{data: []byte{arrayTag}, index: make(map[ID]int)}
		for i := first; i < min(first+pageSize, len(events)); i++ {
			r.slices = slices[i]
			b.value(&r, "", events[i], 0)
			if b.err != nil {
				return ID{}
			}
		}
		r.data = append(r.data, endTag)
		pages = append(pages, b.put(documentBlock, r.refs, r.data))
	}
	if len(pages) == 1 {
		return pages[0]
	}
	return b.put(branchBlock, pages, nil)
}

func indexOf(item, fallback ojson.Result) string {
	if n := item.Get("index"); n.Exists() {
		return n.Raw
	}
	return strconv.FormatInt(fallback.Int(), 10)
}

// decodeWire accepts a normal JSON body or a sequence of complete SSE lines.
// Executor scanners omit line terminators. Downstream writes may split lines,
// so their bytes are accumulated in write order before parsing.
func decodeWire(body []byte) ([][]byte, bool, error) {
	body = bytes.TrimSpace(body)
	if len(body) == 0 {
		return nil, false, nil
	}
	if json.Valid(body) {
		return [][]byte{body}, false, nil
	}
	var frames [][]byte
	var partial []byte
	// Validate a multiline event once at its boundary. Rechecking all prior
	// bytes for every continuation line makes a long partial event quadratic.
	flush := func() error {
		if len(partial) == 0 {
			return nil
		}
		if !json.Valid(partial) {
			return errInvalid
		}
		frames = append(frames, partial)
		partial = nil
		return nil
	}
	for line := range bytes.Lines(body) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			if err := flush(); err != nil {
				return frames, true, err
			}
			continue
		}
		if line[0] == ':' || bytes.HasPrefix(line, []byte("event:")) || bytes.HasPrefix(line, []byte("id:")) || bytes.HasPrefix(line, []byte("retry:")) {
			continue
		}
		payload, ok := bytes.CutPrefix(line, []byte("data:"))
		if !ok {
			return frames, true, errInvalid
		}
		payload = bytes.TrimSpace(payload)
		if bytes.Equal(payload, []byte("[DONE]")) {
			if err := flush(); err != nil {
				return frames, true, err
			}
			continue
		}
		if len(payload) == 0 {
			continue
		}
		if len(frames) >= maxBlocks {
			return frames, true, errLimit
		}
		if len(partial) > 0 || !json.Valid(payload) {
			partial = append(partial, payload...)
			partial = append(partial, '\n')
			continue
		}
		frames = append(frames, payload)
	}
	err := flush()
	return frames, true, err
}
