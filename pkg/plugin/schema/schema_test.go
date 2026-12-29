package schema

import (
	_ "embed"
	"encoding/json"
	"testing"
)

//go:embed plugin-manifest.schema.json
var manifestSchema []byte

func TestManifestSchemaIsMachineReadable(t *testing.T) {
	var document struct {
		Schema   string                     `json:"$schema"`
		ID       string                     `json:"$id"`
		Required []string                   `json:"required"`
		Props    map[string]json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal(manifestSchema, &document); err != nil {
		t.Fatalf("manifest schema is not valid JSON: %v", err)
	}
	if document.Schema != "https://json-schema.org/draft/2020-12/schema" || document.ID == "" {
		t.Fatalf("manifest schema lacks a versioned JSON Schema identity: %#v", document)
	}
	for _, field := range []string{"id", "display_name", "version", "category", "capabilities", "runtime"} {
		if _, ok := document.Props[field]; !ok {
			t.Errorf("schema is missing property %q", field)
		}
		found := false
		for _, required := range document.Required {
			if required == field {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("schema does not require %q", field)
		}
	}
}
