package cstx

import (
	"path/filepath"
	"testing"

	"github.com/chainreactors/libcstx/go/proto/cstxproto"
)

func TestOpenFilePersistsAcrossRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "assets.cstx")

	var firstCommitID string
	{
		rt, err := OpenFile(testContext, path)
		if err != nil {
			t.Fatalf("OpenFile: %v", err)
		}
		if rt.StoragePath() != path {
			t.Fatalf("StoragePath = %q, want %q", rt.StoragePath(), path)
		}
		if err := rt.Extensions.Enable(testContext, "easm"); err != nil {
			t.Fatalf("Enable(easm): %v", err)
		}

		addDomain(t, rt, "a.example.com")
		addDomain(t, rt, "b.example.com")
		if _, err := rt.Graph.Write(testContext, &cstxproto.Graph{
			Relationships: []*cstxproto.Relationship{
				usesRelationship("domain:a.example.com", "domain:b.example.com"),
			},
		}, cstxproto.WriteMode_WRITE_MODE_MERGE); err != nil {
			t.Fatalf("Write relationship: %v", err)
		}

		commit, err := rt.Repo.Commit(testContext, "initial", "main", nil, nil)
		if err != nil {
			t.Fatalf("Commit: %v", err)
		}
		firstCommitID = commit.Id

		verify, err := rt.Verify(testContext)
		if err != nil {
			t.Fatalf("Verify: %v", err)
		}
		if verify.VerifiedObjects == 0 || verify.RefsCount != 1 || verify.SchemasCount != 1 {
			t.Fatalf("unexpected verify stats: %+v", verify)
		}

		stats, err := rt.StorageStats(testContext)
		if err != nil {
			t.Fatalf("StorageStats: %v", err)
		}
		if stats.FileBytes == 0 || stats.RefCount != 1 {
			t.Fatalf("unexpected storage stats: %+v", stats)
		}

		if err := rt.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
	}

	// Reopen from disk without calling Extensions.Enable or Repo.Checkout.
	rt, err := OpenFile(testContext, path)
	if err != nil {
		t.Fatalf("reopen OpenFile: %v", err)
	}
	defer func() {
		if err := rt.Close(); err != nil {
			t.Fatalf("reopen Close: %v", err)
		}
	}()

	head, err := rt.Repo.Head(testContext, "main")
	if err != nil || head == nil || *head != firstCommitID {
		t.Fatalf("Head(main) = (%v, %v), want %q", head, err, firstCommitID)
	}

	nodes, err := rt.Graph.NodeCount(testContext)
	if err != nil || nodes != 2 {
		t.Fatalf("NodeCount = (%d, %v), want 2", nodes, err)
	}
	rels, err := rt.Graph.RelationshipCount(testContext)
	if err != nil || rels != 1 {
		t.Fatalf("RelationshipCount = (%d, %v), want 1", rels, err)
	}

	cursor, err := rt.Graph.Query(testContext, &cstxproto.GraphQuery{
		Expression: `domain[host="a.example.com"] .. domain`,
	})
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	defer cursor.Close()
	page, err := cursor.Page(testContext, 10, 1)
	if err != nil {
		t.Fatalf("Query.Page: %v", err)
	}
	if page.Total == nil || *page.Total != 1 {
		t.Fatalf("Query total = %v, want 1", page.Total)
	}

	vac, err := rt.Vacuum(testContext)
	if err != nil {
		t.Fatalf("Vacuum: %v", err)
	}
	if vac.LiveObjects == 0 {
		t.Fatalf("expected non-zero live objects after vacuum: %+v", vac)
	}
	if err := rt.Sync(testContext); err != nil {
		t.Fatalf("Sync: %v", err)
	}
}

func TestOpenFileMultiHandleAndMemoryUnsupported(t *testing.T) {
	path := filepath.Join(t.TempDir(), "multi.cstx")

	rtA, err := Open(testContext, &cstxproto.RuntimeConfig{
		ProjectId:         "multi",
		StoragePath:       path,
		StorageDurability: "normal",
		StorageCacheBytes: 2 * 1024 * 1024,
	})
	if err != nil {
		t.Fatalf("Open A: %v", err)
	}
	defer rtA.Close()

	rtB, err := OpenFile(testContext, path)
	if err != nil {
		t.Fatalf("Open B: %v", err)
	}
	defer rtB.Close()

	if err := rtA.Extensions.Enable(testContext, "easm"); err != nil {
		t.Fatalf("Enable A: %v", err)
	}
	addDomain(t, rtA, "shared.example.com")
	c1, err := rtA.Repo.Commit(testContext, "from A", "main", nil, nil)
	if err != nil {
		t.Fatalf("Commit A: %v", err)
	}

	headB, err := rtB.Repo.Head(testContext, "main")
	if err != nil || headB == nil || *headB != c1.Id {
		t.Fatalf("Head B = (%v, %v), want %q", headB, err, c1.Id)
	}
	if _, err := rtB.Repo.Checkout(testContext, "main", true); err != nil {
		t.Fatalf("Checkout B: %v", err)
	}
	countB, err := rtB.Graph.NodeCount(testContext)
	if err != nil || countB != 1 {
		t.Fatalf("NodeCount B = (%d, %v), want 1", countB, err)
	}

	// Verify in-memory runtime returns UNSUPPORTED for file-only maintenance.
	mem := openRuntime(t)
	if mem.StoragePath() != "" {
		t.Fatalf("in-memory StoragePath = %q, want empty", mem.StoragePath())
	}
	changed, err := mem.Refresh(testContext)
	if err != nil || changed {
		t.Fatalf("in-memory Refresh = (%v, %v), want (false, nil)", changed, err)
	}
	if err := mem.Sync(testContext); err != nil {
		t.Fatalf("in-memory Sync: %v", err)
	}
	if _, err := mem.Vacuum(testContext); !IsCode(err, CodeUnsupported) {
		t.Fatalf("in-memory Vacuum err = %v, want UNSUPPORTED", err)
	}
	if _, err := mem.Verify(testContext); !IsCode(err, CodeUnsupported) {
		t.Fatalf("in-memory Verify err = %v, want UNSUPPORTED", err)
	}
	if _, err := mem.StorageStats(testContext); !IsCode(err, CodeUnsupported) {
		t.Fatalf("in-memory StorageStats err = %v, want UNSUPPORTED", err)
	}
}
