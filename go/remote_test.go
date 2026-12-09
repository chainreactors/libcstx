package cstx_test

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	cstx "github.com/chainreactors/libcstx/go"
	"github.com/chainreactors/libcstx/go/proto/cstxproto"
	"github.com/chainreactors/libcstx/go/proto/cstxserverpb"
	"google.golang.org/protobuf/types/known/structpb"
)

func findCstxdBinary(t *testing.T) string {
	t.Helper()
	if env := os.Getenv("CSTXD_BIN"); env != "" {
		if _, err := os.Stat(env); err == nil {
			return env
		}
	}
	exe := "cstxd"
	if runtime.GOOS == "windows" {
		exe = "cstxd.exe"
	}
	candidates := []string{
		filepath.Join("..", "..", "cstx-core", "target", "debug", exe),
		filepath.Join("..", "..", "cstx-core", "target", "release", exe),
	}
	for _, cand := range candidates {
		abs, err := filepath.Abs(cand)
		if err != nil {
			continue
		}
		if _, err := os.Stat(abs); err == nil {
			return abs
		}
	}
	t.Skip("cstxd binary not built (build with `cargo build -p cstx-server --bin cstxd` or set CSTXD_BIN)")
	return ""
}

func freeLocalAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve ephemeral port: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	return addr
}

func startCstxd(t *testing.T, bin, dataDir string) (addr string, stop func()) {
	t.Helper()
	addr = freeLocalAddr(t)
	cmd := exec.Command(bin,
		"--listen", addr,
		"--data-dir", dataDir,
		"--durability", "normal",
	)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start cstxd: %v", err)
	}
	stopped := false
	stop = func() {
		if stopped {
			return
		}
		stopped = true
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}
	t.Cleanup(stop)

	// Wait for server readiness by opening a probe connection.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", addr, 200*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return addr, stop
		}
		time.Sleep(50 * time.Millisecond)
	}
	stop()
	t.Fatalf("cstxd failed to bind %s within timeout", addr)
	return "", nil
}

func TestRemoteLocalSubscribeReturnsUnsupported(t *testing.T) {
	ctx := context.Background()
	rt, err := cstx.Open(ctx, nil)
	if err != nil {
		t.Fatalf("open local: %v", err)
	}
	defer func() { _ = rt.Close() }()

	_, err = rt.Subscribe(ctx, nil)
	if !cstx.IsCode(err, cstx.CodeUnsupported) {
		t.Fatalf("expected CodeUnsupported for local Subscribe, got %v", err)
	}
}

func TestRemoteServerEndToEnd(t *testing.T) {
	bin := findCstxdBinary(t)
	dataDir := t.TempDir()
	addr, stopServer := startCstxd(t, bin, dataDir)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// 1. Open remote project transparently via OpenFile("grpc://.../acme").
	uri := fmt.Sprintf("grpc://%s/acme", addr)
	rt, err := cstx.OpenFile(ctx, uri)
	if err != nil {
		t.Fatalf("OpenFile(%s): %v", uri, err)
	}
	defer func() { _ = rt.Close() }()

	if rt.ProjectID() != "acme" {
		t.Fatalf("ProjectID = %q, want acme", rt.ProjectID())
	}

	// 2. Extensions parity.
	exts, err := rt.Extensions.List(ctx)
	if err != nil {
		t.Fatalf("Extensions.List: %v", err)
	}
	if len(exts.GetExtensions()) == 0 {
		t.Fatalf("expected default easm extension")
	}
	schemas, err := rt.Extensions.Schemas(ctx)
	if err != nil || len(schemas.GetSchemas()) == 0 {
		t.Fatalf("Extensions.Schemas: %v (len=%d)", err, len(schemas.GetSchemas()))
	}
	contract, err := rt.Extensions.ExportContract(ctx)
	if err != nil || len(contract.GetExtensions()) == 0 {
		t.Fatalf("Extensions.ExportContract: %v", err)
	}
	if _, err := rt.Extensions.AnchorConcepts(ctx); err != nil {
		t.Fatalf("Extensions.AnchorConcepts: %v", err)
	}

	// 3. Start live subscription before commits.
	subStream, err := rt.Subscribe(ctx, &cstxserverpb.SubscribeRequest{
		RefNames: []string{"main"},
	})
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}
	defer func() { _ = subStream.Close() }()

	// 4. Native server-side ingestion + commit.
	ann, _ := structpb.NewStruct(map[string]any{"env": "prod"})
	ingestRes, err := rt.Graph.IngestNative(ctx, "dnsx", []byte("{\"host\":\"api.acme.example\",\"a\":[\"203.0.113.10\"],\"ttl\":300}\n"), ann)
	if err != nil {
		t.Fatalf("IngestNative: %v", err)
	}
	if ingestRes.GetRecordsParsed() != 1 || ingestRes.GetNewNodes() < 2 {
		t.Fatalf("unexpected ingest result: %+v", ingestRes)
	}

	c1, err := rt.Repo.Commit(ctx, "initial scan", "main", nil, ann)
	if err != nil {
		t.Fatalf("Repo.Commit c1: %v", err)
	}

	// Verify live subscription received c1.
	ev1, err := subStream.Next()
	if err != nil {
		t.Fatalf("subStream.Next c1: %v", err)
	}
	if ev1.GetCommit().GetId() != c1.GetId() || ev1.GetReplayed() {
		t.Fatalf("unexpected live event: %+v", ev1)
	}

	// 5. Write, PatchNodeAnnotations, UpdateNodeFlags, Point Reads & Queries.
	written, err := rt.Graph.Write(ctx, &cstxproto.Graph{
		Nodes: []*cstxproto.Node{{
			Sources: []string{"manual"},
			Value: &cstxproto.EntityValue{
				NodeType: "ip",
				Fields: []*cstxproto.EntityField{{
					Name:  "ip",
					Value: &cstxproto.EntityField_Text{Text: "198.51.100.7"},
				}},
			},
		}},
	}, cstxproto.WriteMode_WRITE_MODE_MERGE)
	if err != nil || written != 1 {
		t.Fatalf("Graph.Write: written=%d err=%v", written, err)
	}

	patchStruct, _ := structpb.NewStruct(map[string]any{"owner": "secops"})
	patched, err := rt.Graph.PatchNodeAnnotations(ctx, &cstxproto.NodeAnnotationUpdate{
		Selection:   &cstxproto.GraphSelection{NodeIds: []string{"ip:203.0.113.10"}},
		Annotations: patchStruct,
	})
	if err != nil || patched != 1 {
		t.Fatalf("PatchNodeAnnotations: patched=%d err=%v", patched, err)
	}

	node, err := rt.Graph.FindNode(ctx, "203.0.113.10")
	if err != nil {
		t.Fatalf("FindNode: %v", err)
	}
	if node.GetId() != "ip:203.0.113.10" {
		t.Fatalf("FindNode id = %q", node.GetId())
	}
	if _, err := rt.Graph.Node(ctx, "ip:203.0.113.10"); err != nil {
		t.Fatalf("Node: %v", err)
	}
	if ok, err := rt.Graph.Contains(ctx, "ip:203.0.113.10"); err != nil || !ok {
		t.Fatalf("Contains: ok=%v err=%v", ok, err)
	}
	if deg, err := rt.Graph.Degree(ctx, "ip:203.0.113.10", cstxproto.Direction_DIRECTION_BOTH); err != nil || deg < 1 {
		t.Fatalf("Degree: deg=%d err=%v", deg, err)
	}
	if nc, err := rt.Graph.NodeCount(ctx); err != nil || nc < 3 {
		t.Fatalf("NodeCount: %d err=%v", nc, err)
	}
	if rc, err := rt.Graph.RelationshipCount(ctx); err != nil || rc < 1 {
		t.Fatalf("RelationshipCount: %d err=%v", rc, err)
	}

	// Paginated Nodes cursor.
	nodesCur, err := rt.Graph.Nodes(ctx, &cstxproto.NodeQuery{
		Filter: &cstxproto.NodeFilter{NodeTypes: []string{"ip"}},
	})
	if err != nil {
		t.Fatalf("Graph.Nodes: %v", err)
	}
	page1, err := nodesCur.Page(ctx, 1, 1)
	if err != nil || len(page1.GetNodes().GetValues()) != 1 || !page1.GetHasNext() {
		t.Fatalf("Nodes page1: %+v err=%v", page1, err)
	}
	page2, err := nodesCur.Page(ctx, 1, 2)
	if err != nil || len(page2.GetNodes().GetValues()) != 1 || page2.GetHasNext() {
		t.Fatalf("Nodes page2: %+v err=%v", page2, err)
	}
	_ = nodesCur.Close()

	// DSL Query & Algorithms (both bool & cursor).
	dslCur, err := rt.Graph.Query(ctx, &cstxproto.GraphQuery{Expression: "ip"})
	if err != nil {
		t.Fatalf("Graph.Query: %v", err)
	}
	dslPage, err := dslCur.Page(ctx, 10, 1)
	if err != nil || len(dslPage.GetNodes().GetValues()) != 2 {
		t.Fatalf("DSL page: len=%d err=%v", len(dslPage.GetNodes().GetValues()), err)
	}
	_ = dslCur.Close()

	_, isDag, err := rt.Graph.Analyze(ctx, &cstxproto.Algorithm{
		Kind: &cstxproto.Algorithm_Parameterless{Parameterless: cstxproto.ParameterlessAlgorithm_PARAMETERLESS_IS_DAG},
	}, nil)
	if err != nil || isDag == nil || !*isDag {
		t.Fatalf("Analyze IsDag: val=%v err=%v", isDag, err)
	}

	compCur, _, err := rt.Graph.Analyze(ctx, &cstxproto.Algorithm{
		Kind: &cstxproto.Algorithm_Parameterless{Parameterless: cstxproto.ParameterlessAlgorithm_PARAMETERLESS_WEAK_COMPONENTS},
	}, nil)
	if err != nil || compCur == nil {
		t.Fatalf("Analyze WeakComponents: err=%v", err)
	}
	compPage, err := compCur.Page(ctx, 10, 1)
	if err != nil || len(compPage.GetComponents().GetValues()) == 0 {
		t.Fatalf("WeakComponents page: err=%v", err)
	}
	_ = compCur.Close()

	// 6. CAS expected_head conflict & Branch/Merge/Diff/Log/Entities/History/Delta.
	badHead := "0000000000000000000000000000000000000000000000000000000000000000"
	_, err = rt.Repo.Commit(ctx, "stale", "main", &badHead, nil)
	if !cstx.IsCode(err, cstx.CodeConflict) {
		t.Fatalf("expected CodeConflict on stale expected_head, got %v", err)
	}

	c2, err := rt.Repo.Commit(ctx, "manual ip added", "main", &c1.Id, nil)
	if err != nil {
		t.Fatalf("Repo.Commit c2: %v", err)
	}
	ev2, err := subStream.Next()
	if err != nil || ev2.GetCommit().GetId() != c2.GetId() {
		t.Fatalf("subStream.Next c2: %+v err=%v", ev2, err)
	}

	if _, err := rt.Repo.Branch(ctx, "feature", "main"); err != nil {
		t.Fatalf("Repo.Branch: %v", err)
	}
	if _, err := rt.Graph.IngestNative(ctx, "dnsx", []byte("{\"host\":\"feat.acme.example\",\"a\":[\"203.0.113.40\"]}\n"), nil); err != nil {
		t.Fatalf("IngestNative feature: %v", err)
	}
	if _, err := rt.Repo.Commit(ctx, "feature commit", "feature", nil, nil); err != nil {
		t.Fatalf("Repo.Commit feature: %v", err)
	}
	if _, err := rt.Repo.Checkout(ctx, "main", true); err != nil {
		t.Fatalf("Repo.Checkout main: %v", err)
	}
	if _, err := rt.Graph.IngestNative(ctx, "dnsx", []byte("{\"host\":\"main2.acme.example\",\"a\":[\"203.0.113.41\"]}\n"), nil); err != nil {
		t.Fatalf("IngestNative main2: %v", err)
	}
	c3, err := rt.Repo.Commit(ctx, "main2 commit", "main", nil, nil)
	if err != nil {
		t.Fatalf("Repo.Commit c3: %v", err)
	}
	mergeMsg := "merge feature into main"
	c4, err := rt.Repo.Merge(ctx, "feature", "main", &c3.Id, &mergeMsg)
	if err != nil || len(c4.GetParents()) != 2 {
		t.Fatalf("Repo.Merge: %+v err=%v", c4, err)
	}

	logResp, err := rt.Repo.Log(ctx, "main", 10)
	if err != nil || len(logResp.GetCommits()) != 4 {
		t.Fatalf("Repo.Log: len=%d err=%v", len(logResp.GetCommits()), err)
	}
	diffResp, err := rt.Repo.Diff(ctx, c1.GetId(), c4.GetId(), nil, cstxproto.DiffDetail_DIFF_DETAIL_ENTITIES)
	if err != nil || diffResp.GetStats().GetAddedNodes() == 0 {
		t.Fatalf("Repo.Diff: %+v err=%v", diffResp, err)
	}
	ents, err := rt.Repo.Entities(ctx, "main", []string{"ip:203.0.113.10", "ip:203.0.113.40"})
	if err != nil || len(ents.GetNodes()) != 2 {
		t.Fatalf("Repo.Entities: len=%d err=%v", len(ents.GetNodes()), err)
	}
	hist, err := rt.Repo.History(ctx, "ip:203.0.113.10", "main", nil)
	if err != nil || len(hist.GetChanges()) == 0 {
		t.Fatalf("Repo.History: %v", err)
	}
	if _, err := rt.Repo.Stat(ctx, "main", 0, 0); err != nil {
		t.Fatalf("Repo.Stat: %v", err)
	}
	if _, err := rt.Repo.Delta(ctx, "main", nil, nil); err != nil {
		t.Fatalf("Repo.Delta: %v", err)
	}

	// 7. File-store maintenance RPCs & Delete + NotFound error mapping.
	if err := rt.Sync(ctx); err != nil {
		t.Fatalf("Sync: %v", err)
	}
	ver, err := rt.Verify(ctx)
	if err != nil || ver.GetVerifiedObjects() == 0 {
		t.Fatalf("Verify: %+v err=%v", ver, err)
	}
	st, err := rt.StorageStats(ctx)
	if err != nil || st.GetTxId() == 0 {
		t.Fatalf("StorageStats: %+v err=%v", st, err)
	}
	if _, err := rt.Vacuum(ctx); err != nil {
		t.Fatalf("Vacuum: %v", err)
	}
	deleted, err := rt.Graph.Delete(ctx, &cstxproto.GraphSelection{NodeIds: []string{"ip:198.51.100.7"}})
	if err != nil || deleted != 1 {
		t.Fatalf("Delete: deleted=%d err=%v", deleted, err)
	}
	_, err = rt.Graph.Node(ctx, "ip:198.51.100.7")
	if !cstx.IsCode(err, cstx.CodeNotFound) {
		t.Fatalf("expected CodeNotFound after Delete, got %v", err)
	}

	_ = subStream.Close()
	_ = rt.Close()
	stopServer()

	// 8. Cold restart cstxd on the SAME dataDir and verify `after_commit` replay!
	addr2, stopServer2 := startCstxd(t, bin, dataDir)
	defer stopServer2()

	rt2, err := cstx.Open(ctx, &cstxproto.RuntimeConfig{
		StoragePath: fmt.Sprintf("grpc://%s", addr2),
		ProjectId:   "acme",
	})
	if err != nil {
		t.Fatalf("re-open after restart: %v", err)
	}
	defer func() { _ = rt2.Close() }()

	after := c1.GetId()
	replayStream, err := rt2.Subscribe(ctx, &cstxserverpb.SubscribeRequest{
		RefNames:    []string{"main"},
		AfterCommit: &after,
	})
	if err != nil {
		t.Fatalf("Subscribe replay: %v", err)
	}
	defer func() { _ = replayStream.Close() }()

	wantIDs := []string{c2.GetId(), c3.GetId(), c4.GetId()}
	for i, want := range wantIDs {
		ev, err := replayStream.Next()
		if err != nil {
			t.Fatalf("replay[%d]: %v", i, err)
		}
		if !ev.GetReplayed() || ev.GetCommit().GetId() != want {
			t.Fatalf("replay[%d]: got replayed=%v id=%q, want true %q", i, ev.GetReplayed(), ev.GetCommit().GetId(), want)
		}
	}
}
