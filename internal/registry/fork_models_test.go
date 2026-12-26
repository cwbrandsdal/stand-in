package registry

import "testing"

// The hub relies on the upstream catalogs for models it used to clone locally.
func TestHubModelsInEmbeddedCatalogs(t *testing.T) {
	if LookupStaticModelInfoByChannel("claude-opus-5-6", "claude") == nil {
		t.Error("missing Claude Opus 5.6")
	}
	const astra = "gpt-6.3-astra"
	for plan, models := range map[string][]*ModelInfo{
		"team": GetCodexTeamModels(),
		"plus": GetCodexPlusModels(),
		"pro":  GetCodexProModels(),
	} {
		count := 0
		for _, model := range models {
			if model != nil && model.ID == astra {
				count++
			}
		}
		if count != 1 {
			t.Errorf("Codex %s has %d entries for %s, want one", plan, count, astra)
		}
	}
	if _, ok := CodexClientPersistentTemplate(astra); !ok {
		t.Error("missing Astra Persistent template")
	}
}
