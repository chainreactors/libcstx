package cstx

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/chainreactors/libcstx/go/proto/cstxproto"
)

func openEasmBenchRuntime(b *testing.B) *CSTX {
	b.Helper()
	ctx := context.Background()
	rt, err := Open(ctx, &cstxproto.RuntimeConfig{ProjectId: "bench"})
	if err != nil {
		b.Fatalf("open: %v", err)
	}
	b.Cleanup(func() { _ = rt.Close() })
	if err := rt.Extensions.Enable(ctx, "easm"); err != nil {
		b.Fatalf("enable easm: %v", err)
	}
	return rt
}

func gogoSamplePayload(lines int) []byte {
	var sb strings.Builder
	for i := range lines {
		sb.WriteString(`{"ip":"10.0.0.1","port":"`)
		sb.WriteString(strconv.Itoa(8000 + (i % 10)))
		sb.WriteString(`","protocol":"http"}` + "\n")
	}
	return []byte(sb.String())
}

func BenchmarkGraphParse(b *testing.B) {
	ctx := context.Background()
	rt := openEasmBenchRuntime(b)
	payload := &cstxproto.ParserPayload{
		Plugin:   "easm",
		Artifact: "gogo",
		Data:     gogoSamplePayload(100),
	}
	if _, _, err := rt.Graph.Parse(ctx, payload); err != nil {
		b.Fatalf("warmup parse: %v", err)
	}
	b.Run("Serial", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			if _, _, err := rt.Graph.Parse(ctx, payload); err != nil {
				b.Fatal(err)
			}
		}
	})
	b.Run("Parallel", func(b *testing.B) {
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				if _, _, err := rt.Graph.Parse(ctx, payload); err != nil {
					b.Fatal(err)
				}
			}
		})
	})
}

func BenchmarkGraphIngestGogo500(b *testing.B) {
	ctx := context.Background()
	var sb strings.Builder
	for i := range 500 {
		sb.WriteString(`{"ip":"10.0.`)
		sb.WriteString(strconv.Itoa((i / 50) + 1))
		sb.WriteString(`.`)
		sb.WriteString(strconv.Itoa((i % 50) + 1))
		sb.WriteString(`","port":"`)
		sb.WriteString(strconv.Itoa(8000 + (i % 10)))
		sb.WriteString(`","protocol":"http","title":"svc"}` + "\n")
	}
	raw := []byte(sb.String())

	b.Run("ParseWriteLink", func(b *testing.B) {
		rt := openEasmBenchRuntime(b)
		payload := &cstxproto.ParserPayload{Plugin: "easm", Artifact: "gogo", Data: raw}
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			batch, _, err := rt.Graph.Parse(ctx, payload)
			if err != nil {
				b.Fatal(err)
			}
			if _, err := rt.Graph.Write(ctx, batch, cstxproto.WriteMode_WRITE_MODE_MERGE); err != nil {
				b.Fatal(err)
			}
			ids := make([]string, len(batch.Nodes))
			for i, n := range batch.Nodes {
				ids[i] = n.GetId()
			}
			if _, err := rt.Graph.Link(ctx, ids, "gogo"); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("IngestNative", func(b *testing.B) {
		rt := openEasmBenchRuntime(b)
		b.ReportAllocs()
		b.ResetTimer()
		for range b.N {
			if _, err := rt.Graph.IngestNative(ctx, "gogo", raw, nil); err != nil {
				b.Fatal(err)
			}
		}
	})
}

func setupEdgeBenchGraph(b *testing.B, edgeCount int) (*CSTX, []string, string) {
	b.Helper()
	ctx := context.Background()
	rt := openEasmBenchRuntime(b)
	nodes := make([]*cstxproto.Node, 0, edgeCount+1)
	rels := make([]*cstxproto.Relationship, 0, edgeCount)
	hub := "hub.example"
	nodes = append(nodes, domainNode(hub))
	for i := range edgeCount {
		host := "leaf-" + strconv.Itoa(i) + ".example"
		nodes = append(nodes, domainNode(host))
		src := "domain:" + host
		tgt := "domain:" + hub
		if i < 4 {
			src = "domain:" + hub
			tgt = "domain:" + host
		}
		r := usesRelationship(src, tgt)
		r.Sources = []string{"s1"}
		rels = append(rels, r)
	}
	if _, err := rt.Graph.Write(ctx, &cstxproto.Graph{Nodes: nodes, Relationships: rels}, cstxproto.WriteMode_WRITE_MODE_MERGE); err != nil {
		b.Fatalf("seed graph: %v", err)
	}
	cur, err := rt.Graph.Relationships(ctx, &cstxproto.RelationshipQuery{})
	if err != nil {
		b.Fatalf("list rels: %v", err)
	}
	defer cur.Close()
	ids := make([]string, 0, edgeCount)
	for pageNum := 1; ; pageNum++ {
		page, err := cur.Page(ctx, 500, pageNum)
		if err != nil {
			b.Fatalf("page rels: %v", err)
		}
		vals := page.GetRelationships().GetValues()
		for _, r := range vals {
			ids = append(ids, r.GetId())
		}
		if len(vals) < 500 {
			break
		}
	}
	return rt, ids, "domain:" + hub
}

func BenchmarkGraphRelationshipsLookup(b *testing.B) {
	ctx := context.Background()
	rt, ids, hubID := setupEdgeBenchGraph(b, 2000)
	sampleIDs := ids[:32]

	b.Run("BySourceEndpoint_2000Edges", func(b *testing.B) {
		b.ReportAllocs()
		query := &cstxproto.RelationshipQuery{
			Filter: &cstxproto.RelationshipFilter{SourceId: stringPtr(hubID)},
		}
		for range b.N {
			cur, err := rt.Graph.Relationships(ctx, query)
			if err != nil {
				b.Fatal(err)
			}
			page, err := cur.Page(ctx, 100, 1)
			_ = cur.Close()
			if err != nil {
				b.Fatal(err)
			}
			if len(page.GetRelationships().GetValues()) != 4 {
				b.Fatalf("got %d edges", len(page.GetRelationships().GetValues()))
			}
		}
	})

	b.Run("Batch32_RelationshipIds", func(b *testing.B) {
		b.ReportAllocs()
		query := &cstxproto.RelationshipQuery{
			Filter: &cstxproto.RelationshipFilter{RelationshipIds: sampleIDs},
		}
		for range b.N {
			cur, err := rt.Graph.Relationships(ctx, query)
			if err != nil {
				b.Fatal(err)
			}
			page, err := cur.Page(ctx, 64, 1)
			_ = cur.Close()
			if err != nil {
				b.Fatal(err)
			}
			if len(page.GetRelationships().GetValues()) != len(sampleIDs) {
				b.Fatalf("got %d edges", len(page.GetRelationships().GetValues()))
			}
		}
	})
}

func BenchmarkGraphRelationshipReplace32(b *testing.B) {
	ctx := context.Background()
	rt, ids, _ := setupEdgeBenchGraph(b, 500)
	sampleIDs := ids[:32]

	cur, err := rt.Graph.Relationships(ctx, &cstxproto.RelationshipQuery{
		Filter: &cstxproto.RelationshipFilter{RelationshipIds: sampleIDs},
	})
	if err != nil {
		b.Fatal(err)
	}
	page, err := cur.Page(ctx, 64, 1)
	_ = cur.Close()
	if err != nil {
		b.Fatal(err)
	}
	baseRels := page.GetRelationships().GetValues()

	makeBatch := func(src string) *cstxproto.Graph {
		rels := make([]*cstxproto.Relationship, len(baseRels))
		for i, r := range baseRels {
			rels[i] = &cstxproto.Relationship{
				SourceId: r.GetSourceId(),
				TargetId: r.GetTargetId(),
				Sources:  []string{src},
				Value:    r.GetValue(),
			}
		}
		return &cstxproto.Graph{Relationships: rels}
	}
	batchA := makeBatch("srcA")
	batchB := makeBatch("srcB")

	b.ReportAllocs()
	for i := range b.N {
		batch := batchA
		if i%2 == 1 {
			batch = batchB
		}
		if _, err := rt.Graph.Write(ctx, batch, cstxproto.WriteMode_WRITE_MODE_REPLACE); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRepoPreparedFrontierAndSync(b *testing.B) {
	ctx := context.Background()
	rt := openEasmBenchRuntime(b)
	nodes := make([]*cstxproto.Node, 256)
	for i := range nodes {
		nodes[i] = domainNode("n-" + strconv.Itoa(i) + ".example")
	}
	if _, err := rt.Graph.Write(ctx, &cstxproto.Graph{Nodes: nodes}, cstxproto.WriteMode_WRITE_MODE_MERGE); err != nil {
		b.Fatal(err)
	}
	ts := int64(1)
	plan1, err := rt.Repo.Prepare(ctx, "base", "main", nil, nil, &ts)
	if err != nil {
		b.Fatal(err)
	}
	if err := rt.Repo.Accept(ctx, plan1.GetCommit().GetId()); err != nil {
		b.Fatal(err)
	}

	allObjs := make([]*cstxproto.RepositoryState_Object, 0, 64)
	seen := make(map[string]struct{})
	addObjs := func(plan *cstxproto.PublicationPlan) {
		for _, o := range plan.GetObjects() {
			if _, ok := seen[o.GetId()]; !ok {
				seen[o.GetId()] = struct{}{}
				allObjs = append(allObjs, &cstxproto.RepositoryState_Object{Id: o.GetId(), Payload: o.GetPayload()})
			}
		}
	}
	addObjs(plan1)
	head := plan1.GetCommit().GetId()
	var lastPlan *cstxproto.PublicationPlan
	for step := range 10 {
		if _, err := rt.Graph.Write(ctx, &cstxproto.Graph{
			Nodes: []*cstxproto.Node{domainNode("delta-" + strconv.Itoa(step) + ".example")},
		}, cstxproto.WriteMode_WRITE_MODE_MERGE); err != nil {
			b.Fatal(err)
		}
		ts++
		plan, err := rt.Repo.Prepare(ctx, "delta", "main", &head, nil, &ts)
		if err != nil {
			b.Fatal(err)
		}
		if err := rt.Repo.Accept(ctx, plan.GetCommit().GetId()); err != nil {
			b.Fatal(err)
		}
		addObjs(plan)
		head = plan.GetCommit().GetId()
		lastPlan = plan
	}

	b.Run("Frontier_FromPublicationPlan", func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			if len(lastPlan.GetExternalObjectIds()) == 0 {
				b.Fatal("empty frontier")
			}
		}
	})

	b.Run("Synchronize_BatchObjects", func(b *testing.B) {
		b.ReportAllocs()
		state := &cstxproto.RepositoryState{Objects: allObjs}
		for range b.N {
			probe, err := Open(ctx, &cstxproto.RuntimeConfig{ProjectId: "bench"})
			if err != nil {
				b.Fatal(err)
			}
			if err := probe.Repo.Synchronize(ctx, state); err != nil {
				_ = probe.Close()
				b.Fatal(err)
			}
			_ = probe.Close()
		}
	})
}
