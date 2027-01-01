package marketplace

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/consize-oss/consize/pkg/plugin"
)

func TestProviderDenialSurvivesTheProcessBoundary(t *testing.T) {
	sent := Response{Protocol: Protocol, Error: "fixture", Denial: &plugin.FailureDetails{Code: "forbidden", Identity: "writer-context"}}
	raw, err := json.Marshal(sent)
	if err != nil {
		t.Fatal(err)
	}
	var received Response
	if err := json.Unmarshal(raw, &received); err != nil {
		t.Fatal(err)
	}
	err = responseError("fixture", received)
	var failure *plugin.RuntimeError
	if !plugin.ProviderDenied(err) || !errors.As(err, &failure) || failure.Provider.Identity != "writer-context" {
		t.Fatalf("%v", err)
	}
	// Only a refusal is passed on as one.
	received.Denial = &plugin.FailureDetails{Code: "server"}
	if plugin.ProviderDenied(responseError("fixture", received)) {
		t.Fatal("a server failure became a denial")
	}
}
