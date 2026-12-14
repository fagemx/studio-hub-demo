package project

import (
	"encoding/json"
	"testing"

	"github.com/google/uuid"
)

func TestCreativeRecipeComparisonUsesJSONSemanticsAndLegacyFields(t *testing.T) {
	t.Parallel()
	character := uuid.New()
	shot := ProjectShot{ShotKey: "S01", Title: "title", Track: "video", DurationMs: 3000,
		Provider: "builtin_studio", Capability: "studio.card", Prompt: "prompt", Narration: "narration", CharacterItemID: &character,
		ParamsJSON: json.RawMessage(`{"volume":1.0,"position":{"y":2,"x":4}}`)}
	base := map[string]any{
		"shot_key": "S01", "shot_title": "title", "track": "video", "duration_ms": 3000,
		"provider": "builtin_studio", "capability": "studio.card", "prompt": "prompt", "narration": "narration",
		"params":    map[string]any{"position": map[string]any{"x": 4, "y": 2}, "volume": 1},
		"character": map[string]any{"id": character.String()},
	}
	legacy, err := json.Marshal(base)
	if err != nil {
		t.Fatal(err)
	}
	if !recipeMatchesShot(legacy, shot) {
		t.Fatal("unchanged legacy worker recipe was marked stale")
	}
	nested, err := json.Marshal(map[string]any{"shot_recipe": shotRecipeSnapshot(shot)})
	if err != nil {
		t.Fatal(err)
	}
	if !recipeMatchesShot(nested, shot) {
		t.Fatal("JSONB numeric/key normalization changed creative equality")
	}
	shot.ParamsJSON = json.RawMessage(`{"volume":0.5,"position":{"x":4,"y":2}}`)
	if recipeMatchesShot(legacy, shot) || recipeMatchesShot(nested, shot) {
		t.Fatal("changed creative params were accepted as current")
	}
}
