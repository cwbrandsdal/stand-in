package registry

import (
	"testing"

	"github.com/MoeForge/moego/ojson"
)

func modelIDs(models []*ModelInfo) []string {
	ids := make([]string, 0, len(models))
	for _, model := range models {
		ids = append(ids, model.ID)
	}
	return ids
}

func indexOf(ids []string, id string) int {
	for i, candidate := range ids {
		if candidate == id {
			return i
		}
	}
	return -1
}

func TestForkClaudeOpus56(t *testing.T) {
	const id = "claude-opus-5-6"
	got := LookupStaticModelInfoByChannel(id, "claude")
	if got == nil || got.DisplayName != "Claude Opus 5.6" || got.OwnedBy != "anthropic" ||
		got.ContextLength != 1000000 || got.MaxCompletionTokens != 128000 || got.Thinking == nil || !got.Thinking.DynamicAllowed {
		t.Fatalf("unexpected Claude routing definition: %+v", got)
	}

	base := &ModelInfo{ID: "claude-opus-5-5", Thinking: &ThinkingSupport{Levels: []string{"medium", "high"}}}
	data := &staticModelsJSON{Claude: []*ModelInfo{base}, CodexPro: []*ModelInfo{base}}
	addForkModels(data)
	addForkModels(data)
	if len(data.Claude) != 2 || data.Claude[0].ID != id || data.Claude[1] != base || len(data.CodexPro) != 1 {
		t.Fatalf("unexpected models after refresh: claude=%v codex=%v", modelIDs(data.Claude), modelIDs(data.CodexPro))
	}
	data.Claude[0].Thinking.Levels[0] = "low"
	if base.Thinking.Levels[0] != "medium" {
		t.Fatal("Opus 5.6 shares thinking metadata with 5.5")
	}

	upstream := &ModelInfo{ID: id, DisplayName: "Upstream Opus"}
	data.Claude = []*ModelInfo{base, upstream}
	addForkModels(data)
	if len(data.Claude) != 2 || data.Claude[1] != upstream {
		t.Fatal("upstream Opus 5.6 should take precedence")
	}
}

func TestForkModelsInEmbeddedRoutingCatalog(t *testing.T) {
	for name, models := range map[string][]*ModelInfo{
		"codex-team": GetCodexTeamModels(),
		"codex-plus": GetCodexPlusModels(),
		"codex-pro":  GetCodexProModels(),
	} {
		ids := modelIDs(models)
		for _, fork := range forkCodexModels {
			at, base := indexOf(ids, fork.ID), indexOf(ids, fork.Base)
			if at < 0 {
				t.Fatalf("%s: %s missing from %v", name, fork.ID, ids)
			}
			if at > base {
				t.Fatalf("%s: %s at %d should precede base %s at %d", name, fork.ID, at, fork.Base, base)
			}
			got := LookupStaticModelInfo(fork.ID)
			if got == nil || got.DisplayName != fork.DisplayName || got.Version != fork.Version || got.Created != fork.Created.Unix() {
				t.Fatalf("%s: static lookup of %s = %+v", name, fork.ID, got)
			}
		}
	}
	// Sections without the base model gain nothing.
	if ids := modelIDs(GetCodexFreeModels()); indexOf(ids, "gpt-6.3-astra") >= 0 {
		t.Fatalf("codex-free should not gain gpt-6.3-astra: %v", ids)
	}
}

func TestForkModelsYieldToUpstreamDefinitions(t *testing.T) {
	upstream := &ModelInfo{ID: "gpt-6.3-astra", DisplayName: "Upstream Astra"}
	section := addForkModelsToSection([]*ModelInfo{upstream, {ID: "gpt-6.2-astra"}}, forkCodexModels)
	ids := modelIDs(section)
	if len(ids) != 2 || section[0] != upstream {
		t.Fatalf("ids = %v, upstream gpt-6.3-astra definition should be kept unchanged", ids)
	}

	section = addForkModelsToSection([]*ModelInfo{{ID: "gpt-6.2-sol"}, {ID: "gpt-6.2-astra"}}, forkCodexModels)
	if ids = modelIDs(section); len(ids) != 3 || indexOf(ids, "gpt-6.3-astra") != 1 {
		t.Fatalf("ids = %v, want gpt-6.3-astra added before gpt-6.2-astra", ids)
	}
}

func TestForkModelsInCodexClientCatalog(t *testing.T) {
	data := GetCodexClientModelsJSON()
	if err := ValidateCodexClientModelsJSON(data); err != nil {
		t.Fatalf("catalog with fork models is invalid: %v", err)
	}
	for _, fork := range forkCodexModels {
		entry := ojson.GetBytes(data, `models.#(slug=="`+fork.ID+`")`)
		if !entry.Exists() {
			t.Fatalf("Codex client catalog lacks %s", fork.ID)
		}
		if got := entry.Get("display_name").String(); got != fork.ClientDisplayName {
			t.Fatalf("%s display_name = %q, want %q", fork.ID, got, fork.ClientDisplayName)
		}
		if got := entry.Get("availability_nux").Type; got != ojson.Null {
			t.Fatalf("%s availability_nux should be null", fork.ID)
		}
		base := ojson.GetBytes(data, `models.#(slug=="`+fork.Base+`")`)
		if entry.Get("base_instructions").String() != base.Get("base_instructions").String() {
			t.Fatalf("%s should copy base_instructions from %s", fork.ID, fork.Base)
		}
		if CodexClientModelUsesResponsesLite(fork.ID) != CodexClientModelUsesResponsesLite(fork.Base) {
			t.Fatalf("%s responses-lite flag should match %s", fork.ID, fork.Base)
		}
		if got, want := CodexClientModelThinkingLevels(fork.ID), CodexClientModelThinkingLevels(fork.Base); len(want) == 0 || len(got) != len(want) {
			t.Fatalf("%s thinking levels = %v, want %v", fork.ID, got, want)
		}
	}

	// A second pass adds nothing, so refreshes stay stable.
	if again := addForkCodexClientModels(data); string(again) != string(data) {
		t.Fatalf("adding fork models twice changed the catalog")
	}
}
