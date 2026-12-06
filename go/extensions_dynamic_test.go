package cstx

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/chainreactors/libcstx/go/proto/cstxproto"
)

func findNodeSchema(catalog *cstxproto.NodeTypeCatalog, nodeType string) *cstxproto.NodeType {
	for _, entry := range catalog.GetSchemas() {
		if entry.GetMetadata().GetFields()["node_type"].GetStringValue() == nodeType {
			return entry
		}
	}
	return nil
}

// What a Go consumer can ask about a type it declared at runtime.
//
// No generated message type exists for `acme.Asset` and none can, because the
// type is declared by a document that ships as test data — so registering it
// is the whole story, and the runtime must answer for it exactly as it does
// for a built-in. Writing and reading one is `TestDynamicExtensionConformance`
// next door, against the same document; this covers the registration surface
// that test does not touch.
func TestDynamicExtensionRegistration(t *testing.T) {
	ctx := context.Background()
	fixture := loadDynamicFixture(t)
	runtime := openDynamicRuntime(t, fixture)

	catalog, err := runtime.Extensions.Schemas(ctx)
	if err != nil {
		t.Fatalf("schemas: %v", err)
	}
	schema := findNodeSchema(catalog, "acme_asset")
	if schema == nil {
		t.Fatalf("schemas missing acme_asset: %v", catalog.GetNodeTypes())
	}

	var document struct {
		Nodes map[string]struct {
			Message string `json:"message"`
		} `json:"nodes"`
	}
	if err := json.Unmarshal(fixture.Document, &document); err != nil {
		t.Fatalf("document: %v", err)
	}

	want := "type.googleapis.com/" + document.Nodes["acme_asset"].Message
	if schema.GetTypeUrl() != want {
		t.Fatalf("type_url = %q; want %q", schema.GetTypeUrl(), want)
	}

	// A type the document never declared is not registered by accident.
	if findNodeSchema(catalog, "acme_absent") != nil {
		t.Fatal("schemas unexpectedly contains acme_absent")
	}
}
