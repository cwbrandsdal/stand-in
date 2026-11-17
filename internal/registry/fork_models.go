package registry

import (
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	log "github.com/sirupsen/logrus"
)

// Fork-only model additions.
//
// OpenAI can ship Codex models before the router-for-me/models catalogs list them, and the proxy
// routes only models its catalog knows. Each entry here clones an existing model's definition under
// a new ID, both in the routing catalog (models.json) and in the Codex client catalog
// (codex_client_models.json). A clone is added only when the catalog lacks the ID and has the base
// model, so the upstream definition wins as soon as it is published. Remove an entry once upstream
// lists the model.
type forkModel struct {
	ID string
	// Base is the existing model whose definition is copied.
	Base string
	// DisplayName is the routing catalog name; ClientDisplayName is the Codex client catalog name.
	DisplayName       string
	ClientDisplayName string
}

var forkModels = []forkModel{
	{ID: "gpt-6.2-astra", Base: "gpt-6-astra", DisplayName: "GPT 6.2 Astra", ClientDisplayName: "GPT-6.2-Astra"},
	{ID: "gpt-6.2-sol", Base: "gpt-6.1-sol", DisplayName: "GPT 6.2 Sol", ClientDisplayName: "GPT-6.2-Sol"},
}

// forkModelsCreated is the creation time stamped on cloned routing entries (2026-11-17, the release date).
var forkModelsCreated = time.Date(2026, time.November, 17, 0, 0, 0, 0, time.UTC).Unix()

// addForkModels inserts missing fork models into every Codex section that has their base model.
// Each clone goes directly before its base so it sorts first among equals.
func addForkModels(data *staticModelsJSON) {
	if data == nil {
		return
	}
	for _, section := range []*[]*ModelInfo{&data.CodexFree, &data.CodexTeam, &data.CodexPlus, &data.CodexPro} {
		*section = addForkModelsToSection(*section)
	}
}

func addForkModelsToSection(models []*ModelInfo) []*ModelInfo {
	present := make(map[string]struct{}, len(models))
	for _, model := range models {
		if model != nil {
			present[model.ID] = struct{}{}
		}
	}
	clonesByBase := make(map[string][]*ModelInfo)
	for _, fork := range forkModels {
		if _, exists := present[fork.ID]; exists {
			continue
		}
		for _, model := range models {
			if model == nil || model.ID != fork.Base {
				continue
			}
			clone := cloneModelInfo(model)
			clone.ID = fork.ID
			clone.DisplayName = fork.DisplayName
			clone.Created = forkModelsCreated
			clonesByBase[fork.Base] = append(clonesByBase[fork.Base], clone)
			break
		}
	}
	if len(clonesByBase) == 0 {
		return models
	}
	out := make([]*ModelInfo, 0, len(models)+len(clonesByBase))
	for _, model := range models {
		if model != nil {
			out = append(out, clonesByBase[model.ID]...)
		}
		out = append(out, model)
	}
	return out
}

// addForkCodexClientModels returns the Codex client catalog with missing fork models inserted
// before their base templates. It returns data unchanged when nothing is added or on any error.
func addForkCodexClientModels(data []byte) []byte {
	entries := ojson.GetBytes(data, "models").Array()
	present := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		present[entry.Get("slug").String()] = struct{}{}
	}

	clonesByBase := make(map[string][]string)
	for _, fork := range forkModels {
		if _, exists := present[fork.ID]; exists {
			continue
		}
		for _, entry := range entries {
			if entry.Get("slug").String() != fork.Base {
				continue
			}
			clone, errClone := cloneCodexClientModel(entry.Raw, fork)
			if errClone != nil {
				log.Warnf("registry: skip fork Codex client model %s: %v", fork.ID, errClone)
				break
			}
			clonesByBase[fork.Base] = append(clonesByBase[fork.Base], clone)
			break
		}
	}
	if len(clonesByBase) == 0 {
		return data
	}

	var models strings.Builder
	models.WriteByte('[')
	for i, entry := range entries {
		if i > 0 {
			models.WriteByte(',')
		}
		for _, clone := range clonesByBase[entry.Get("slug").String()] {
			models.WriteString(clone)
			models.WriteByte(',')
		}
		models.WriteString(entry.Raw)
	}
	models.WriteByte(']')

	doc := ojson.NewDoc(data)
	if errSet := doc.SetRaw("models", models.String()); errSet != nil {
		log.Warnf("registry: skip fork Codex client models: %v", errSet)
		return data
	}
	return doc.Bytes()
}

func cloneCodexClientModel(raw string, fork forkModel) (string, error) {
	doc := ojson.NewDocString(raw)
	if errSet := doc.Set("slug", fork.ID); errSet != nil {
		return "", errSet
	}
	if errSet := doc.Set("display_name", fork.ClientDisplayName); errSet != nil {
		return "", errSet
	}
	// The base model's upgrade notice names the base model, so the clone drops it.
	if errSet := doc.SetRaw("availability_nux", "null"); errSet != nil {
		return "", errSet
	}
	return doc.String(), nil
}
