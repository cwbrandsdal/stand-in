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

func TestForkModelsInEmbeddedRoutingCatalog(t *testing.T) {
	for name, models := range map[string][]*ModelInfo{
		"codex-team": GetCodexTeamModels(),
		"codex-plus": GetCodexPlusModels(),
		"codex-pro":  GetCodexProModels(),
	} {
		ids := modelIDs(models)
		for _, fork := range forkModels {
			at, base := indexOf(ids, fork.ID), indexOf(ids, fork.Base)
			if at < 0 {
				t.Fatalf("%s: %s missing from %v", name, fork.ID, ids)
			}
			if at > base {
				t.Fatalf("%s: %s at %d should precede base %s at %d", name, fork.ID, at, fork.Base, base)
			}
			if got := LookupStaticModelInfo(fork.ID); got == nil || got.DisplayName != fork.DisplayName {
				t.Fatalf("%s: static lookup of %s = %+v", name, fork.ID, got)
			}
		}
	}
	// Sections without the base model gain nothing.
	if ids := modelIDs(GetCodexFreeModels()); indexOf(ids, "gpt-6.2-astra") >= 0 {
		t.Fatalf("codex-free should not gain gpt-6.2-astra: %v", ids)
	}
}

func TestForkModelsYieldToUpstreamDefinitions(t *testing.T) {
	upstream := &ModelInfo{ID: "gpt-6.2-sol", DisplayName: "Upstream Sol"}
	section := addForkModelsToSection([]*ModelInfo{upstream, {ID: "gpt-6.1-sol"}, {ID: "gpt-6-astra"}})
	ids := modelIDs(section)
	if len(ids) != 4 || indexOf(ids, "gpt-6.2-astra") != 2 {
		t.Fatalf("ids = %v, want only gpt-6.2-astra added before gpt-6-astra", ids)
	}
	if section[0] != upstream {
		t.Fatalf("upstream gpt-6.2-sol definition was replaced")
	}
}

func TestForkModelsInCodexClientCatalog(t *testing.T) {
	data := GetCodexClientModelsJSON()
	if err := ValidateCodexClientModelsJSON(data); err != nil {
		t.Fatalf("catalog with fork models is invalid: %v", err)
	}
	for _, fork := range forkModels {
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
	}

	// A second pass adds nothing, so refreshes stay stable.
	if again := addForkCodexClientModels(data); string(again) != string(data) {
		t.Fatalf("adding fork models twice changed the catalog")
	}
}
