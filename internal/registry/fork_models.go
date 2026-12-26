package registry

import (
	"strings"
	"time"

	"github.com/MoeForge/moego/ojson"
	log "github.com/sirupsen/logrus"
)

// Fork-only model additions.
//
// Providers can ship models before the router-for-me/models catalogs list them. Clone a
// definition only in sections that have the base model and lack the new ID. Upstream
// definitions take precedence on refresh. Remove each entry once upstream lists it.
type forkModel struct {
	ID string
	// Base is the existing model whose definition is copied.
	Base string
	// DisplayName is the routing catalog name; ClientDisplayName is the Codex client catalog name.
	DisplayName       string
	ClientDisplayName string
	// Version and Description replace the base model's routing catalog values.
	Version     string
	Description string
	// Created is the release date stamped on the cloned routing entry.
	Created time.Time
}

var forkClaudeModels = []forkModel{
	{
		ID:          "claude-opus-5-6",
		Base:        "claude-opus-5-5",
		DisplayName: "Claude Opus 5.6",
		Description: "For long-running agentic coding and knowledge work",
		Created:     time.Date(2026, time.December, 21, 0, 0, 0, 0, time.UTC),
	},
}

var forkCodexModels = []forkModel{
	{
		ID:                "gpt-6.3-astra",
		Base:              "gpt-6.2-astra",
		DisplayName:       "GPT 6.3 Astra",
		ClientDisplayName: "GPT-6.3-Astra",
		Version:           "gpt-6.3",
		Description:       "GPT-6.3 Astra is our most capable model for your hardest projects, from start to finish.",
		Created:           time.Date(2026, time.December, 11, 0, 0, 0, 0, time.UTC),
	},
}

// addForkModels inserts missing models into their provider's routing sections.
// Each clone goes directly before its base so it sorts first among equals.
func addForkModels(data *staticModelsJSON) {
	if data == nil {
		return
	}
	data.Claude = addForkModelsToSection(data.Claude, forkClaudeModels)
	for _, section := range []*[]*ModelInfo{&data.CodexFree, &data.CodexTeam, &data.CodexPlus, &data.CodexPro} {
		*section = addForkModelsToSection(*section, forkCodexModels)
	}
}

func addForkModelsToSection(models []*ModelInfo, additions []forkModel) []*ModelInfo {
	present := make(map[string]struct{}, len(models))
	for _, model := range models {
		if model != nil {
			present[model.ID] = struct{}{}
		}
	}
	clonesByBase := make(map[string][]*ModelInfo)
	for _, fork := range additions {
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
			clone.Version = fork.Version
			clone.Description = fork.Description
			clone.Created = fork.Created.Unix()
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
	for _, fork := range forkCodexModels {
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
