package cstx_test

import (
	"context"
	"path/filepath"
	"testing"

	cstx "github.com/chainreactors/libcstx/go"
	"github.com/chainreactors/libcstx/go/proto/cstxproto"
)

func boolPtr(v bool) *bool    { return &v }
func u64Ptr(v uint64) *uint64 { return &v }
func strPtr(v string) *string { return &v }

func makeVulnNode(id, name string) *cstxproto.Node {
	return &cstxproto.Node{
		Id: strPtr(id),
		Value: &cstxproto.EntityValue{
			NodeType: "vuln",
			Fields: []*cstxproto.EntityField{
				{Name: "name", Value: &cstxproto.EntityField_Text{Text: name}},
			},
		},
	}
}

func makeHostNode(id, nodeType, host string) *cstxproto.Node {
	return &cstxproto.Node{
		Id: strPtr(id),
		Value: &cstxproto.EntityValue{
			NodeType: nodeType,
			Fields: []*cstxproto.EntityField{
				{Name: "host", Value: &cstxproto.EntityField_Text{Text: host}},
			},
		},
	}
}

func makeRel(src, tgt, relType string) *cstxproto.Relationship {
	return &cstxproto.Relationship{
		SourceId: src,
		TargetId: tgt,
		Value: &cstxproto.RelationshipValue{
			RelationshipType: relType,
		},
	}
}

func TestRagV2PersistenceReopenStalenessPartitionsAndGraphFixes(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "vault.cstx")

	// 1. Persist lexical index in `.cstx` with memory budget & communities=false & retain_records=false
	rt, err := cstx.Open(ctx, &cstxproto.RuntimeConfig{
		ProjectId:         "vault-go",
		StoragePath:       dbPath,
		MemoryBudgetBytes: 64 * 1024 * 1024,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := rt.Extensions.Enable(ctx, "easm"); err != nil {
		t.Fatalf("Enable easm: %v", err)
	}

	// G2: WritePartial skips dangling relationships while writing valid nodes & edges
	report, err := rt.Graph.WritePartial(ctx, &cstxproto.Graph{
		Nodes: []*cstxproto.Node{
			makeVulnNode("vuln:cjk-rce", "远程命令执行漏洞 CVE-2024-12345 spring-boot log4j2"),
			makeVulnNode("vuln:ip-hit", "exposed host 10.1.2.3 on gateway"),
			makeHostNode("domain:corp.example.com", "domain", "corp.example.com"),
			makeHostNode("subdomain:app.corp.example.com", "subdomain", "app.corp.example.com"),
		},
		Relationships: []*cstxproto.Relationship{
			makeRel("domain:corp.example.com", "subdomain:app.corp.example.com", "has-subdomain"),
			makeRel("domain:corp.example.com", "subdomain:missing.example.com", "has-subdomain"),
		},
	}, cstxproto.WriteMode_WRITE_MODE_MERGE)
	if err != nil {
		t.Fatalf("WritePartial: %v", err)
	}
	if report.GetAffected() != 5 {
		t.Fatalf("expected 5 affected (4 nodes + 1 rel), got %d", report.GetAffected())
	}
	if len(report.GetSkippedRelationships()) != 1 {
		t.Fatalf("expected 1 skipped relationship, got %d", len(report.GetSkippedRelationships()))
	}

	// G3: No-space path expression with underscore compatibility fallback
	qcur, err := rt.Graph.Query(ctx, &cstxproto.GraphQuery{Expression: "domain->has_subdomain->subdomain"})
	if err != nil {
		t.Fatalf("Query has_subdomain: %v", err)
	}
	qpage, err := qcur.Page(ctx, 16, 1)
	if err != nil {
		t.Fatalf("Query Page: %v", err)
	}
	qcur.Close()
	if len(qpage.GetNodes().GetValues()) != 1 {
		t.Fatalf("expected 1 node from domain->has_subdomain->subdomain, got %d", len(qpage.GetNodes().GetValues()))
	}

	if _, err := rt.Repo.Commit(ctx, "initial", "main", nil, nil); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	sess, err := rt.Rag.Index(ctx, &cstxproto.RagIndexPlan{
		Commit:               "main",
		Mode:                 cstxproto.RagIndexMode_RAG_INDEX_FULL,
		Communities:          boolPtr(false),
		RetainRecords:        boolPtr(false),
		IncludeRelationships: boolPtr(true),
		Persist:              boolPtr(true),
	})
	if err != nil {
		t.Fatalf("Rag.Index: %v", err)
	}
	meta, err := sess.Metadata(ctx)
	if err != nil {
		t.Fatalf("Metadata: %v", err)
	}
	sess.Close()
	if meta.GetUpsertCount() != 5 { // 2 vulns + 2 domain/subdomain assets (#79) + 1 edge
		t.Fatalf("expected upsert_count=5, got %d", meta.GetUpsertCount())
	}

	memStats, err := rt.MemoryStats(ctx)
	if err != nil {
		t.Fatalf("MemoryStats: %v", err)
	}
	if memStats.GetBudgetBytes() != 64*1024*1024 {
		t.Fatalf("expected budget_bytes=64MiB, got %d", memStats.GetBudgetBytes())
	}
	if memStats.GetCommunitiesRamBytes() != 0 {
		t.Fatalf("expected communities_ram_bytes=0, got %d", memStats.GetCommunitiesRamBytes())
	}
	if err := rt.ReleaseCaches(ctx); err != nil {
		t.Fatalf("ReleaseCaches: %v", err)
	}
	if err := rt.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// 2. Reopen `.cstx`: verify auto-restored persisted lexical index & CJK/IP/CVE/substring recall
	reopened, err := cstx.Open(ctx, &cstxproto.RuntimeConfig{
		ProjectId:   "vault-go",
		StoragePath: dbPath,
	})
	if err != nil {
		t.Fatalf("Reopen: %v", err)
	}
	defer reopened.Close()

	reMem, err := reopened.MemoryStats(ctx)
	if err != nil {
		t.Fatalf("Reopen MemoryStats: %v", err)
	}
	if reMem.GetLexical() == nil || reMem.GetLexical().GetPersistedSegments() == 0 {
		t.Fatalf("expected persisted lexical segments on reopen, got %+v", reMem.GetLexical())
	}

	for _, tc := range []struct {
		query string
		want  string
	}{
		{"命令执行", "vuln:cjk-rce"},
		{"CVE-2024-1234", "vuln:cjk-rce"},
		{"*log4j*", "vuln:cjk-rce"},
		{"1.2.3", "vuln:ip-hit"},
	} {
		ret, err := reopened.Rag.Retrieve(ctx, &cstxproto.RagQuery{Text: tc.query, Limit: 5})
		if err != nil {
			t.Fatalf("Retrieve(%q): %v", tc.query, err)
		}
		res, err := ret.Complete(ctx, &cstxproto.RecallResults{})
		if err != nil {
			t.Fatalf("Complete(%q): %v", tc.query, err)
		}
		if len(res.GetNodes()) != 1 || res.GetNodes()[0].GetNodeId() != tc.want {
			t.Fatalf("query %q: got %+v, want %q", tc.query, res.GetNodes(), tc.want)
		}
	}

	// #79: non-semantic EASM assets (`domain`/`subdomain`) are indexed and searchable.
	domRet, err := reopened.Rag.Retrieve(ctx, &cstxproto.RagQuery{Text: "corp.example.com", Limit: 5})
	if err != nil {
		t.Fatalf("Retrieve(corp.example.com): %v", err)
	}
	domRes, err := domRet.Complete(ctx, &cstxproto.RecallResults{})
	if err != nil {
		t.Fatalf("Complete(corp.example.com): %v", err)
	}
	if len(domRes.GetNodes()) != 2 {
		t.Fatalf("query corp.example.com: expected 2 asset hits (domain+subdomain), got %+v", domRes.GetNodes())
	}

	// 3. Stale-tolerant read after concurrent write reports IndexLag == 1 without StaleOperation
	if _, err := reopened.Graph.Write(ctx, &cstxproto.Graph{
		Nodes: []*cstxproto.Node{makeVulnNode("vuln:new", "fresh spring alert")},
	}, cstxproto.WriteMode_WRITE_MODE_MERGE); err != nil {
		t.Fatalf("Write: %v", err)
	}
	staleRet, err := reopened.Rag.Retrieve(ctx, &cstxproto.RagQuery{
		Text:  "命令执行",
		Limit: 5,
		Policy: &cstxproto.RagPolicy{
			UseLexical:              true,
			RrfK:                    60,
			CandidateMultiplier:     4,
			Damping:                 0.85,
			PropagationIterations:   0,
			MaxPathDepth:            2,
			Epsilon:                 1e-4,
			MaxStalenessGenerations: u64Ptr(10),
		},
	})
	if err != nil {
		t.Fatalf("Stale Retrieve: %v", err)
	}
	staleRes, err := staleRet.Complete(ctx, &cstxproto.RecallResults{})
	if err != nil {
		t.Fatalf("Stale Complete: %v", err)
	}
	if staleRes.GetIndexLag() != 1 {
		t.Fatalf("expected index_lag=1, got %d", staleRes.GetIndexLag())
	}

	// 4. Cross-partition SearchPartitions + LexicalStats
	p2, err := cstx.Open(ctx, &cstxproto.RuntimeConfig{ProjectId: "cust-2"})
	if err != nil {
		t.Fatalf("Open p2: %v", err)
	}
	defer p2.Close()
	if err := p2.Extensions.Enable(ctx, "easm"); err != nil {
		t.Fatalf("Enable p2 easm: %v", err)
	}
	if _, err := p2.Graph.Write(ctx, &cstxproto.Graph{
		Nodes: []*cstxproto.Node{makeVulnNode("vuln:p2-spring", "springframework remote execution")},
	}, cstxproto.WriteMode_WRITE_MODE_MERGE); err != nil {
		t.Fatalf("Write p2: %v", err)
	}

	stats, err := p2.Rag.LexicalStats(ctx, &cstxproto.RagQuery{Text: "spring", Limit: 5})
	if err != nil {
		t.Fatalf("LexicalStats: %v", err)
	}
	if stats.GetDocCount() != 1 {
		t.Fatalf("expected p2 doc_count=1, got %d", stats.GetDocCount())
	}

	mp, err := cstx.SearchPartitions(ctx, []*cstx.CSTX{reopened, p2}, &cstxproto.RagQuery{
		Text:  "spring",
		Limit: 10,
		Policy: &cstxproto.RagPolicy{
			UseLexical:            true,
			RrfK:                  60,
			CandidateMultiplier:   4,
			Damping:               0.85,
			PropagationIterations: 0,
			MaxPathDepth:          2,
			Epsilon:               1e-4,
		},
	})
	if err != nil {
		t.Fatalf("SearchPartitions: %v", err)
	}
	if len(mp.GetNodes()) < 2 {
		t.Fatalf("expected hits from both partitions, got %d", len(mp.GetNodes()))
	}
}
