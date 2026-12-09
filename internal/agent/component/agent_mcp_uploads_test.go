package component

import (
	"encoding/base64"
	"encoding/json"
	"testing"

	"ragflow/internal/agent/runtime"
	"ragflow/internal/storage"
)

func TestUploadsVariableLinksOnlyTheCallersUploads(t *testing.T) {
	factory := storage.GetStorageFactory()
	original := factory.GetStorage()
	memory := storage.NewMemoryStorage()
	if err := memory.Put(t.Context(), "user-1-downloads", "abc", []byte("content")); err != nil {
		t.Fatal(err)
	}
	factory.SetStorage(memory)
	t.Cleanup(func() { factory.SetStorage(original) })

	state := runtime.NewCanvasState("run", "task")
	if got, err := uploadsVariable(t.Context(), state, "user-1"); err != nil || got != "" {
		t.Fatalf("no uploads: got %q, %v", got, err)
	}
	// []any of maps is what a state restored from JSON holds.
	state.SetSys("uploads", []any{map[string]interface{}{"id": "abc", "name": "výpis R02.pdf", "size": float64(7), "created_by": "user-1"}})
	encoded, err := uploadsVariable(t.Context(), state, "user-1")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("not base64url: %v", err)
	}
	var links []struct {
		Name string `json:"name"`
		Size int64  `json:"size"`
		URL  string `json:"url"`
	}
	if err := json.Unmarshal(raw, &links); err != nil {
		t.Fatal(err)
	}
	if len(links) != 1 || links[0].Name != "výpis R02.pdf" || links[0].Size != 7 || links[0].URL == "" {
		t.Fatalf("unexpected links: %+v", links)
	}
	if _, err := uploadsVariable(t.Context(), state, "user-2"); err == nil {
		t.Fatal("another user's upload must not be linked")
	}
}
