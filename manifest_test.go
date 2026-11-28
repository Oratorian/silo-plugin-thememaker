package main

import (
	"encoding/json"
	"testing"

	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/config"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/manifest"
)

func TestLegacyLibraryIDDoesNotRenderASettingsField(t *testing.T) {
	m, err := manifest.Load(manifestJSON)
	if err != nil {
		t.Fatal(err)
	}
	schema := config.FindSchema(m.GetGlobalConfigSchema(), "thememaker")
	var document struct {
		Properties map[string]json.RawMessage
	}
	if err := json.Unmarshal([]byte(schema.GetJsonSchema()), &document); err != nil {
		t.Fatal(err)
	}
	if _, exists := document.Properties["library_id"]; exists {
		t.Fatal("Silo infers a visible field for properties declared in the settings schema")
	}
	for _, field := range schema.GetAdminForm().GetFields() {
		if field.GetKey() == "library_id" {
			t.Fatal("the legacy ID is still an explicit settings field")
		}
	}
	if err := config.ValidateManifestGlobalValue(m, "thememaker", map[string]any{"library_id": "42"}); err != nil {
		t.Fatalf("legacy values should still be accepted during upgrades: %v", err)
	}
}
