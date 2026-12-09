package cstx

import (
	"context"
	"errors"
	"sync"

	"github.com/chainreactors/libcstx/go/proto/cstxproto"
	"github.com/chainreactors/libcstx/go/proto/cstxserverpb"
)

// DefaultCursorPageSize is the default page size for native graph cursors.
const DefaultCursorPageSize = 500

type runtimeConfig struct {
	projectID         string
	cursorPageSize    int
	storagePath       string
	storageDurability string
	storageCacheBytes uint64
	memoryBudgetBytes uint64
	spillEnabled      *bool
	spillDir          *string
	pageCacheBytes    uint64
}

func normalizeRuntimeConfig(value *cstxproto.RuntimeConfig) runtimeConfig {
	config := runtimeConfig{projectID: "default", cursorPageSize: DefaultCursorPageSize}
	if value == nil {
		return config
	}
	if value.ProjectId != "" {
		config.projectID = value.ProjectId
	}
	if value.CursorPageSize > 0 {
		config.cursorPageSize = int(value.CursorPageSize)
	}
	config.storagePath = value.StoragePath
	config.storageDurability = value.StorageDurability
	config.storageCacheBytes = value.StorageCacheBytes
	config.memoryBudgetBytes = value.MemoryBudgetBytes
	config.spillEnabled = value.SpillEnabled
	config.spillDir = value.SpillDir
	config.pageCacheBytes = value.PageCacheBytes
	return config
}

// CSTX is the single owner of shared schema, graph, and repository
// state. Create it with Open or OpenFile and release it with Close.
type CSTX struct {
	eng         engine
	projectID   string
	storagePath string

	// Extensions, Graph, Rag, and Repo are lightweight namespaces sharing
	// this runtime's state.
	Extensions *Extensions
	Graph      *Graph
	Rag        *Rag
	Repo       *Repository

	mu     sync.Mutex
	closed bool
}

// Open creates an in-memory, single-file native runtime, or remote gRPC runtime
// depending on RuntimeConfig.StoragePath (`grpc://`, `grpcs://`, `http://`, `https://`).
func Open(ctx context.Context, value *cstxproto.RuntimeConfig) (*CSTX, error) {
	if err := contextError(ctx); err != nil {
		return nil, err
	}
	config := normalizeRuntimeConfig(value)
	var (
		eng engine
		err error
	)
	if isRemoteURI(config.storagePath) {
		remote, resolvedProjectID, dialErr := newRemoteBackend(ctx, config)
		if dialErr != nil {
			return nil, dialErr
		}
		config.projectID = resolvedProjectID
		eng = remote
	} else {
		eng, err = newEngine(config)
		if err != nil {
			return nil, err
		}
	}
	rt := wrapRuntime(eng, config.projectID)
	rt.storagePath = config.storagePath
	return rt, nil
}

// OpenFile opens or creates a single-file `.cstx` database at path, or connects
// to a remote `cstxd` server when path is a `grpc://` / `grpcs://` URI.
func OpenFile(ctx context.Context, path string) (*CSTX, error) {
	return Open(ctx, &cstxproto.RuntimeConfig{StoragePath: path})
}

// Subscribe streams commit events from a remote `cstxd` server.
// Returns CodeUnsupported for local in-process runtimes.
func (c *CSTX) Subscribe(ctx context.Context, req *cstxserverpb.SubscribeRequest) (*CommitStream, error) {
	if err := contextError(ctx); err != nil {
		return nil, err
	}
	remote, ok := c.eng.(*remoteBackend)
	if !ok {
		return nil, &Error{
			Code:      CodeUnsupported,
			Operation: "runtime.subscribe",
			Message:   "subscribe is only supported when connected to a remote cstxd server",
		}
	}
	return remote.subscribe(ctx, req)
}

func wrapRuntime(eng engine, projectID string) *CSTX {
	rt := &CSTX{eng: eng, projectID: projectID}
	rt.Extensions = &Extensions{eng: eng}
	rt.Graph = &Graph{eng: eng}
	rt.Rag = &Rag{eng: eng}
	rt.Repo = &Repository{eng: eng}
	return rt
}

func contextError(ctx context.Context) error {
	if ctx == nil {
		return errors.New("cstx: nil context")
	}
	return ctx.Err()
}

// ProjectID returns the immutable project namespace supplied at Open.
func (c *CSTX) ProjectID() string { return c.projectID }

// StoragePath returns the backing `.cstx` file path, or "" for in-memory runtimes.
func (c *CSTX) StoragePath() string { return c.storagePath }

// Vacuum compacts unreachable objects from a file-backed `.cstx` store.
func (c *CSTX) Vacuum(ctx context.Context) (*cstxproto.VacuumStats, error) {
	if err := contextError(ctx); err != nil {
		return nil, err
	}
	return c.eng.vacuum(ctx)
}

// Verify cryptographically verifies superblocks, manifests, and live objects
// in a file-backed `.cstx` store.
func (c *CSTX) Verify(ctx context.Context) (*cstxproto.VerifyStats, error) {
	if err := contextError(ctx); err != nil {
		return nil, err
	}
	return c.eng.verify(ctx)
}

// StorageStats returns physical file and LRU cache metrics for a file-backed
// `.cstx` store.
func (c *CSTX) StorageStats(ctx context.Context) (*cstxproto.StorageStats, error) {
	if err := contextError(ctx); err != nil {
		return nil, err
	}
	return c.eng.storageStats(ctx)
}

// Sync flushes buffered file-store pages to disk.
func (c *CSTX) Sync(ctx context.Context) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	return c.eng.sync(ctx)
}

// Refresh synchronizes metadata with commits written by other processes.
func (c *CSTX) Refresh(ctx context.Context) (bool, error) {
	if err := contextError(ctx); err != nil {
		return false, err
	}
	return c.eng.refresh(ctx)
}

// MemoryStats returns unified native memory and spill metrics across graph
// storage, file store cache, communities, and the built-in lexical index.
func (c *CSTX) MemoryStats(ctx context.Context) (*cstxproto.MemoryStats, error) {
	if err := contextError(ctx); err != nil {
		return nil, err
	}
	return c.eng.memoryStats(ctx)
}

// ReleaseCaches drops decoded page caches, zstd codec pools, and lazy
// substring indexes to minimize idle memory usage.
func (c *CSTX) ReleaseCaches(ctx context.Context) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	return c.eng.releaseCaches(ctx)
}

// SearchPartitions executes a globally comparable BM25 retrieval across
// multiple CSTX partitions in parallel and returns one globally ranked top-K result.
func SearchPartitions(ctx context.Context, partitions []*CSTX, query *cstxproto.RagQuery) (*cstxproto.MultiPartitionRagResult, error) {
	if err := contextError(ctx); err != nil {
		return nil, err
	}
	if query == nil {
		return nil, &Error{Code: CodeInvalidArgument, Operation: "cstx.search_partitions", Message: "query must not be nil"}
	}
	return searchPartitionsNative(ctx, partitions, query)
}

// Close releases shared state and invalidates retained services and cursors.
// Repeated calls are safe.
func (c *CSTX) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return nil
	}
	c.closed = true
	return c.eng.close()
}

// Closed reports whether Close has been called.
func (c *CSTX) Closed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

// LastChange returns the IDs changed by the most recent committed mutation.
func (c *CSTX) LastChange(ctx context.Context) (*cstxproto.GraphChangeSet, error) {
	if err := contextError(ctx); err != nil {
		return nil, err
	}
	return c.eng.lastChange(ctx)
}
