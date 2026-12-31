package safelog

import (
	"reflect"
	"strings"
	"testing"
)

func TestFieldsRedactsSensitiveKeysRecursivelyAndDetaches(t *testing.T) {
	input := map[string]any{
		"authorization": "Bearer hidden", "client-secret": "hidden", "ordinary": "visible",
		"nested": map[string]any{"api_key": "hidden", "region": "west"},
	}
	out := Fields(input)
	if out["authorization"] != redacted || out["client-secret"] != redacted || out["ordinary"] != "visible" {
		t.Fatalf("unexpected redaction result: %#v", out)
	}
	nested, ok := out["nested"].(map[string]any)
	if !ok || nested["api_key"] != redacted || nested["region"] != "west" {
		t.Fatalf("nested values not safely copied: %#v", out["nested"])
	}
	nested["region"] = "changed"
	if input["nested"].(map[string]any)["region"] != "west" {
		t.Fatal("output aliases caller input")
	}
}

func TestFieldsBoundsDepthStringsCollectionsAndFieldCount(t *testing.T) {
	deep := any("end")
	for i := 0; i < maxDepth+1; i++ {
		deep = map[string]any{"child": deep}
	}
	fields := map[string]any{"deep": deep, "long": strings.Repeat("x", maxString+10), "many": make([]any, maxFields+1)}
	for i := 0; i < maxFields+1; i++ {
		fields["field"+string(rune('a'+i))] = i
	}
	out := Fields(fields)
	if len(out) > maxFields+1 {
		t.Fatalf("output field count was not bounded: %d", len(out))
	}
	if !reflect.DeepEqual(out["_truncated"], true) {
		t.Fatal("expected field truncation marker")
	}
	// Which keys survive truncation depends on map order, so bound the long
	// string in a call that is not truncated.
	got, ok := Fields(map[string]any{"long": strings.Repeat("x", maxString+10)})["long"].(string)
	if !ok || len(got) > maxString+3 {
		t.Fatalf("string was not bounded: %q", got)
	}
}

type secretStringer struct{}

func (secretStringer) String() string { return "sensitive" }

func TestFieldsDoesNotInvokeUnknownStringer(t *testing.T) {
	if got := Fields(map[string]any{"value": secretStringer{}})["value"]; got != "[UNSUPPORTED_VALUE]" {
		t.Fatalf("unknown value escaped: %#v", got)
	}
}
