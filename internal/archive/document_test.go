package archive

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"reflect"
	"strings"
	"testing"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
)

func testKeys(t testing.TB) *Keys {
	t.Helper()
	k, err := NewKeys([32]byte{1}, 1, map[uint32][32]byte{1: {2}})
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func mustJSON(t testing.TB, v any) []byte {
	t.Helper()
	p, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func assertJSON(t testing.TB, want, got []byte) {
	t.Helper()
	decode := func(p []byte) any {
		var result any
		d := json.NewDecoder(bytes.NewReader(p))
		d.UseNumber()
		if err := d.Decode(&result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	if !reflect.DeepEqual(decode(want), decode(got)) {
		t.Fatalf("replay mismatch %.300s vs %.300s", want, got)
	}
}

func replay(t testing.TB, b *builder, root ID) []byte {
	t.Helper()
	if b.err != nil {
		t.Fatal(b.err)
	}
	got, err := reconstruct(b.added.get, root)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestExactDocument(t *testing.T) {
	raw := []byte(`{"messages":[{"role":"user","content":"\n\t🍎   a\r\n"},{"role":"assistant","content":[{"type":"text","text":"again"},{"type":"text","text":"again"}]},{"type":"tool_use","name":"t","id":"1","input":{"":"abc","n":99541230982487192388,"a":false,"b":null,"c":[true,1e-2,[],{}]}},{"type":"tool_result","tool_use_id":"1","content":"again"}],"tools":[],"a.b":"x"}`)
	b := newBuilder(testKeys(t))
	got := replay(t, b, b.document(raw))
	assertJSON(t, raw, got)
	if n := countPayload(b.added, textBlock, "again"); n != 1 {
		t.Fatalf("stored %d copies of identical string", n)
	}
	if b.redactions != 0 {
		t.Fatal("unexpected omission")
	}
}

func countPayload(m blocks, kind byte, s string) int {
	n := 0
	for _, data := range m {
		block, err := unpack(data)
		if err == nil && block.kind == kind && string(block.data) == s {
			n++
		}
	}
	return n
}

func TestAttachmentAndSecrets(t *testing.T) {
	raw := []byte(`{"content":[{"type":"image","source":{"type":"base64","data":"QUJD\nRA=="}},{"image_url":"data:image/jpeg;base64,QUJDRA=="}],"Authorization":"never-save","headers":{"Cookie":"never-save"},"key":"https://host/resource?X-Amz-Signature=never-save","secret":"never-save","api_key":"never-save","arguments":"{\"password\":\"never-save\"}","input_tokens":42}`)
	b := newBuilder(testKeys(t))
	got := replay(t, b, b.document(raw))
	if b.redactions != 6 || !bytes.Contains(got, []byte("QUJDRA==")) || countPayload(b.added, mediaBlock, "ABCD") != 1 || ojson.GetBytesNoCopy(got, "input_tokens").Int() != 42 {
		t.Fatalf("unexpected screening: %d %.300s", b.redactions, got)
	}
	for _, data := range b.added {
		if bytes.Contains(data, []byte("never-save")) {
			t.Fatal("unsafe data persisted")
		}
	}
}

func TestDecodeWireBoundaries(t *testing.T) {
	const first = "data: {\"n\":1}\r\ndata: {\"n\":2}\r\n\r\n"
	const multi = "event: delta\r\ndata: {\r\n: keepalive\r\ndata: \"n\":\r\ndata: 3}\r\n"
	for _, end := range []string{"", "\r\n", "data: [DONE]\n"} {
		frames, stream, err := decodeWire([]byte(first + multi + end))
		if err != nil || !stream || len(frames) != 3 {
			t.Fatalf("multiline event: stream=%t frames=%d err=%v", stream, len(frames), err)
		}
		for i, frame := range frames {
			assertJSON(t, mustJSON(t, map[string]int{"n": i + 1}), frame)
		}
	}
	// A broken response cannot be silently joined to the next event.
	for _, tail := range []string{"data: {\n\ndata: }", "data: {\n" + strings.Repeat("data: [\n", 16384)} {
		frames, stream, err := decodeWire([]byte(first + tail))
		if err != errInvalid || !stream || len(frames) != 2 {
			t.Fatalf("partial event: stream=%t frames=%d err=%v", stream, len(frames), err)
		}
	}
}

func TestDeltaReplay(t *testing.T) {
	frames := [][]byte{
		[]byte(`{"type":"response.output_text.delta","item_id":"it","sequence_number":1,"event_id":"a","delta":"repeat "}`),
		[]byte(`{"type":"response.output_text.delta","item_id":"it","sequence_number":1,"event_id":"a","delta":"repeat "}`),
		[]byte(`{"type":"response.output_text.delta","item_id":"it","sequence_number":2,"event_id":"b","delta":"repeat "}`),
		[]byte(`{"type":"response.completed","response":{"id":"res","output":[{"text":"repeat repeat "}]}}`),
		[]byte(`{"type":"content_block_delta","index":0,"delta":{"text":"passwo"}}`),
		[]byte(`{"type":"content_block_delta","index":1,"delta":{"text":"unrelated"}}`),
		[]byte(`{"type":"content_block_delta","index":0,"delta":{"text":"rd=never-save"}}`),
		[]byte(`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"function":{"arguments":"Bearer "}},{"index":0,"function":{"arguments":"open"}}]}}]}`),
		[]byte(`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":1,"function":{"arguments":"never-save"}},{"index":0,"function":{"arguments":"file"}}]}}]}`),
	}
	b := newBuilder(testKeys(t))
	got := replay(t, b, b.stream(frames))
	if b.redactions != 4 || bytes.Contains(got, []byte("never-save")) || countPayload(b.added, textBlock, "repeat repeat ") != 1 || countPayload(b.added, textBlock, "repeat ") != 0 || countPayload(b.added, textBlock, "openfile") != 1 {
		t.Fatalf("redactions=%d, got %s", b.redactions, got)
	}
	for _, data := range b.added {
		if bytes.Contains(data, []byte("never-save")) {
			t.Fatal("split secret persisted")
		}
	}
	list := ojson.ParseBytes(got).Array()
	if len(list) != len(frames)-1 {
		t.Fatal("replay count")
	}
	for i, src := range frames[1:4] {
		assertJSON(t, src, []byte(list[i].Raw))
	}
	if list[4].Get("delta.text").Str != "unrelated" {
		t.Fatal("parallel indices merged")
	}
}

func TestDomainEncryptionAndCorruption(t *testing.T) {
	k := testKeys(t)
	other, err := NewKeys([32]byte{3}, 1, map[uint32][32]byte{1: {4}})
	if err != nil {
		t.Fatal(err)
	}
	input := bytes.Repeat([]byte("private content"), 2000)
	if k.digest("block", input) == other.digest("block", input) {
		t.Fatal("cross-domain collision")
	}
	frame, err := k.seal("one", input)
	if err != nil {
		t.Fatal(err)
	}
	second, _ := k.seal("one", input)
	if bytes.Equal(frame, second) || bytes.Contains(frame, input[:16]) || len(frame) > 1000 {
		t.Fatal("compression/encryption")
	}
	if _, err = k.open("two", frame); err == nil {
		t.Fatal("frame moved to wrong ID")
	}
	rotated, err := NewKeys(k.domain, 2, map[uint32][32]byte{1: {2}, 2: {5}})
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := rotated.open("one", frame)
	if err != nil || !bytes.Equal(decoded, input) {
		t.Fatal("rotation")
	}
	frame[len(frame)-1] ^= 1
	if _, err = k.open("one", frame); err == nil {
		t.Fatal("tampered frame accepted")
	}
}

func TestChunkReuseAfterEdit(t *testing.T) {
	data := make([]byte, 4<<20)
	rng := rand.New(rand.NewPCG(11, 27))
	for i := range data {
		data[i] = byte(rng.Uint32())
	}
	b := newBuilder(testKeys(t))
	first, _ := b.added.get(b.content(mediaBlock, data))
	initial := b.size
	next := b.content(mediaBlock, append([]byte{1, 2, 3}, data...))
	if b.err != nil || len(first.refs) < 50 || b.size-initial > 200<<10 {
		t.Fatalf("unexpected chunk sharing: %d %d %v", len(first.refs), b.size-initial, b.err)
	}
	r := reader{get: b.added.get, budget: maxFrame, nodes: maxBlocks}
	v, err := r.read(next, 0)
	if err != nil || v.(string)[3:] != string(data) {
		t.Fatal("chunk replay")
	}
}

func syntheticHistory(n int) []map[string]string {
	rows := make([]map[string]string, n)
	rng := rand.New(rand.NewPCG(2026, 12))
	for i := range rows {
		var content strings.Builder
		fmt.Fprintf(&content, "Step %d \n", i)
		for range 55 {
			fmt.Fprintf(&content, "  file_%X: field=%08x\n", rng.Uint32(), rng.Uint32())
		}
		rows[i] = map[string]string{"role": []string{"user", "assistant", "tool"}[i%3], "content": content.String()}
	}
	return rows
}

// TestStorageReplay is an offline, deterministic harness. It reports the cost
// of new authenticated block frames separately from queue and SQL overhead.
func TestStorageReplay(t *testing.T) {
	k := testKeys(t)
	all := make(blocks)
	var stored, logical int
	run := func(name string, history []map[string]string, maxNew int) {
		t.Helper()
		raw := mustJSON(t, map[string]any{"messages": history, "model": "synthetic"})
		b := newBuilder(k)
		root := b.document(raw)
		if b.err != nil {
			t.Fatal(b.err)
		}
		var added, frames, textBytes int
		for id, data := range b.added {
			if old, ok := all[id]; ok {
				if !bytes.Equal(old, data) {
					t.Fatal("collision")
				}
				continue
			}
			all[id] = data
			encoded, err := k.seal(id.String(), data)
			if err != nil {
				t.Fatal(err)
			}
			added += len(encoded)
			frames++
			if data[0] == textBlock {
				textBytes += len(data) - 2
			}
		}
		got, err := reconstruct(all.get, root)
		if err != nil {
			t.Fatal(err)
		}
		assertJSON(t, raw, got)
		if added > maxNew {
			t.Fatalf("%s rewrote history: %d", name, added)
		}
		logical += len(raw)
		stored += added
		t.Logf("%-9s JSON=%d new_text=%d new_blocks=%d encrypted_bytes=%d", name, len(raw), textBytes, frames, added)
	}
	history := syntheticHistory(512)
	run("base", history, 2<<20)
	run("repeat", history, 0)
	history = append(history, map[string]string{"role": "user", "content": "Please explain the last result."})
	run("append", history, 8192)
	branch := append([]map[string]string(nil), history...)
	history[12] = map[string]string{"role": "user", "content": "Amend this earlier instruction."}
	run("edit", history, 8192)
	branch[512] = map[string]string{"role": "user", "content": "Take a different approach."}
	run("branch", branch, 8192)
	t.Logf("logical=%d encrypted_block_bytes=%d", logical, stored)
}

func TestStreamPagesAndOmissions(t *testing.T) {
	b := newBuilder(testKeys(t))
	const n = 2048
	frames := make([][]byte, n)
	for i := range frames {
		frames[i] = []byte(fmt.Sprintf(`{"type":"response.output_text.delta","item_id":"it","event_id":"ev_%d","sequence_number":%d,"output_index":0,"content_index":0,"delta":"yes "}`, i, i))
	}
	got := replay(t, b, b.stream(frames))
	assertJSON(t, append(append([]byte{'['}, bytes.Join(frames, []byte(","))...), ']'), got)
	if len(b.added) > 12 || countPayload(b.added, textBlock, strings.Repeat("yes ", n)) != 1 {
		t.Fatal("expected one text block and paged event data")
	}
	var pack int
	for id, data := range b.added {
		frame, err := b.keys.seal("block"+id.String(), data)
		if err != nil {
			t.Fatal(err)
		}
		pack += len(frame) + 36
	}
	t.Logf("deltas=%d blocks=%d JSON=%d pack=%d", n, len(b.added), len(got), pack)

	b = newBuilder(testKeys(t))
	got = replay(t, b, b.stream([][]byte{
		[]byte(`{"type":"response.function_call_arguments.delta","item_id":"a","output_index":1,"delta":"{\"clientSec"}`),
		[]byte(`{"type":"response.function_call_arguments.delta","item_id":"b","output_index":2,"delta":"hello"}`),
		[]byte(`{"type":"response.function_call_arguments.delta","output_index":1,"delta":"ret\":\"never-save\"}"}`),
		[]byte(`{"data":{"clientAuthToken":"never-save","xApiKey":"never-save","userPassword":"never-save","URL":"https://example.test/path?access_token=never-save","encryptedContent":"never-save"}}`),
	}))
	if b.redactions != 7 || bytes.Contains(got, []byte("never-save")) || !bytes.Contains(got, []byte("hello")) {
		t.Fatalf("incorrect stream redactions: %.250s", got)
	}
	for _, block := range b.added {
		if bytes.Contains(block, []byte("never-save")) {
			t.Fatal("sensitive content present in a block")
		}
	}
}

func TestStreamMetadataPages(t *testing.T) {
	b := newBuilder(testKeys(t))
	frames := make([][]byte, 1024)
	for i := range frames {
		frames[i] = []byte(fmt.Sprintf(`{"type":"response.output_text.delta","delta":"雪","obfuscation":"%013x","other":"%032x","sequence_number":%d}`, i, i, i))
	}
	got := replay(t, b, b.stream(frames))
	assertJSON(t, append(append([]byte{'['}, bytes.Join(frames, []byte(","))...), ']'), got)
	// One joined text block, four event pages and their parent.
	if len(b.added) != 6 || countPayload(b.added, textBlock, strings.Repeat("雪", len(frames))) != 1 {
		t.Fatalf("unexpected blocks for %d events: %d", len(frames), len(b.added))
	}

	b = newBuilder(testKeys(t))
	long := strings.Repeat("a", 33)
	got = replay(t, b, b.stream([][]byte{
		[]byte(fmt.Sprintf(`{"other":%q,"audio":"QUJDRA==","obfuscation":"password=never-save","token":"never-save"}`, long)),
	}))
	if b.redactions != 2 || bytes.Contains(got, []byte("never-save")) || countPayload(b.added, textBlock, long) != 1 || countPayload(b.added, mediaBlock, "ABCD") != 1 {
		t.Fatalf("screening, size boundary or attachment changed: %s", got)
	}
	for _, raw := range b.added {
		if bytes.Contains(raw, []byte("never-save")) {
			t.Fatal("unsafe short field stored")
		}
	}
}

func TestStreamProviderLanes(t *testing.T) {
	for name, template := range map[string]string{
		"wrapped":   `{"response":{"responseId":"r","candidates":[{"index":2,"content":{"parts":[{"text":%q}]}}]}}`,
		"thought":   `{"candidates":[{"content":{"parts":[{"thought":true,"text":%q}]}}]}`,
		"step":      `{"event_type":"step.delta","index":2,"delta":{"type":"text","text":%q}}`,
		"summary":   `{"event_type":"step.delta","index":2,"delta":{"type":"thought_summary","content":{"type":"text","text":%q}}}`,
		"arguments": `{"event_type":"step.delta","index":2,"delta":{"type":"arguments_delta","arguments":%q}}`,
		"content":   `{"type":"content.delta","step_index":2,"content_index":0,"delta":{"text":%q}}`,
		"refusal":   `{"choices":[{"index":2,"delta":{"refusal":%q}}]}`,
		"reasoning": `{"choices":[{"index":2,"delta":{"reasoning":%q}}]}`,
		"partial":   `{"response":{"candidates":[{"content":{"parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.q","stringValue":%q}]}}]}}]}}`,
		"snake":     `{"candidates":[{"content":{"parts":[{"function_call":{"partial_args":[{"json_path":"$.q","string_value":%q}]}}]}}]}`,
	} {
		t.Run(name, func(t *testing.T) {
			makeFrames := func(a, z string) [][]byte {
				return [][]byte{[]byte(fmt.Sprintf(template, a)), []byte(fmt.Sprintf(template, z))}
			}
			b := newBuilder(testKeys(t))
			frames := makeFrames("hello ", "world")
			got := replay(t, b, b.stream(frames))
			assertJSON(t, append(append([]byte{'['}, bytes.Join(frames, []byte(","))...), ']'), got)
			if countPayload(b.added, textBlock, "hello world") != 1 {
				t.Fatal("unjoined text")
			}
			b = newBuilder(testKeys(t))
			got = replay(t, b, b.stream(makeFrames("passwo", "rd=never-save")))
			if b.redactions != 2 || bytes.Contains(got, []byte("never-save")) {
				t.Fatalf("unsafe split text: %s", got)
			}
			for _, raw := range b.added {
				if bytes.Contains(raw, []byte("never-save")) {
					t.Fatal("split secret stored")
				}
			}
		})
	}
}

func TestStreamParallelProviderLanes(t *testing.T) {
	frames := [][]byte{
		[]byte(`{"response":{"responseId":"r","candidates":[{"content":{"parts":[{"text":"passwo","thought":true}]}}]}}`),
		[]byte(`{"response":{"responseId":"s","candidates":[{"content":{"parts":[{"text":"other","thought":true}]}}]}}`),
		[]byte(`{"response":{"responseId":"r","candidates":[{"content":{"parts":[{"text":"safe"}]}}]}}`),
		[]byte(`{"response":{"candidates":[{"content":{"parts":[{"text":"rd=never-save","thought":true}]}}]}}`),
		[]byte(`{"event_type":"step.delta","index":0,"delta":{"arguments":"Bearer "}}`),
		[]byte(`{"event_type":"step.delta","index":1,"delta":{"arguments":"second"}}`),
		[]byte(`{"event_type":"step.delta","index":0,"delta":{"arguments":"never-save"}}`),
		[]byte(`{"candidates":[{"content":{"parts":[{"functionCall":{"id":"call-A","partialArgs":[{"jsonPath":"$.q","stringValue":"passwo","willContinue":true}],"willContinue":true}}]}}]}`),
		[]byte(`{"candidates":[{"content":{"parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.other","stringValue":"third"},{"jsonPath":"$.q","stringValue":"rd=never-save"},{"jsonPath":"$.password","stringValue":"never-save"}],"willContinue":false}}]}}]}`),
	}
	b := newBuilder(testKeys(t))
	got := replay(t, b, b.stream(frames))
	if b.redactions != 7 || bytes.Contains(got, []byte("never-save")) {
		t.Fatalf("redactions=%d, %s", b.redactions, got)
	}
	for _, want := range []string{"safe", "other", "second", "third"} {
		if countPayload(b.added, textBlock, want) != 1 {
			t.Fatalf("merged %s into a parallel response", want)
		}
	}
}

func TestStreamPartialCallIDs(t *testing.T) {
	b := newBuilder(testKeys(t))
	frames := [][]byte{
		[]byte(`{"candidates":[{"content":{"parts":[{"functionCall":{"partialArgs":[{"jsonPath":"$.q","stringValue":"passwo"}],"willContinue":true}}]}}]}`),
		[]byte(`{"candidates":[{"content":{"parts":[{"functionCall":{"id":"first","partialArgs":[{"jsonPath":"$.q","stringValue":"rd="}],"willContinue":true}}]}}]}`),
		[]byte(`{"candidates":[{"content":{"parts":[{"functionCall":{"id":"second","partialArgs":[{"jsonPath":"$.q","stringValue":"safe"}],"willContinue":true}}]}}]}`),
		[]byte(`{"candidates":[{"content":{"parts":[{"functionCall":{"id":"second","partialArgs":[{"jsonPath":"$.q","stringValue":" text"}],"willContinue":false}},{"functionCall":{"id":"first","partialArgs":[{"jsonPath":"$.q","stringValue":"never-save"}],"willContinue":false}}]}}]}`),
	}
	got := replay(t, b, b.stream(frames))
	if b.redactions != 3 || bytes.Contains(got, []byte("never-save")) || countPayload(b.added, textBlock, "safe text") != 1 {
		t.Fatalf("late or interleaved tool ID: %s", got)
	}
}

func TestMemoValidatesActualBytes(t *testing.T) {
	r := Fixture(t)
	history := syntheticHistory(512)
	history[42]["id"] = "same"
	history[42]["password"] = "unsafe"
	all := make(blocks)
	var first ID
	for i := range 3 {
		if i == 2 {
			history[42]["content"] = "edited"
		}
		raw := mustJSON(t, map[string]any{"messages": history})
		b := r.builder(len(raw))
		root := b.document(raw)
		if b.err != nil || b.redactions != 1 || (i == 1 && (len(b.added) != 0 || root != first)) || (i == 2 && root == first) {
			t.Fatalf("unexpected memo reuse in step %d: %v", i, b.err)
		}
		for id, data := range b.added {
			all[id] = data
		}
		got, err := reconstruct(all.get, root)
		if err != nil || bytes.Contains(got, []byte("unsafe")) || ojson.GetBytesNoCopy(got, "messages.42.content").Str != history[42]["content"] {
			t.Fatalf("incorrect replay in step %d: %v", i, err)
		}
		first = root
		b.publish()
		b.release()
	}
}
