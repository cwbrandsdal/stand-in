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
	omit  bool
}
type part struct{ frame, index, size int }
type partialCall struct {
	id, position string
	start        int
}

func (b *builder) stream(frames [][]byte) ID {
	if len(frames) > maxBlocks || !b.charge(256*len(frames)) {
		b.err = errLimit
		return ID{}
	}
	events := make([]ojson.Result, 0, len(frames))
	lanes := make(map[string]*lane)
	calls := make(map[string]partialCall)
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
		if kind == "" {
			kind = event.Get("event_type").Str
		}
		for _, name := range []string{"response_id", "response.id", "response.responseId", "responseId", "interaction.id", "interaction_id"} {
			if id := event.Get(name).Str; id != "" {
				responseID = id
				break
			}
		}
		choices := event.Get("choices")
		if choices.IsArray() && event.Get("id").Str != "" {
			responseID = event.Get("id").Str
		}
		if len(responseID) > 4096 {
			b.err = errLimit
			return ID{}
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
		add := func(key string, v ojson.Result) *lane {
			if v.Type != ojson.String || !b.charge(128+len(key)+len(responseID)) {
				return nil
			}
			if len(key)+len(responseID) > 4096 {
				b.err = errLimit
				return nil
			}
			key = responseID + "\x00" + key
			group := lanes[key]
			if group == nil {
				group = &lane{}
				lanes[key] = group
			}
			group.parts = append(group.parts, part{len(events), v.Index, len(v.Str)})
			group.text.WriteString(v.Str)
			return group
		}
		switch {
		case kind == "content_block_delta":
			for _, name := range []string{"text", "partial_json", "thinking"} {
				add("block:"+event.Get("index").Raw+":"+name, event.Get("delta."+name))
			}
		case (kind == "step.delta" || kind == "content.delta") && event.Get("delta").IsObject():
			key := strings.Join([]string{kind, event.Get("step_index").Raw, event.Get("index").Raw, event.Get("content_index").Raw}, "/")
			if strings.HasPrefix(event.Get("delta.type").Str, "thought") {
				key += ":thought"
			}
			for _, name := range []string{"text", "content.text", "thought", "arguments"} {
				add(key+":"+name, event.Get("delta."+name))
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
		choices.ForEach(func(i, c ojson.Result) bool {
			key := "choice:" + indexOf(c, i)
			for _, name := range []string{"text", "delta.content", "delta.reasoning_content", "delta.reasoning", "delta.refusal", "delta.function_call.arguments"} {
				add(key+":"+name, c.Get(name))
			}
			c.Get("delta.tool_calls").ForEach(func(j, tool ojson.Result) bool {
				add(key+":tool:"+indexOf(tool, j), tool.Get("function.arguments"))
				return true
			})
			return true
		})
		for _, path := range []string{"candidates", "response.candidates"} {
			event.Get(path).ForEach(func(i, c ojson.Result) bool {
				key := path + ":" + indexOf(c, i) + ":"
				c.Get("content.parts").ForEach(func(j, p ojson.Result) bool {
					position := key + indexOf(p, j)
					if p.Get("thought").Bool() {
						position += ":thought"
					}
					add(position, p.Get("text"))
					call := p.Get("functionCall")
					if !call.Exists() {
						call = p.Get("function_call")
					}
					if call.IsObject() {
						b.partialArguments(call, responseID, key, position, len(events), calls, add)
					}
					return b.err == nil
				})
				return true
			})
		}
		if b.err != nil {
			return ID{}
		}
		events = append(events, event)
	}
	slices := make([]map[int]span, len(events))
	for _, group := range lanes {
		text := group.text.String()
		redacted := group.omit || sensitive(text)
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
		r := recipe{data: []byte{arrayTag}, index: make(map[ID]int), streamPage: true}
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

// Vertex can omit the call ID from continuations. Keep the active call per
// response and part, and screen each argument independently of array order.
func (b *builder) partialArguments(call ojson.Result, response, candidate, position string, frame int, calls map[string]partialCall, add func(string, ojson.Result) *lane) {
	args := call.Get("partialArgs")
	if !args.Exists() {
		args = call.Get("partial_args")
	}
	if !args.IsArray() {
		return
	}
	id := call.Get("id").Str
	if len(response)+len(position)+len(id) > 4096 || !b.charge(256+2*(len(response)+len(position)+len(id))) {
		b.err = errLimit
		return
	}
	slot := "slot:" + response + "\x00" + position
	byID := "id:" + response + "\x00" + candidate
	active, ok := calls[slot]
	if id != "" {
		if prior, known := calls[byID+id]; known {
			active, ok = prior, true
		} else if active.id != "" && active.id != id {
			ok = false
		}
	}
	if !ok {
		active = partialCall{start: frame, position: position}
	}
	if id != "" {
		active.id = id
	}
	more := call.Get("willContinue")
	if !more.Exists() {
		more = call.Get("will_continue")
	}
	if more.Exists() && !more.Bool() {
		delete(calls, slot)
		if active.id != "" {
			delete(calls, byID+active.id)
		}
	} else {
		calls[slot] = active
		if active.id != "" {
			calls[byID+active.id] = active
		}
	}
	prefix := active.position + ":argument:" + strconv.Itoa(active.start) + ":"
	args.ForEach(func(_, arg ojson.Result) bool {
		path := arg.Get("jsonPath").Str
		if path == "" {
			path = arg.Get("json_path").Str
		}
		value := arg.Get("stringValue")
		if !value.Exists() {
			value = arg.Get("string_value")
		}
		if group := add(prefix+path, value); group != nil {
			// jsonPath carries the field name outside the JSON value.
			group.omit = group.omit || secretField.MatchString(strings.TrimRight(path, "[]'\""))
		}
		return b.err == nil
	})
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
