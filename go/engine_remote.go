package cstx

import (
	"context"
	"crypto/tls"
	"io"
	"net/url"
	"strings"

	"github.com/chainreactors/libcstx/go/proto/cstxproto"
	"github.com/chainreactors/libcstx/go/proto/cstxserverpb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	_ "google.golang.org/grpc/encoding/gzip"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
)

const remoteMaxMsgBytes = 64 << 20

var _ engine = (*remoteBackend)(nil)

func isRemoteURI(path string) bool {
	trimmed := strings.ToLower(strings.TrimSpace(path))
	return strings.HasPrefix(trimmed, "grpc://") ||
		strings.HasPrefix(trimmed, "grpcs://") ||
		strings.HasPrefix(trimmed, "http://") ||
		strings.HasPrefix(trimmed, "https://")
}

// CommitStream iterates over commit notifications streamed by a remote
// `cstx-server` (`CSTX.Subscribe`). Callers read events via Next until io.EOF
// or context cancellation and release the stream with Close.
type CommitStream struct {
	stream cstxserverpb.CstxService_SubscribeClient
	cancel context.CancelFunc
}

// Next returns the next CommitEvent from the server, or io.EOF when the stream ends.
func (s *CommitStream) Next() (*cstxserverpb.CommitEvent, error) {
	ev, err := s.stream.Recv()
	if err == io.EOF {
		return nil, io.EOF
	}
	if err != nil {
		return nil, grpcError("cstx.subscribe", err)
	}
	return ev, nil
}

// Close cancels the underlying subscription stream. Repeated calls are safe.
func (s *CommitStream) Close() error {
	if s.cancel != nil {
		s.cancel()
		s.cancel = nil
	}
	return nil
}

type remoteTarget struct {
	address   string
	useTLS    bool
	projectID string
}

func parseRemoteTarget(rawURI, fallbackProject string) (remoteTarget, error) {
	trimmed := strings.TrimSpace(rawURI)
	u, err := url.Parse(trimmed)
	if err != nil || u.Host == "" {
		return remoteTarget{}, &Error{
			Code:      CodeInvalidArgument,
			Operation: "cstx.open",
			Message:   "invalid remote server URI: " + rawURI,
		}
	}
	var useTLS bool
	switch u.Scheme {
	case "grpc", "http":
		useTLS = false
	case "grpcs", "https":
		useTLS = true
	default:
		return remoteTarget{}, &Error{
			Code:      CodeInvalidArgument,
			Operation: "cstx.open",
			Message:   "unsupported remote URI scheme: " + u.Scheme,
		}
	}

	projectID := strings.Trim(u.Path, "/")
	if projectID == "" {
		projectID = fallbackProject
	}
	if projectID == "" {
		projectID = "default"
	}
	return remoteTarget{
		address:   u.Host,
		useTLS:    useTLS,
		projectID: projectID,
	}, nil
}

func grpcError(op string, err error) error {
	if err == nil {
		return nil
	}
	if cerr, ok := err.(*Error); ok {
		return cerr
	}
	st, ok := status.FromError(err)
	if !ok {
		return &Error{Code: CodeIO, Operation: op, Message: err.Error()}
	}
	msg := st.Message()
	parsedOp := op
	parsedCode := grpcStatusToCode(st.Code())
	if strings.HasPrefix(msg, "[") {
		if end := strings.IndexByte(msg, ']'); end > 1 {
			header := msg[1:end]
			rest := strings.TrimSpace(msg[end+1:])
			if colon := strings.IndexByte(header, ':'); colon > 0 {
				parsedCode = Code(header[:colon])
				if header[colon+1:] != "" {
					parsedOp = header[colon+1:]
				}
			} else {
				parsedCode = Code(header)
			}
			msg = rest
		}
	}
	return &Error{Code: parsedCode, Operation: parsedOp, Message: msg}
}

func grpcStatusToCode(code codes.Code) Code {
	switch code {
	case codes.InvalidArgument:
		return CodeInvalidArgument
	case codes.NotFound:
		return CodeNotFound
	case codes.Aborted, codes.AlreadyExists:
		return CodeConflict
	case codes.FailedPrecondition:
		return CodeCursorInvalidated
	case codes.Unimplemented:
		return CodeUnsupported
	case codes.DataLoss:
		return CodeCorruptData
	case codes.Unavailable, codes.DeadlineExceeded, codes.Canceled:
		return CodeIO
	default:
		return CodeInternal
	}
}

type remoteBackend struct {
	conn      *grpc.ClientConn
	client    cstxserverpb.CstxServiceClient
	projectID string
	pageSize  int
}

func newRemoteBackend(ctx context.Context, config runtimeConfig) (*remoteBackend, string, error) {
	target, err := parseRemoteTarget(config.storagePath, config.projectID)
	if err != nil {
		return nil, "", err
	}

	var creds credentials.TransportCredentials
	if target.useTLS {
		creds = credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS12})
	} else {
		creds = insecure.NewCredentials()
	}

	conn, err := grpc.NewClient(
		target.address,
		grpc.WithTransportCredentials(creds),
		grpc.WithDefaultCallOptions(
			grpc.MaxCallRecvMsgSize(remoteMaxMsgBytes),
			grpc.MaxCallSendMsgSize(remoteMaxMsgBytes),
		),
	)
	if err != nil {
		return nil, "", &Error{Code: CodeIO, Operation: "cstx.open", Message: err.Error()}
	}

	client := cstxserverpb.NewCstxServiceClient(conn)
	// Verify server connectivity and ensure the target project is ready.
	resp, err := client.Project(ctx, &cstxserverpb.ProjectRequest{
		ProjectId: target.projectID,
		Action: &cstxserverpb.ProjectRequest_Open{
			Open: &cstxserverpb.OpenProjectAction{},
		},
	})
	if err != nil {
		_ = conn.Close()
		return nil, "", grpcError("cstx.open", err)
	}
	projectID := target.projectID
	if info := resp.GetInfo(); info != nil && info.ProjectId != "" {
		projectID = info.ProjectId
	}

	pageSize := config.cursorPageSize
	if pageSize <= 0 {
		pageSize = DefaultCursorPageSize
	}
	return &remoteBackend{
		conn:      conn,
		client:    client,
		projectID: projectID,
		pageSize:  pageSize,
	}, projectID, nil
}

func (r *remoteBackend) close() error {
	if r.conn != nil {
		err := r.conn.Close()
		r.conn = nil
		return err
	}
	return nil
}

func (r *remoteBackend) unsupported(op string) error {
	return &Error{
		Code:      CodeUnsupported,
		Operation: op,
		Message:   op + " is only available on local embedded runtimes",
	}
}

func (r *remoteBackend) lastChange(context.Context) (*cstxproto.GraphChangeSet, error) {
	return nil, r.unsupported("cstx.last_change")
}

func (r *remoteBackend) memoryStats(context.Context) (*cstxproto.MemoryStats, error) {
	return nil, r.unsupported("cstx.memory_stats")
}

func (r *remoteBackend) releaseCaches(context.Context) error {
	return r.unsupported("cstx.release_caches")
}

func (r *remoteBackend) graphWritePartial(context.Context, *cstxproto.Graph, cstxproto.WriteMode) (*cstxproto.GraphWriteReport, error) {
	return nil, r.unsupported("graph.write_partial")
}

func (r *remoteBackend) ragLexicalStats(context.Context, *cstxproto.RagQuery) (*cstxproto.CorpusStats, error) {
	return nil, r.unsupported("graph.rag.lexical_stats")
}

func (r *remoteBackend) vacuum(ctx context.Context) (*cstxproto.VacuumStats, error) {
	resp, err := r.client.Project(ctx, &cstxserverpb.ProjectRequest{
		ProjectId: r.projectID,
		Action:    &cstxserverpb.ProjectRequest_Vacuum{Vacuum: &cstxserverpb.EmptyAction{}},
	})
	if err != nil {
		return nil, grpcError("cstx.vacuum", err)
	}
	return resp.GetVacuum(), nil
}

func (r *remoteBackend) verify(ctx context.Context) (*cstxproto.VerifyStats, error) {
	resp, err := r.client.Project(ctx, &cstxserverpb.ProjectRequest{
		ProjectId: r.projectID,
		Action:    &cstxserverpb.ProjectRequest_Verify{Verify: &cstxserverpb.EmptyAction{}},
	})
	if err != nil {
		return nil, grpcError("cstx.verify", err)
	}
	return resp.GetVerify(), nil
}

func (r *remoteBackend) storageStats(ctx context.Context) (*cstxproto.StorageStats, error) {
	resp, err := r.client.Project(ctx, &cstxserverpb.ProjectRequest{
		ProjectId: r.projectID,
		Action:    &cstxserverpb.ProjectRequest_Info{Info: &cstxserverpb.EmptyAction{}},
	})
	if err != nil {
		return nil, grpcError("cstx.storage_stats", err)
	}
	info := resp.GetInfo()
	if info == nil || info.StorageStats == nil {
		return nil, &Error{
			Code:      CodeUnsupported,
			Operation: "cstx.storage_stats",
			Message:   "remote project is running in memory without a .cstx file store",
		}
	}
	return info.StorageStats, nil
}

func (r *remoteBackend) sync(ctx context.Context) error {
	_, err := r.client.Project(ctx, &cstxserverpb.ProjectRequest{
		ProjectId: r.projectID,
		Action:    &cstxserverpb.ProjectRequest_Sync{Sync: &cstxserverpb.EmptyAction{}},
	})
	return grpcError("cstx.sync", err)
}

func (r *remoteBackend) refresh(ctx context.Context) (bool, error) {
	resp, err := r.client.Project(ctx, &cstxserverpb.ProjectRequest{
		ProjectId: r.projectID,
		Action:    &cstxserverpb.ProjectRequest_Refresh{Refresh: &cstxserverpb.EmptyAction{}},
	})
	if err != nil {
		return false, grpcError("cstx.refresh", err)
	}
	return resp.GetOk(), nil
}

// ── Extensions ──

func (r *remoteBackend) extensionRegister(ctx context.Context, contract *cstxproto.ExtensionContract) error {
	_, err := r.client.Extensions(ctx, &cstxserverpb.ExtensionsRequest{
		ProjectId: r.projectID,
		Action:    &cstxserverpb.ExtensionsRequest_Register{Register: contract},
	})
	return grpcError("extensions.register", err)
}

func (r *remoteBackend) extensionExportContract(ctx context.Context) (*cstxproto.ExtensionContract, error) {
	resp, err := r.client.Extensions(ctx, &cstxserverpb.ExtensionsRequest{
		ProjectId: r.projectID,
		Action:    &cstxserverpb.ExtensionsRequest_ExportContract{ExportContract: &cstxserverpb.EmptyAction{}},
	})
	if err != nil {
		return nil, grpcError("extensions.export_contract", err)
	}
	var out cstxproto.ExtensionContract
	if err := proto.Unmarshal(resp.GetContractPb(), &out); err != nil {
		return nil, &Error{Code: CodeInternal, Operation: "extensions.export_contract", Message: err.Error()}
	}
	return &out, nil
}

func (r *remoteBackend) extensionEnable(ctx context.Context, name string) error {
	_, err := r.client.Extensions(ctx, &cstxserverpb.ExtensionsRequest{
		ProjectId: r.projectID,
		Action:    &cstxserverpb.ExtensionsRequest_Enable{Enable: name},
	})
	return grpcError("extensions.enable", err)
}

func (r *remoteBackend) extensionList(ctx context.Context) (*cstxproto.ExtensionCatalog, error) {
	resp, err := r.client.Extensions(ctx, &cstxserverpb.ExtensionsRequest{
		ProjectId: r.projectID,
		Action:    &cstxserverpb.ExtensionsRequest_List{List: &cstxserverpb.EmptyAction{}},
	})
	if err != nil {
		return nil, grpcError("extensions.list", err)
	}
	return resp.GetCatalog(), nil
}

func (r *remoteBackend) extensionSchemas(ctx context.Context) (*cstxproto.NodeTypeCatalog, error) {
	resp, err := r.client.Extensions(ctx, &cstxserverpb.ExtensionsRequest{
		ProjectId: r.projectID,
		Action:    &cstxserverpb.ExtensionsRequest_Schemas{Schemas: &cstxserverpb.EmptyAction{}},
	})
	if err != nil {
		return nil, grpcError("extensions.schemas", err)
	}
	return resp.GetSchemas(), nil
}

func (r *remoteBackend) extensionAnchorConcepts(ctx context.Context) (*cstxproto.AnchorConceptCatalog, error) {
	resp, err := r.client.Extensions(ctx, &cstxserverpb.ExtensionsRequest{
		ProjectId: r.projectID,
		Action:    &cstxserverpb.ExtensionsRequest_AnchorConcepts{AnchorConcepts: &cstxserverpb.EmptyAction{}},
	})
	if err != nil {
		return nil, grpcError("extensions.anchor_concepts", err)
	}
	return resp.GetAnchorConcepts(), nil
}

// ── Graph Mutations ──

func (r *remoteBackend) graphParse(context.Context, *cstxproto.ParserPayload) (*cstxproto.Graph, uint64, error) {
	return nil, 0, r.unsupported("graph.parse")
}

func (r *remoteBackend) graphIngestNative(ctx context.Context, artifact string, data []byte, annotations *structpb.Struct) (*cstxproto.GraphIngestResult, error) {
	resp, err := r.client.Ingest(ctx, &cstxserverpb.IngestRequest{
		ProjectId:   r.projectID,
		Artifact:    artifact,
		Data:        data,
		Annotations: annotations,
	})
	if err != nil {
		return nil, grpcError("graph.ingest_native", err)
	}
	return resp.GetResult(), nil
}

func (r *remoteBackend) graphWrite(ctx context.Context, graph *cstxproto.Graph, mode cstxproto.WriteMode) (uint64, error) {
	wireBytes, err := proto.Marshal(graph)
	if err != nil {
		return 0, &Error{Code: CodeInvalidArgument, Operation: "graph.write", Message: err.Error()}
	}
	resp, err := r.client.Mutate(ctx, &cstxserverpb.MutateRequest{
		ProjectId: r.projectID,
		Op: &cstxserverpb.MutateRequest_Write{
			Write: &cstxserverpb.WriteOp{
				GraphPb: wireBytes,
				Mode:    mode,
			},
		},
	})
	if err != nil {
		return 0, grpcError("graph.write", err)
	}
	return resp.GetAffected(), nil
}

func (r *remoteBackend) graphDelete(ctx context.Context, selection *cstxproto.GraphSelection) (uint64, error) {
	resp, err := r.client.Mutate(ctx, &cstxserverpb.MutateRequest{
		ProjectId: r.projectID,
		Op:        &cstxserverpb.MutateRequest_Delete{Delete: selection},
	})
	if err != nil {
		return 0, grpcError("graph.delete", err)
	}
	return resp.GetAffected(), nil
}

func (r *remoteBackend) graphLink(ctx context.Context, nodeIDs []string, dataSource string) (*cstxproto.GraphLinkResult, error) {
	resp, err := r.client.Mutate(ctx, &cstxserverpb.MutateRequest{
		ProjectId: r.projectID,
		Op: &cstxserverpb.MutateRequest_Link{
			Link: &cstxserverpb.LinkOp{
				NodeIds:    nodeIDs,
				DataSource: dataSource,
			},
		},
	})
	if err != nil {
		return nil, grpcError("graph.link", err)
	}
	if resp.GetLinkResult() != nil {
		return resp.GetLinkResult(), nil
	}
	return &cstxproto.GraphLinkResult{}, nil
}

func (r *remoteBackend) graphUpdateNodeFlags(ctx context.Context, change *cstxproto.NodeFlagChange) (uint64, error) {
	resp, err := r.client.Mutate(ctx, &cstxserverpb.MutateRequest{
		ProjectId: r.projectID,
		Op:        &cstxserverpb.MutateRequest_UpdateFlags{UpdateFlags: change},
	})
	if err != nil {
		return 0, grpcError("graph.update_node_flags", err)
	}
	return resp.GetAffected(), nil
}

func (r *remoteBackend) graphPatchNodeAnnotations(ctx context.Context, update *cstxproto.NodeAnnotationUpdate) (uint64, error) {
	resp, err := r.client.Mutate(ctx, &cstxserverpb.MutateRequest{
		ProjectId: r.projectID,
		Op:        &cstxserverpb.MutateRequest_PatchAnnotations{PatchAnnotations: update},
	})
	if err != nil {
		return 0, grpcError("graph.patch_node_annotations", err)
	}
	return resp.GetAffected(), nil
}

// ── Zero-Double-Codec Reads & Queries ──

func (r *remoteBackend) querySingleChunk(ctx context.Context, op string, req *cstxserverpb.QueryRequest) (*cstxserverpb.GraphChunk, error) {
	stream, err := r.client.Query(ctx, req)
	if err != nil {
		return nil, grpcError(op, err)
	}
	chunk, err := stream.Recv()
	if err == io.EOF {
		return nil, nil
	}
	if err != nil {
		return nil, grpcError(op, err)
	}
	return chunk, nil
}

func (r *remoteBackend) graphNode(ctx context.Context, nodeID string) (*cstxproto.Node, error) {
	resp, err := r.client.Get(ctx, &cstxserverpb.GetRequest{
		ProjectId: r.projectID,
		Target:    &cstxserverpb.GetRequest_NodeId{NodeId: nodeID},
	})
	if err != nil {
		return nil, grpcError("graph.node", err)
	}
	var out cstxproto.Node
	if err := proto.Unmarshal(resp.GetNodePb(), &out); err != nil {
		return nil, &Error{Code: CodeInternal, Operation: "graph.node", Message: err.Error()}
	}
	return &out, nil
}

func (r *remoteBackend) graphFindNode(ctx context.Context, identifier string) (*cstxproto.Node, error) {
	resp, err := r.client.Get(ctx, &cstxserverpb.GetRequest{
		ProjectId: r.projectID,
		Target:    &cstxserverpb.GetRequest_FindNode{FindNode: identifier},
	})
	if err != nil {
		return nil, grpcError("graph.find_node", err)
	}
	var out cstxproto.Node
	if err := proto.Unmarshal(resp.GetNodePb(), &out); err != nil {
		return nil, &Error{Code: CodeInternal, Operation: "graph.find_node", Message: err.Error()}
	}
	return &out, nil
}

func (r *remoteBackend) graphRelationship(ctx context.Context, id string) (*cstxproto.Relationship, error) {
	resp, err := r.client.Get(ctx, &cstxserverpb.GetRequest{
		ProjectId: r.projectID,
		Target:    &cstxserverpb.GetRequest_RelationshipId{RelationshipId: id},
	})
	if err != nil {
		return nil, grpcError("graph.relationship", err)
	}
	var out cstxproto.Relationship
	if err := proto.Unmarshal(resp.GetRelationshipPb(), &out); err != nil {
		return nil, &Error{Code: CodeInternal, Operation: "graph.relationship", Message: err.Error()}
	}
	return &out, nil
}

func (r *remoteBackend) graphContains(ctx context.Context, nodeID string) (bool, error) {
	resp, err := r.client.Get(ctx, &cstxserverpb.GetRequest{
		ProjectId: r.projectID,
		Target:    &cstxserverpb.GetRequest_ContainsNode{ContainsNode: nodeID},
	})
	if err != nil {
		return false, grpcError("graph.contains", err)
	}
	return resp.GetBoolValue(), nil
}

func (r *remoteBackend) graphNodeCount(ctx context.Context) (uint64, error) {
	resp, err := r.client.Project(ctx, &cstxserverpb.ProjectRequest{
		ProjectId: r.projectID,
		Action:    &cstxserverpb.ProjectRequest_Info{Info: &cstxserverpb.EmptyAction{}},
	})
	if err != nil {
		return 0, grpcError("graph.node_count", err)
	}
	return resp.GetInfo().GetNodeCount(), nil
}

func (r *remoteBackend) graphRelationshipCount(ctx context.Context) (uint64, error) {
	resp, err := r.client.Project(ctx, &cstxserverpb.ProjectRequest{
		ProjectId: r.projectID,
		Action:    &cstxserverpb.ProjectRequest_Info{Info: &cstxserverpb.EmptyAction{}},
	})
	if err != nil {
		return 0, grpcError("graph.relationship_count", err)
	}
	return resp.GetInfo().GetRelationshipCount(), nil
}

func (r *remoteBackend) graphDegree(ctx context.Context, nodeID string, direction cstxproto.Direction) (uint64, error) {
	resp, err := r.client.Get(ctx, &cstxserverpb.GetRequest{
		ProjectId: r.projectID,
		Target: &cstxserverpb.GetRequest_Degree{
			Degree: &cstxserverpb.DegreeQuery{
				NodeId:    nodeID,
				Direction: direction,
			},
		},
	})
	if err != nil {
		return 0, grpcError("graph.degree", err)
	}
	return resp.GetUintValue(), nil
}

func (r *remoteBackend) graphFindAnchors(ctx context.Context, conceptName string) (*cstxproto.GraphAnchorCatalog, error) {
	resp, err := r.client.Get(ctx, &cstxserverpb.GetRequest{
		ProjectId: r.projectID,
		Target:    &cstxserverpb.GetRequest_FindAnchors{FindAnchors: conceptName},
	})
	if err != nil {
		return nil, grpcError("graph.find_anchors", err)
	}
	var out cstxproto.GraphAnchorCatalog
	if err := proto.Unmarshal(resp.GetAnchorsPb(), &out); err != nil {
		return nil, &Error{Code: CodeInternal, Operation: "graph.find_anchors", Message: err.Error()}
	}
	return &out, nil
}

func (r *remoteBackend) graphStats(ctx context.Context) (*cstxproto.GraphStats, error) {
	stats, err := r.client.Stats(ctx, &cstxserverpb.StatsRequest{
		ProjectId: r.projectID,
	})
	if err != nil {
		return nil, grpcError("graph.stats", err)
	}
	return stats, nil
}

func (r *remoteBackend) graphNodes(_ context.Context, query *cstxproto.NodeQuery) (graphCursor, error) {
	q := proto.Clone(query).(*cstxproto.NodeQuery)
	return &remoteCursor{
		backend: r,
		op:      "graph.nodes",
		buildReq: func(limit, page int) *cstxserverpb.QueryRequest {
			nq := proto.Clone(q).(*cstxproto.NodeQuery)
			nq.Window = overrideWindow(nq.Window, limit, page)
			return &cstxserverpb.QueryRequest{
				ProjectId: r.projectID,
				Target:    &cstxserverpb.QueryRequest_Nodes{Nodes: nq},
				Paged:     true,
			}
		},
	}, nil
}

func (r *remoteBackend) graphRelationships(_ context.Context, query *cstxproto.RelationshipQuery) (graphCursor, error) {
	q := proto.Clone(query).(*cstxproto.RelationshipQuery)
	return &remoteCursor{
		backend: r,
		op:      "graph.relationships",
		buildReq: func(limit, page int) *cstxserverpb.QueryRequest {
			rq := proto.Clone(q).(*cstxproto.RelationshipQuery)
			rq.Window = overrideWindow(rq.Window, limit, page)
			return &cstxserverpb.QueryRequest{
				ProjectId: r.projectID,
				Target:    &cstxserverpb.QueryRequest_Relationships{Relationships: rq},
				Paged:     true,
			}
		},
	}, nil
}

func (r *remoteBackend) graphNeighbors(_ context.Context, query *cstxproto.NeighborQuery) (graphCursor, error) {
	q := proto.Clone(query).(*cstxproto.NeighborQuery)
	return &remoteCursor{
		backend: r,
		op:      "graph.neighbors",
		buildReq: func(limit, page int) *cstxserverpb.QueryRequest {
			nb := proto.Clone(q).(*cstxproto.NeighborQuery)
			nb.Window = overrideWindow(nb.Window, limit, page)
			return &cstxserverpb.QueryRequest{
				ProjectId: r.projectID,
				Target:    &cstxserverpb.QueryRequest_Neighbors{Neighbors: nb},
				Paged:     true,
			}
		},
	}, nil
}

func (r *remoteBackend) graphQuery(_ context.Context, query *cstxproto.GraphQuery) (graphCursor, error) {
	q := proto.Clone(query).(*cstxproto.GraphQuery)
	return &remoteCursor{
		backend: r,
		op:      "graph.query",
		buildReq: func(limit, page int) *cstxserverpb.QueryRequest {
			gq := proto.Clone(q).(*cstxproto.GraphQuery)
			if gq.Options == nil {
				gq.Options = &cstxproto.QueryOptions{}
			}
			gq.Options.Window = overrideWindow(gq.Options.Window, limit, page)
			return &cstxserverpb.QueryRequest{
				ProjectId: r.projectID,
				Target:    &cstxserverpb.QueryRequest_Dsl{Dsl: gq},
				Paged:     true,
			}
		},
	}, nil
}

func (r *remoteBackend) graphAnalyze(ctx context.Context, algorithm *cstxproto.Algorithm, selection *string) (uint8, bool, graphCursor, error) {
	algClone := proto.Clone(algorithm).(*cstxproto.Algorithm)
	var selClone *string
	if selection != nil {
		s := *selection
		selClone = &s
	}

	initLimit := uint64(r.pageSize)
	initReq := &cstxserverpb.QueryRequest{
		ProjectId: r.projectID,
		Target: &cstxserverpb.QueryRequest_Algorithm{
			Algorithm: &cstxserverpb.AlgorithmQuery{
				Algorithm: algClone,
				Selection: selClone,
				Window: &cstxproto.QueryWindow{
					Limit: &initLimit,
					Page:  1,
				},
			},
		},
		Paged: true,
	}
	chunk, err := r.querySingleChunk(ctx, "graph.analyze", initReq)
	if err != nil {
		return 0, false, nil, err
	}
	if chunk == nil {
		return 0, false, nil, nil
	}
	if bv, ok := chunk.Data.(*cstxserverpb.GraphChunk_BoolValue); ok {
		return 1, bv.BoolValue, nil, nil
	}

	var firstPage cstxproto.GraphResultPage
	if err := proto.Unmarshal(chunk.GetResultPagePb(), &firstPage); err != nil {
		return 0, false, nil, &Error{Code: CodeInternal, Operation: "graph.analyze", Message: err.Error()}
	}

	cur := &remoteCursor{
		backend:      r,
		op:           "graph.analyze",
		cachedLimit:  r.pageSize,
		cachedPageNo: 1,
		cachedPage:   &firstPage,
		buildReq: func(limit, page int) *cstxserverpb.QueryRequest {
			return &cstxserverpb.QueryRequest{
				ProjectId: r.projectID,
				Target: &cstxserverpb.QueryRequest_Algorithm{
					Algorithm: &cstxserverpb.AlgorithmQuery{
						Algorithm: algClone,
						Selection: selClone,
						Window:    overrideWindow(nil, limit, page),
					},
				},
				Paged: true,
			}
		},
	}
	return 2, false, cur, nil
}

// Derived in-process graph handles are local-only operations.
func (r *remoteBackend) graphSubgraph(context.Context, []string, uint32) (engine, error) {
	return nil, r.unsupported("graph.subgraph")
}
func (r *remoteBackend) graphQuerySubgraph(context.Context, *cstxproto.GraphQuery) (engine, error) {
	return nil, r.unsupported("graph.query_subgraph")
}
func (r *remoteBackend) graphInducedSubgraph(context.Context, []string, []string) (engine, error) {
	return nil, r.unsupported("graph.induced_subgraph")
}
func (r *remoteBackend) graphFilter(context.Context, *cstxproto.NodeFilter, cstxproto.FilterDetail) (engine, *cstxproto.GraphProjectionReport, error) {
	return nil, nil, r.unsupported("graph.filter")
}
func (r *remoteBackend) graphElevate(context.Context, string) (engine, error) {
	return nil, r.unsupported("graph.elevate")
}
func (r *remoteBackend) graphDifference(context.Context, engine, string) (engine, error) {
	return nil, r.unsupported("graph.difference")
}
func (r *remoteBackend) graphMerge(context.Context, engine) (uint64, error) {
	return 0, r.unsupported("graph.merge")
}

func (r *remoteBackend) ragIndex(context.Context, *cstxproto.RagIndexPlan) (ragIndexSession, error) {
	return nil, r.unsupported("graph.rag.index")
}
func (r *remoteBackend) ragRetrieve(context.Context, *cstxproto.RagQuery) (ragRetrieval, error) {
	return nil, r.unsupported("graph.rag.retrieve")
}

// ── Repository & Version Control ──

func (r *remoteBackend) repoResolve(ctx context.Context, revision string) (string, error) {
	resp, err := r.client.Ref(ctx, &cstxserverpb.RefRequest{
		ProjectId: r.projectID,
		Action:    &cstxserverpb.RefRequest_Resolve{Resolve: revision},
	})
	if err != nil {
		return "", grpcError("repo.resolve", err)
	}
	return resp.GetCommitId(), nil
}

func (r *remoteBackend) repoHead(ctx context.Context, refName string) (*string, error) {
	resp, err := r.client.Ref(ctx, &cstxserverpb.RefRequest{
		ProjectId: r.projectID,
		Action:    &cstxserverpb.RefRequest_Head{Head: refName},
	})
	if err != nil {
		return nil, grpcError("repo.head", err)
	}
	if resp.CommitId == nil {
		return nil, nil
	}
	v := *resp.CommitId
	return &v, nil
}

func (r *remoteBackend) repoCheckout(ctx context.Context, revision string, force bool) (*cstxproto.Commit, error) {
	commit, err := r.client.Checkout(ctx, &cstxserverpb.CheckoutRequest{
		ProjectId: r.projectID,
		Revision:  revision,
		Force:     force,
	})
	if err != nil {
		return nil, grpcError("repo.checkout", err)
	}
	return commit, nil
}

func (r *remoteBackend) repoCommit(ctx context.Context, message, refName string, expectedHead *string, metadata *structpb.Struct) (*cstxproto.Commit, error) {
	resp, err := r.client.Commit(ctx, &cstxserverpb.CommitRequest{
		ProjectId: r.projectID,
		Options: &cstxserverpb.CommitOptions{
			Message:      message,
			RefName:      refName,
			ExpectedHead: expectedHead,
			Metadata:     metadata,
		},
	})
	if err != nil {
		return nil, grpcError("repo.commit", err)
	}
	return resp.GetCommit(), nil
}

func (r *remoteBackend) repoPrepare(context.Context, string, string, *string, *structpb.Struct, *int64) (*cstxproto.PublicationPlan, error) {
	return nil, r.unsupported("repo.prepare")
}
func (r *remoteBackend) repoAccept(context.Context, string) error {
	return r.unsupported("repo.accept")
}
func (r *remoteBackend) repoDiscard(context.Context) error {
	return r.unsupported("repo.discard")
}
func (r *remoteBackend) repoSynchronize(context.Context, *cstxproto.RepositoryState) error {
	return r.unsupported("repo.synchronize")
}
func (r *remoteBackend) repoContains(context.Context, string) (bool, error) {
	return false, r.unsupported("repo.contains")
}
func (r *remoteBackend) repoMissing(context.Context, *cstxproto.RepositoryObjectPlan) (*cstxproto.ObjectSelection, error) {
	return nil, r.unsupported("repo.missing")
}
func (r *remoteBackend) repoReleaseTransientObjects(context.Context) error {
	return r.unsupported("repo.release_transient_objects")
}

func (r *remoteBackend) repoDiff(ctx context.Context, baseRef, headRef string, limit *uint64, detail cstxproto.DiffDetail) (*cstxproto.GraphDiff, error) {
	resp, err := r.client.Inspect(ctx, &cstxserverpb.InspectRequest{
		ProjectId: r.projectID,
		Query: &cstxserverpb.InspectRequest_Diff{
			Diff: &cstxserverpb.DiffQuery{
				BaseRef: baseRef,
				HeadRef: headRef,
				Limit:   limit,
				Detail:  detail,
			},
		},
	})
	if err != nil {
		return nil, grpcError("repo.diff", err)
	}
	return resp.GetDiff(), nil
}

func (r *remoteBackend) repoLog(ctx context.Context, revision string, limit int) (*cstxproto.CommitLog, error) {
	if limit < 0 {
		return nil, &Error{Code: CodeInvalidArgument, Operation: "repo.log", Message: "limit must be non-negative"}
	}
	resp, err := r.client.Inspect(ctx, &cstxserverpb.InspectRequest{
		ProjectId: r.projectID,
		Query: &cstxserverpb.InspectRequest_Log{
			Log: &cstxserverpb.LogQuery{
				RefName: revision,
				Limit:   uint64(limit),
			},
		},
	})
	if err != nil {
		return nil, grpcError("repo.log", err)
	}
	return resp.GetLog(), nil
}

func (r *remoteBackend) repoEntities(ctx context.Context, revision string, entityIDs []string) (*cstxproto.Graph, error) {
	resp, err := r.client.Inspect(ctx, &cstxserverpb.InspectRequest{
		ProjectId: r.projectID,
		Query: &cstxserverpb.InspectRequest_Entities{
			Entities: &cstxserverpb.EntitiesQuery{
				Revision:  revision,
				EntityIds: entityIDs,
			},
		},
	})
	if err != nil {
		return nil, grpcError("repo.entities", err)
	}
	var out cstxproto.Graph
	if err := proto.Unmarshal(resp.GetEntitiesPb(), &out); err != nil {
		return nil, &Error{Code: CodeInternal, Operation: "repo.entities", Message: err.Error()}
	}
	return &out, nil
}

func (r *remoteBackend) repoHistory(ctx context.Context, entityID, revision string, limit *int) (*cstxproto.EntityHistory, error) {
	var lim *uint64
	if limit != nil {
		if *limit < 0 {
			return nil, &Error{Code: CodeInvalidArgument, Operation: "repo.history", Message: "limit must be non-negative"}
		}
		v := uint64(*limit)
		lim = &v
	}
	resp, err := r.client.Inspect(ctx, &cstxserverpb.InspectRequest{
		ProjectId: r.projectID,
		Query: &cstxserverpb.InspectRequest_History{
			History: &cstxserverpb.HistoryQuery{
				EntityId: entityID,
				Revision: revision,
				Limit:    lim,
			},
		},
	})
	if err != nil {
		return nil, grpcError("repo.history", err)
	}
	return resp.GetHistory(), nil
}

func (r *remoteBackend) repoBranch(ctx context.Context, name, startPoint string) (string, error) {
	resp, err := r.client.Ref(ctx, &cstxserverpb.RefRequest{
		ProjectId: r.projectID,
		Action: &cstxserverpb.RefRequest_Branch{
			Branch: &cstxserverpb.BranchAction{
				Name:       name,
				StartPoint: startPoint,
			},
		},
	})
	if err != nil {
		return "", grpcError("repo.branch", err)
	}
	return resp.GetCommitId(), nil
}

func (r *remoteBackend) repoMerge(ctx context.Context, source, target string, expectedHead, message *string) (*cstxproto.Commit, error) {
	opts := &cstxserverpb.CommitOptions{
		ExpectedHead: expectedHead,
	}
	if message != nil {
		opts.Message = *message
	}
	resp, err := r.client.Merge(ctx, &cstxserverpb.MergeRequest{
		ProjectId: r.projectID,
		Source:    source,
		Target:    target,
		Options:   opts,
	})
	if err != nil {
		return nil, grpcError("repo.merge", err)
	}
	return resp.GetCommit(), nil
}

func (r *remoteBackend) repoStat(ctx context.Context, revision string, excludeMask, includeMask uint64) (*cstxproto.GraphStats, error) {
	rev := revision
	stats, err := r.client.Stats(ctx, &cstxserverpb.StatsRequest{
		ProjectId:        r.projectID,
		ExcludeFlagsMask: excludeMask,
		IncludeFlagsMask: includeMask,
		Revision:         &rev,
	})
	if err != nil {
		return nil, grpcError("repo.stat", err)
	}
	return stats, nil
}

func (r *remoteBackend) repoDelta(ctx context.Context, revision string, startTimestamp, endTimestamp *int64) (*cstxproto.GraphChangeSummary, error) {
	resp, err := r.client.Inspect(ctx, &cstxserverpb.InspectRequest{
		ProjectId: r.projectID,
		Query: &cstxserverpb.InspectRequest_Delta{
			Delta: &cstxserverpb.DeltaQuery{
				Revision:       revision,
				StartTimestamp: startTimestamp,
				EndTimestamp:   endTimestamp,
			},
		},
	})
	if err != nil {
		return nil, grpcError("repo.delta", err)
	}
	return resp.GetDelta(), nil
}

func (r *remoteBackend) subscribe(ctx context.Context, req *cstxserverpb.SubscribeRequest) (*CommitStream, error) {
	subReq := &cstxserverpb.SubscribeRequest{}
	if req != nil {
		subReq = proto.Clone(req).(*cstxserverpb.SubscribeRequest)
	}
	if len(subReq.ProjectIds) == 0 {
		subReq.ProjectIds = []string{r.projectID}
	}
	subCtx, cancel := context.WithCancel(ctx)
	stream, err := r.client.Subscribe(subCtx, subReq)
	if err != nil {
		cancel()
		return nil, grpcError("cstx.subscribe", err)
	}
	return &CommitStream{stream: stream, cancel: cancel}, nil
}

// ── Remote Cursor ──

func overrideWindow(base *cstxproto.QueryWindow, limit, page int) *cstxproto.QueryWindow {
	w := &cstxproto.QueryWindow{}
	if base != nil {
		w = proto.Clone(base).(*cstxproto.QueryWindow)
	}
	if limit > 0 {
		l := uint64(limit)
		w.Limit = &l
	}
	if page > 0 {
		w.Page = uint64(page)
	}
	return w
}

type remoteCursor struct {
	backend      *remoteBackend
	op           string
	buildReq     func(limit, page int) *cstxserverpb.QueryRequest
	cachedLimit  int
	cachedPageNo int
	cachedPage   *cstxproto.GraphResultPage
}

func (c *remoteCursor) page(ctx context.Context, limit, page int) (*cstxproto.GraphResultPage, error) {
	if limit <= 0 {
		limit = c.backend.pageSize
	}
	if page <= 0 {
		page = 1
	}
	if c.cachedPage != nil && c.cachedLimit == limit && c.cachedPageNo == page {
		return proto.Clone(c.cachedPage).(*cstxproto.GraphResultPage), nil
	}
	chunk, err := c.backend.querySingleChunk(ctx, c.op, c.buildReq(limit, page))
	if err != nil {
		return nil, err
	}
	var out cstxproto.GraphResultPage
	if chunk != nil {
		if err := proto.Unmarshal(chunk.GetResultPagePb(), &out); err != nil {
			return nil, &Error{Code: CodeInternal, Operation: c.op, Message: err.Error()}
		}
	}
	return &out, nil
}

func (c *remoteCursor) close() {
	c.cachedPage = nil
}
