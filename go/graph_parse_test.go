package cstx

import (
	"testing"

	"github.com/chainreactors/libcstx/go/proto/cstxproto"
	"google.golang.org/protobuf/types/known/structpb"
)

// The native accelerator is only half of an ingest: Parse returns a batch the
// caller feeds through the same AddNodes/Link path a parser in any language
// uses. This walks that whole path, because either half alone passing does not
// show the batch is actually writable.
func TestParseAddNodesLink(t *testing.T) {
	rt := openRuntime(t)
	ctx := testContext

	data := []byte(`{"ip":"198.51.100.1","port":"443","protocol":"https","host":"example.com","uri":"/","title":"hello"}` + "\n")
	batch, records, err := rt.Graph.Parse(ctx, &cstxproto.ParserPayload{
		Plugin:   "easm",
		Artifact: "gogo",
		Data:     data,
	})
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if records != 1 {
		t.Fatalf("records = %d; want 1", records)
	}
	// One gogo record yields an ip, a cidr, a port and an app.
	if len(batch.Nodes) != 4 {
		t.Fatalf("parsed %d nodes; want 4", len(batch.Nodes))
	}

	affected, err := rt.Graph.Write(ctx, batch, cstxproto.WriteMode_WRITE_MODE_MERGE)
	if err != nil {
		t.Fatalf("add nodes: %v", err)
	}
	if affected != 4 {
		t.Fatalf("affected = %d; want 4", affected)
	}

	ids := make([]string, 0, len(batch.Nodes))
	for _, node := range batch.Nodes {
		ids = append(ids, node.GetId())
	}
	link, err := rt.Graph.Link(ctx, ids, "graph_parse_test")
	if err != nil {
		t.Fatalf("link: %v", err)
	}
	if len(link.RelationshipIds) == 0 {
		t.Fatalf("link created no relationships: %+v", link)
	}

	node, err := rt.Graph.Node(ctx, ids[0])
	if err != nil {
		t.Fatalf("node: %v", err)
	}
	if node.GetValue().GetNodeType() != "ip" {
		t.Fatalf("node type = %q; want ip", node.GetValue().GetNodeType())
	}
}

// Parse is the accelerator, not the write: an unenabled extension has no
// registered parser to dispatch to, and the batch is not committed either way.
func TestParseWithoutEnabledExtension(t *testing.T) {
	rt, err := Open(testContext, &cstxproto.RuntimeConfig{ProjectId: "sdk-go-parse-disabled"})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	_, _, err = rt.Graph.Parse(testContext, &cstxproto.ParserPayload{
		Plugin:   "easm",
		Artifact: "gogo",
		Data:     []byte(`{"ip":"127.0.0.1","port":"443"}` + "\n"),
	})
	if err == nil {
		t.Fatal("parse without an enabled extension reported success")
	}
	count, err := rt.Graph.NodeCount(testContext)
	if err != nil {
		t.Fatalf("node count: %v", err)
	}
	if count != 0 {
		t.Fatalf("node count = %d; want 0", count)
	}
}

func TestIngestNativeMatchesParseWriteLinkAndTracksLastChange(t *testing.T) {
	rt := openRuntime(t)
	ctx := testContext

	data := []byte(`{"ip":"198.51.100.1","port":"443","protocol":"https","host":"example.com","uri":"/","title":"hello"}` + "\n")
	ann := &structpb.Struct{Fields: map[string]*structpb.Value{
		"task_id": structpb.NewStringValue("task-1"),
	}}
	res, err := rt.Graph.IngestNative(ctx, "gogo", data, ann)
	if err != nil {
		t.Fatalf("ingest native: %v", err)
	}
	if res.RecordsParsed != 1 {
		t.Fatalf("records parsed = %d; want 1", res.RecordsParsed)
	}
	if res.NewNodes != 4 {
		t.Fatalf("new nodes = %d; want 4", res.NewNodes)
	}
	if res.NewRelationships == 0 {
		t.Fatalf("expected linker relationships, got 0")
	}
	if len(res.ObservedNodeIds) != 4 {
		t.Fatalf("observed_node_ids = %v; want 4", res.ObservedNodeIds)
	}

	change, err := rt.LastChange(ctx)
	if err != nil {
		t.Fatalf("last change: %v", err)
	}
	if len(change.AddedNodeIds) != 4 {
		t.Fatalf("last_change.added_node_ids = %v; want 4", change.AddedNodeIds)
	}
	if len(change.AddedRelationshipIds) != int(res.NewRelationships) {
		t.Fatalf("last_change.added_relationship_ids = %d; want %d", len(change.AddedRelationshipIds), res.NewRelationships)
	}

	// Re-ingesting the same data produces 0 new/updated nodes but still reports
	// every parsed node ID in ObservedNodeIds.
	res2, err := rt.Graph.IngestNative(ctx, "gogo", data, ann)
	if err != nil {
		t.Fatalf("re-ingest native: %v", err)
	}
	if res2.NewNodes != 0 || res2.UpdatedNodes != 0 {
		t.Fatalf("re-ingest mutated graph: new=%d updated=%d", res2.NewNodes, res2.UpdatedNodes)
	}
	if len(res2.ObservedNodeIds) != 4 {
		t.Fatalf("re-ingest observed_node_ids = %v; want 4", res2.ObservedNodeIds)
	}

	node, err := rt.Graph.Node(ctx, res.NodeIds[0])
	if err != nil {
		t.Fatalf("read node: %v", err)
	}
	if got := node.GetAnnotations().GetFields()["task_id"].GetStringValue(); got != "task-1" {
		t.Fatalf("annotation task_id = %q; want task-1", got)
	}
}

func TestExtensionsGenerationTracksMutations(t *testing.T) {
	rt, err := Open(testContext, &cstxproto.RuntimeConfig{ProjectId: "sdk-go-ext-gen"})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = rt.Close() })

	if got := rt.Extensions.Generation(); got != 0 {
		t.Fatalf("initial generation = %d; want 0", got)
	}
	if err := rt.Extensions.Enable(testContext, "easm"); err != nil {
		t.Fatalf("enable easm: %v", err)
	}
	if got := rt.Extensions.Generation(); got != 1 {
		t.Fatalf("generation after enable = %d; want 1", got)
	}
}
