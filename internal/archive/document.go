package archive

import (
	"bytes"
	"encoding/binary"
	"strings"
	"unicode/utf8"

	"github.com/MoeForge/moego/base64"
	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/MoeForge/moego/regexp"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/util"
)

// Only JSON values enter the archive. Never persist HTTP headers, URLs of
// upstream requests, raw transport errors or arbitrary log text.
var secretField = regexp.MustCompile("(?i)(?:api[_-]?key|access[_-]?token|refresh[_-]?token|id[_-]?token|auth(?:orization|entication)?|token|password|passwd|secret|credentials?|private[_-]?key|cookies?|headers?|signature|encrypted[_-]?content|session[_-]?key|client[_-]?key|signed[_-]?url|signature[_-]?delta)$")
var secretText = regexp.MustCompile(`(?i)(?:\b(?:bearer|basic)\s+[^\s]+|\b(?:sk-(?:proj-|ant-)?|gh[pousr]_|github_pat_|xox[baprs]-|AKIA|ASIA)[a-z0-9_-]{8,}|-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----|eyJ[a-z0-9_-]+\.[a-z0-9_-]+\.[a-z0-9_-]+|(?:password|passwd|secret|authorization|cookie|api[-_]?key|access[-_]?token|refresh[-_]?token|private[-_]?key|token)["'\\\s]*[:=]\s*[^\s]+|[?&](?:sig(?:nature)?|key|token|credential|x-amz-[a-z-]+|x-goog-[a-z-]+|se|sp|sv|sas)=[^\s&]+|[a-z][a-z0-9+.-]*://[^\s/]+:[^\s/]+@)`)

const (
	literalTag byte = iota
	stringTag
	refTag
	arrayTag
	objectTag
	endTag
	mediaTag
	sliceTag
	redactedTag
	reuseTag
)

type recipe struct {
	refs       []ID
	index      map[ID]int
	data       []byte
	slices     map[int]span
	streamPage bool
}

func (r *recipe) field(s string) {
	r.data = binary.AppendUvarint(r.data, uint64(len(s)))
	r.data = append(r.data, s...)
}

func (r *recipe) ref(tag byte, id ID) {
	if r.index != nil {
		if i, ok := r.index[id]; ok {
			r.data = append(r.data, reuseTag, tag)
			r.data = binary.AppendUvarint(r.data, uint64(i))
			return
		}
		r.index[id] = len(r.refs)
	}
	r.refs = append(r.refs, id)
	r.data = append(r.data, tag)
}

func (b *builder) redact(r *recipe, reason string) {
	r.data = append(r.data, redactedTag)
	r.field(reason)
	b.redactions++
}

func sensitive(s string) bool {
	return secretText.MatchString(s) || signedText.MatchString(s)
}

var signedText = regexp.MustCompile(`(?i)(?:[?&](?:access[_-]?token|api[_-]?key|auth|authorization|x-ms-signature|policy|key-pair-id|googleaccessid|awsaccesskeyid|sharedaccesssignature)=|(?:client[_-]?key|session[_-]?key|credential|signature|encrypted[_-]?content)["'\\\s]*[:=]\s*[^\s]+|(?:glpat-|npm_|AIza|ya29\.)[a-z0-9_.-]{12,})`)

func (b *builder) document(raw []byte) ID {
	if b.err != nil {
		return ID{}
	}
	if len(raw) > maxFrame {
		b.err = errLimit
		return ID{}
	}
	var digest memoKey
	if b.memo != nil {
		digest.id = b.payloadDigest(raw)
		if hit, ok := b.memo.get(digest, len(raw)); ok {
			b.redactions += hit.redactions
			return hit.root
		}
	}
	if !utf8.Valid(raw) || !json.Valid(raw) {
		b.err = errInvalid
		return ID{}
	}
	b.source = raw
	root := b.encode(util.ParseGJSONBytesNoCopy(raw), nil, 0)
	b.source = nil
	b.remember(digest, root, len(raw), b.redactions)
	return root
}

func (b *builder) encode(v ojson.Result, slices map[int]span, depth int) ID {
	cache := b.memo != nil && depth > 0 && len(v.Raw) > 64 && slices == nil && v.Index >= 0 && v.Index+len(v.Raw) <= len(b.source)
	var digest, page memoKey
	before := b.redactions
	if cache {
		if len(b.pages) > 0 && v.Index%fingerprintPage+len(v.Raw) <= fingerprintPage {
			page = memoKey{b.pages[v.Index/fingerprintPage], 1 + v.Index%fingerprintPage}
			if hit, ok := b.memo.get(page, len(v.Raw)); ok {
				b.redactions += hit.redactions
				return hit.root
			}
		}
		// ForEach returns absolute offsets into the validated source.
		digest.id = b.keys.digest("item", b.source[v.Index:v.Index+len(v.Raw)])
		if hit, ok := b.memo.get(digest, len(v.Raw)); ok {
			b.redactions += hit.redactions
			if page.offset != 0 {
				b.remember(page, hit.root, len(v.Raw), hit.redactions)
			}
			return hit.root
		}
	}
	r := recipe{slices: slices}
	b.value(&r, "", v, depth)
	root := b.put(documentBlock, r.refs, r.data)
	if cache {
		b.remember(digest, root, len(v.Raw), b.redactions-before)
		if page.offset != 0 {
			b.remember(page, root, len(v.Raw), b.redactions-before)
		}
	}
	return root
}

func pageField(name string) bool {
	switch name {
	case "messages", "input", "output", "contents", "tools", "system", "items", "history":
		return true
	}
	return false
}

func (b *builder) value(r *recipe, name string, v ojson.Result, depth int) {
	if b.err != nil {
		return
	}
	b.nodes++
	if b.nodes%256 == 1 && !b.charge(256*64) {
		return
	}
	if depth > maxDepth || b.nodes > maxBlocks*2 || len(r.refs) > maxBlocks {
		b.err = errLimit
		return
	}
	if name != "" && secretField.MatchString(name) {
		b.redact(r, "sensitive field")
		return
	}
	switch {
	case v.IsObject():
		r.data = append(r.data, objectTag)
		seen := make(map[string]bool)
		v.ForEach(func(k, child ojson.Result) bool {
			if seen[k.Str] || sensitive(k.Str) {
				b.err = errInvalid
				return false
			}
			seen[k.Str] = true
			r.data = append(r.data, 1)
			r.field(k.Str)
			b.value(r, k.Str, child, depth+1)
			return b.err == nil
		})
		r.data = append(r.data, 0)
	case v.IsArray() && pageField(name):
		var ids []ID
		v.ForEach(func(_, item ojson.Result) bool {
			if len(ids) >= maxBlocks {
				b.err = errLimit
				return false
			}
			ids = append(ids, b.encode(item, r.slices, depth+1))
			return b.err == nil
		})
		r.ref(refTag, b.list(ids))
	case v.IsArray():
		r.data = append(r.data, arrayTag)
		v.ForEach(func(_, child ojson.Result) bool {
			b.value(r, "", child, depth+1)
			return b.err == nil
		})
		r.data = append(r.data, endTag)
	case v.Type == ojson.String:
		if s, ok := r.slices[v.Index]; ok {
			if s.redacted {
				b.redact(r, "sensitive stream")
				return
			}
			r.ref(sliceTag, s.id)
			r.data = binary.AppendUvarint(r.data, uint64(s.start))
			r.data = binary.AppendUvarint(r.data, uint64(s.size))
			return
		}
		if prefix, decoded, ok := attachment(name, v.Str); ok {
			if secretText.Match(decoded) || signedText.Match(decoded) || sensitive(prefix) {
				b.redact(r, "sensitive attachment")
				return
			}
			r.ref(mediaTag, b.content(mediaBlock, decoded))
			r.field(prefix)
			return
		}
		if sensitive(v.Str) {
			b.redact(r, "sensitive text")
			return
		}
		// A digest alone costs 32 bytes. Keep short per-event fields (e.g.
		// obfuscation) inside the compressed page after screening and joining
		// deltas. Leave ordinary messages and historical identities unchanged.
		if (r.streamPage && len(v.Str) <= 32) ||
			(b.history && name != "text" && name != "title" && len(v.Str) <= 128) {
			r.data = append(r.data, stringTag)
			r.field(v.Str)
			return
		}
		switch name {
		case "type", "role", "model", "id", "call_id", "tool_call_id", "tool_use_id", "response_id", "item_id", "event_id", "previous_response_id",
			"system_fingerprint", "name", "status", "object", "finish_reason", "stop_reason", "mime_type", "media_type":
			if len(v.Str) <= 128 {
				r.data = append(r.data, stringTag)
				r.field(v.Str)
				return
			}
		}
		r.ref(refTag, b.content(textBlock, []byte(v.Str)))
	default:
		r.data = append(r.data, literalTag)
		r.field(v.Raw)
	}
}

func attachment(name, value string) (string, []byte, bool) {
	if value == "" {
		return "", nil, false
	}
	var prefix string
	if strings.HasPrefix(value, "data:") {
		head, tail, ok := strings.Cut(value, ";base64,")
		if !ok || len(head) > 256 {
			return "", nil, false
		}
		prefix, value = head+";base64,", tail
	} else {
		switch name {
		case "data", "b64_json", "image_base64", "file_data", "audio", "bytesBase64Encoded":
		default:
			return "", nil, false
		}
	}
	data, err := base64.StdEncoding.DecodeString(value)
	return prefix, data, err == nil
}

// A reader is bounded even when a corrupt graph has cycles or an excessive
// number of repeated references. The block store authenticates each read.
type reader struct {
	get    func(ID) (block, error)
	budget int
	nodes  int
	joined map[ID]string
}

func reconstruct(source func(ID) (block, error), root ID) ([]byte, error) {
	r := reader{get: source, budget: maxFrame, nodes: maxBlocks * 4, joined: make(map[ID]string)}
	result, err := r.read(root, 0)
	if err != nil {
		return nil, err
	}
	return json.Marshal(result)
}

func (r *reader) read(id ID, depth int) (any, error) {
	if depth > maxDepth*2 || r.nodes <= 0 {
		return nil, errLimit
	}
	r.nodes--
	b, err := r.get(id)
	if err != nil {
		return nil, err
	}
	r.budget -= len(b.data)
	if r.budget < 0 {
		return nil, errLimit
	}
	switch b.kind {
	case textBlock, mediaBlock:
		return string(b.data), nil
	case concatBlock:
		var buf strings.Builder
		for _, child := range b.refs {
			part, errRead := r.read(child, depth+1)
			if errRead != nil {
				return nil, errRead
			}
			s, ok := part.(string)
			if !ok {
				return nil, errCorrupt
			}
			buf.WriteString(s)
		}
		return buf.String(), nil
	case documentBlock:
		d := decoder{reader: r, data: bytes.NewReader(b.data), refs: b.refs}
		value, errDecode := d.decode(depth + 1)
		if errDecode != nil {
			return nil, errDecode
		}
		if d.data.Len() != 0 || d.next != len(d.refs) {
			return nil, errCorrupt
		}
		return value, nil
	case listBlock, branchBlock:
		result := make([]any, 0, len(b.refs))
		for _, child := range b.refs {
			value, errRead := r.read(child, depth+1)
			if errRead != nil {
				return nil, errRead
			}
			if b.kind == branchBlock {
				values, ok := value.([]any)
				if !ok {
					return nil, errCorrupt
				}
				result = append(result, values...)
			} else {
				result = append(result, value)
			}
		}
		return result, nil
	}
	return nil, errCorrupt
}

type decoder struct {
	*reader
	data *bytes.Reader
	refs []ID
	next int
}

func (d *decoder) field() (string, error) {
	n, err := binary.ReadUvarint(d.data)
	if err != nil || n > uint64(d.data.Len()) {
		return "", errCorrupt
	}
	if n == 0 {
		return "", nil
	}
	buf := make([]byte, n)
	_, err = d.data.Read(buf)
	return string(buf), err
}

func (d *decoder) decode(depth int) (any, error) {
	if depth > maxDepth*2 {
		return nil, errLimit
	}
	tag, err := d.data.ReadByte()
	if err != nil {
		return nil, errCorrupt
	}
	switch tag {
	case objectTag:
		fields := make(map[string]any)
		for {
			marker, errMarker := d.data.ReadByte()
			if errMarker != nil || marker > 1 {
				return nil, errCorrupt
			}
			if marker == 0 {
				return fields, nil
			}
			name, errName := d.field()
			if errName != nil {
				return nil, errName
			}
			value, errValue := d.decode(depth + 1)
			if errValue != nil {
				return nil, errValue
			}
			fields[name] = value
		}
	case arrayTag:
		items := make([]any, 0)
		for {
			next, errNext := d.data.ReadByte()
			if errNext != nil {
				return nil, errNext
			}
			if next == endTag {
				return items, nil
			}
			if errBack := d.data.UnreadByte(); errBack != nil {
				return nil, errBack
			}
			item, errItem := d.decode(depth + 1)
			if errItem != nil {
				return nil, errItem
			}
			items = append(items, item)
		}
	case literalTag, stringTag, redactedTag:
		s, errRead := d.field()
		if errRead != nil {
			return nil, errRead
		}
		if tag == literalTag {
			return json.RawMessage(s), nil
		}
		if tag == redactedTag {
			return "[omitted: " + s + "]", nil
		}
		return s, nil
	case refTag, mediaTag, sliceTag, reuseTag:
		i := d.next
		if tag == reuseTag {
			tag, err = d.data.ReadByte()
			index, errIndex := binary.ReadUvarint(d.data)
			if err != nil || errIndex != nil || index >= uint64(d.next) || (tag != refTag && tag != mediaTag && tag != sliceTag) {
				return nil, errCorrupt
			}
			i = int(index)
		} else if i < len(d.refs) {
			d.next++
		} else {
			return nil, errCorrupt
		}
		id := d.refs[i]
		cached, found := d.joined[id]
		var value any = cached
		var errRead error
		if tag != sliceTag || !found {
			value, errRead = d.read(id, depth+1)
		}
		if errRead != nil || tag == refTag {
			return value, errRead
		}
		s, ok := value.(string)
		if !ok {
			return nil, errCorrupt
		}
		if tag == mediaTag {
			prefix, errPrefix := d.field()
			if errPrefix != nil {
				return nil, errPrefix
			}
			return prefix + base64.StdEncoding.EncodeToString([]byte(s)), nil
		}
		d.joined[id] = s
		start, errStart := binary.ReadUvarint(d.data)
		n, errLen := binary.ReadUvarint(d.data)
		if errStart != nil || errLen != nil || start > uint64(len(s)) || n > uint64(len(s))-start {
			return nil, errCorrupt
		}
		d.budget -= int(n)
		if d.budget < 0 {
			return nil, errLimit
		}
		return s[start : start+n], nil
	}
	return nil, errCorrupt
}
