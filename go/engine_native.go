package cstx

/*
#cgo linux,amd64 LDFLAGS: -L${SRCDIR}/lib/linux_amd64 -lcstx_ffi -lm -ldl -lpthread
#cgo linux,arm64 LDFLAGS: -L${SRCDIR}/lib/linux_arm64 -lcstx_ffi -lm -ldl -lpthread
#cgo darwin,amd64 LDFLAGS: -L${SRCDIR}/lib/darwin_amd64 -lcstx_ffi -lm -framework Security -framework CoreFoundation
#cgo darwin,arm64 LDFLAGS: -L${SRCDIR}/lib/darwin_arm64 -lcstx_ffi -lm -framework Security -framework CoreFoundation
#cgo windows,amd64 LDFLAGS: -L${SRCDIR}/lib/windows_amd64 -lcstx_ffi -lws2_32 -luserenv -lbcrypt -lntdll -ladvapi32
#include "cstx_ffi.h"
#include <stdlib.h>
*/
import "C"

import (
	"context"
	"fmt"
	"runtime"
	"sync"
	"unsafe"

	"github.com/chainreactors/libcstx/go/proto/cstxproto"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"
)

type nativeEngine struct {
	handle *C.CstxHandle
}

func newEngine(config runtimeConfig) (engine, error) {
	payload, bp, err := marshalProto(&cstxproto.RuntimeConfig{
		ProjectId:         config.projectID,
		CursorPageSize:    uint64(config.cursorPageSize),
		StoragePath:       config.storagePath,
		StorageDurability: config.storageDurability,
		StorageCacheBytes: config.storageCacheBytes,
		MemoryBudgetBytes: config.memoryBudgetBytes,
		SpillEnabled:      config.spillEnabled,
		SpillDir:          config.spillDir,
		PageCacheBytes:    config.pageCacheBytes,
	})
	if err != nil {
		return nil, err
	}
	defer releaseMarshalBuf(bp)
	var handle *C.CstxHandle
	err = statusCall("cstx.open", func(errBuf *C.CstxBuffer) C.CstxStatusCode {
		rc := C.cstx_open(byteSlice(payload), &handle, errBuf)
		runtime.KeepAlive(payload)
		return rc
	})
	if err != nil {
		return nil, err
	}
	eng := &nativeEngine{handle: handle}
	runtime.SetFinalizer(eng, (*nativeEngine).finalize)
	return eng, nil
}

func (e *nativeEngine) finalize() { _ = e.close() }

func (e *nativeEngine) close() error {
	if e.handle != nil {
		C.cstx_free(e.handle)
		e.handle = nil
		runtime.SetFinalizer(e, nil)
	}
	return nil
}

// adoptHandle takes ownership of a runtime handle the native side just
// produced. Every derived-graph operation returns one, so the finalizer is set
// in one place instead of at each call site.
func adoptHandle(handle *C.CstxHandle) engine {
	derived := &nativeEngine{handle: handle}
	runtime.SetFinalizer(derived, (*nativeEngine).finalize)
	return derived
}

// peerHandle reads the native handle out of another engine. The binary graph
// operations are the only place one runtime reaches into another, and a
// non-native peer cannot satisfy them.
func peerHandle(other engine, operation string) (*C.CstxHandle, error) {
	native, ok := other.(*nativeEngine)
	if !ok || native.handle == nil {
		return nil, &Error{Code: CodeInvalidArgument, Operation: operation, Message: "other graph is not an open native runtime"}
	}
	return native.handle, nil
}

func (e *nativeEngine) graphSubgraph(_ context.Context, seedIDs []string, depth uint32) (engine, error) {
	payload, bp, err := marshalProto(&cstxproto.GraphSelection{NodeIds: seedIDs})
	if err != nil {
		return nil, err
	}
	defer releaseMarshalBuf(bp)
	var handle *C.CstxHandle
	err = statusCall("graph.subgraph", func(errBuf *C.CstxBuffer) C.CstxStatusCode {
		rc := C.cstx_graph_subgraph(e.handle, byteSlice(payload), C.uint32_t(depth), &handle, errBuf)
		runtime.KeepAlive(payload)
		return rc
	})
	if err != nil {
		return nil, err
	}
	return adoptHandle(handle), nil
}

// derivedHandle runs one native call that produces a new runtime handle from a
// serialized request.
func (e *nativeEngine) derivedHandle(
	operation string,
	request []byte,
	call func(handle *C.CstxHandle, payload C.CstxSlice, output **C.CstxHandle, errBuf *C.CstxBuffer) C.CstxStatusCode,
) (engine, error) {
	var handle *C.CstxHandle
	err := statusCall(operation, func(errBuf *C.CstxBuffer) C.CstxStatusCode {
		rc := call(e.handle, byteSlice(request), &handle, errBuf)
		runtime.KeepAlive(request)
		return rc
	})
	if err != nil {
		return nil, err
	}
	return adoptHandle(handle), nil
}

func (e *nativeEngine) graphQuerySubgraph(_ context.Context, query *cstxproto.GraphQuery) (engine, error) {
	payload, bp, err := marshalProto(query)
	if err != nil {
		return nil, err
	}
	defer releaseMarshalBuf(bp)
	return e.derivedHandle("graph.query_subgraph", payload,
		func(handle *C.CstxHandle, request C.CstxSlice, output **C.CstxHandle, errBuf *C.CstxBuffer) C.CstxStatusCode {
			return C.cstx_graph_query_subgraph(handle, request, output, errBuf)
		})
}

func (e *nativeEngine) graphInducedSubgraph(_ context.Context, nodeIDs, relationshipIDs []string) (engine, error) {
	payload, bp, err := marshalProto(&cstxproto.GraphSelection{NodeIds: nodeIDs, RelationshipIds: relationshipIDs})
	if err != nil {
		return nil, err
	}
	defer releaseMarshalBuf(bp)
	return e.derivedHandle("graph.induced_subgraph", payload,
		func(handle *C.CstxHandle, request C.CstxSlice, output **C.CstxHandle, errBuf *C.CstxBuffer) C.CstxStatusCode {
			return C.cstx_graph_induced_subgraph(handle, request, output, errBuf)
		})
}

func (e *nativeEngine) graphFilter(_ context.Context, filter *cstxproto.NodeFilter, detail cstxproto.FilterDetail) (engine, *cstxproto.GraphProjectionReport, error) {
	payload, bp, err := marshalProto(filter)
	if err != nil {
		return nil, nil, err
	}
	defer releaseMarshalBuf(bp)
	var handle *C.CstxHandle
	var report cstxproto.GraphProjectionReport
	if err := unmarshalBufferResult("graph.filter", &report, func(out, errBuf *C.CstxBuffer) C.CstxStatusCode {
		rc := C.cstx_graph_filter(e.handle, byteSlice(payload), C.int32_t(detail), &handle, out, errBuf)
		runtime.KeepAlive(payload)
		return rc
	}); err != nil {
		return nil, nil, err
	}
	return adoptHandle(handle), &report, nil
}

func (e *nativeEngine) graphElevate(_ context.Context, conceptName string) (engine, error) {
	var handle *C.CstxHandle
	err := statusCall("graph.elevate", func(errBuf *C.CstxBuffer) C.CstxStatusCode {
		rc := C.cstx_graph_elevate(e.handle, stringSlice(conceptName), &handle, errBuf)
		runtime.KeepAlive(conceptName)
		return rc
	})
	if err != nil {
		return nil, err
	}
	return adoptHandle(handle), nil
}

func (e *nativeEngine) graphDifference(_ context.Context, other engine, nodeType string) (engine, error) {
	right, err := peerHandle(other, "graph.difference")
	if err != nil {
		return nil, err
	}
	var handle *C.CstxHandle
	if err := statusCall("graph.difference", func(errBuf *C.CstxBuffer) C.CstxStatusCode {
		rc := C.cstx_graph_difference(e.handle, right, stringSlice(nodeType), &handle, errBuf)
		runtime.KeepAlive(nodeType)
		return rc
	}); err != nil {
		return nil, err
	}
	return adoptHandle(handle), nil
}

func (e *nativeEngine) graphMerge(_ context.Context, other engine) (uint64, error) {
	source, err := peerHandle(other, "graph.merge")
	if err != nil {
		return 0, err
	}
	return countResult("graph.merge", func(out *C.uint64_t, errBuf *C.CstxBuffer) C.CstxStatusCode {
		return C.cstx_graph_merge(e.handle, source, out, errBuf)
	})
}

func (e *nativeEngine) graphDelete(_ context.Context, selection *cstxproto.GraphSelection) (uint64, error) {
	payload, bp, err := marshalProto(selection)
	if err != nil {
		return 0, err
	}
	defer releaseMarshalBuf(bp)
	return countResult("graph.delete", func(out *C.uint64_t, errBuf *C.CstxBuffer) C.CstxStatusCode {
		rc := C.cstx_graph_delete(e.handle, byteSlice(payload), out, errBuf)
		runtime.KeepAlive(payload)
		return rc
	})
}

// --- C transport helpers -------------------------------------------------

func byteSlice(value []byte) C.CstxSlice {
	if len(value) == 0 {
		return C.CstxSlice{}
	}
	return C.CstxSlice{data: (*C.uint8_t)(unsafe.Pointer(&value[0])), len: C.size_t(len(value))}
}

func stringSlice(value string) C.CstxSlice {
	if len(value) == 0 {
		return C.CstxSlice{}
	}
	return C.CstxSlice{data: (*C.uint8_t)(unsafe.Pointer(unsafe.StringData(value))), len: C.size_t(len(value))}
}

func statusCodeFallback(code C.CstxStatusCode) Code {
	switch code {
	case C.CSTX_INVALID_ARGUMENT:
		return CodeInvalidArgument
	case C.CSTX_NOT_FOUND:
		return CodeNotFound
	case C.CSTX_CONFLICT:
		return CodeConflict
	case C.CSTX_NOT_INITIALIZED:
		return CodeNotInitialized
	case C.CSTX_UNSUPPORTED:
		return CodeUnsupported
	case C.CSTX_VALIDATION:
		return CodeValidation
	case C.CSTX_PARSE:
		return CodeParse
	case C.CSTX_IO:
		return CodeIO
	case C.CSTX_CORRUPT_DATA:
		return CodeCorruptData
	case C.CSTX_CURSOR_INVALIDATED:
		return CodeCursorInvalidated
	case C.CSTX_STALE_OPERATION:
		return CodeStaleOperation
	case C.CSTX_STALE_RECALL:
		return CodeStaleRecall
	default:
		return CodeInternal
	}
}

func freeBuffer(buffer *C.CstxBuffer) {
	if buffer.data != nil {
		C.cstx_buffer_free(buffer)
	}
}

// bufferBytes returns a temporary slice over a native buffer without copying.
// The view is only valid until freeBuffer(buffer) is called.
func bufferBytes(buffer *C.CstxBuffer) []byte {
	if buffer.data == nil || buffer.len == 0 {
		return nil
	}
	return unsafe.Slice((*byte)(unsafe.Pointer(buffer.data)), int(buffer.len))
}

func statusError(rc C.CstxStatusCode, op string, errBuf *C.CstxBuffer) error {
	if rc == C.CSTX_OK {
		if errBuf.data != nil {
			C.cstx_buffer_free(errBuf)
		}
		return nil
	}
	defer freeBuffer(errBuf)
	cerr := parseError(bufferBytes(errBuf), statusCodeFallback(rc))
	if cerr.Operation == "" {
		cerr.Operation = op
	}
	return cerr
}

func statusCall(op string, call func(errBuf *C.CstxBuffer) C.CstxStatusCode) error {
	var errBuf C.CstxBuffer
	return statusError(call(&errBuf), op, &errBuf)
}

type vtMarshaler interface {
	SizeVT() int
	MarshalToSizedBufferVT([]byte) (int, error)
}

type vtUnmarshaler interface {
	UnmarshalVT([]byte) error
}

const maxPooledMarshalBytes = 4 << 20 // 4 MiB cap prevents giant single-shot payloads from pinning memory.

var marshalBufPool = sync.Pool{
	New: func() any {
		buf := make([]byte, 0, 4096)
		return &buf
	},
}

func releaseMarshalBuf(bp *[]byte) {
	if bp != nil {
		*bp = (*bp)[:0]
		marshalBufPool.Put(bp)
	}
}

func marshalProto(msg proto.Message) ([]byte, *[]byte, error) {
	if vt, ok := msg.(vtMarshaler); ok {
		size := vt.SizeVT()
		if size == 0 {
			return nil, nil, nil
		}
		if size <= maxPooledMarshalBytes {
			bp := marshalBufPool.Get().(*[]byte)
			buf := *bp
			if cap(buf) < size {
				buf = make([]byte, size)
			} else {
				buf = buf[:size]
			}
			*bp = buf
			n, err := vt.MarshalToSizedBufferVT(buf)
			if err != nil {
				releaseMarshalBuf(bp)
				return nil, nil, err
			}
			return buf[:n], bp, nil
		}
		buf := make([]byte, size)
		n, err := vt.MarshalToSizedBufferVT(buf)
		if err != nil {
			return nil, nil, err
		}
		return buf[:n], nil, nil
	}
	data, err := proto.Marshal(msg)
	return data, nil, err
}

func unmarshalProto(data []byte, msg proto.Message) error {
	if vt, ok := msg.(vtUnmarshaler); ok {
		return vt.UnmarshalVT(data)
	}
	return proto.Unmarshal(data, msg)
}

// unmarshalBufferResult decodes a protobuf message directly from the native C
// buffer before freeing it. Both generated UnmarshalVT and
// google.golang.org/protobuf always copy bytes and strings into Go-owned
// storage during Unmarshal, so skipping an intermediate Go []byte copy saves
// one full-payload allocation per FFI call.
func unmarshalBufferResult(op string, message proto.Message, call func(out, errBuf *C.CstxBuffer) C.CstxStatusCode) error {
	var out, errBuf C.CstxBuffer
	if err := statusError(call(&out, &errBuf), op, &errBuf); err != nil {
		freeBuffer(&out)
		return err
	}
	defer freeBuffer(&out)
	if err := unmarshalProto(bufferBytes(&out), message); err != nil {
		return fmt.Errorf("cstx: decode %T protobuf for %s: %w", message, op, err)
	}
	return nil
}

// protoResult is the protobuf member of this family. Structured data crosses
// the ABI as a generated message, so this is the shape most native calls need;
// the other helpers cover the scalar returns.
//
// T is the message and PT its pointer, which is what protobuf methods are
// declared on and what every caller wants back. Returning the message by value
// instead would copy its internal MessageState, mutex included.
func protoResult[T any, PT interface {
	*T
	proto.Message
}](op string, call func(out, errBuf *C.CstxBuffer) C.CstxStatusCode) (PT, error) {
	message := PT(new(T))
	if err := unmarshalBufferResult(op, message, call); err != nil {
		return nil, err
	}
	return message, nil
}

func textResult(op string, call func(out, errBuf *C.CstxBuffer) C.CstxStatusCode) (string, error) {
	var out, errBuf C.CstxBuffer
	if err := statusError(call(&out, &errBuf), op, &errBuf); err != nil {
		freeBuffer(&out)
		return "", err
	}
	defer freeBuffer(&out)
	return string(bufferBytes(&out)), nil
}

func countResult(op string, call func(out *C.uint64_t, errBuf *C.CstxBuffer) C.CstxStatusCode) (uint64, error) {
	var out C.uint64_t
	var errBuf C.CstxBuffer
	if err := statusError(call(&out, &errBuf), op, &errBuf); err != nil {
		return 0, err
	}
	return uint64(out), nil
}

func boolResult(op string, call func(out *C.uint8_t, errBuf *C.CstxBuffer) C.CstxStatusCode) (bool, error) {
	var out C.uint8_t
	var errBuf C.CstxBuffer
	if err := statusError(call(&out, &errBuf), op, &errBuf); err != nil {
		return false, err
	}
	return out != 0, nil
}

// --- runtime -------------------------------------------------------------

func (e *nativeEngine) lastChange(_ context.Context) (*cstxproto.GraphChangeSet, error) {
	return protoResult[cstxproto.GraphChangeSet]("cstx.last_change", func(out, errBuf *C.CstxBuffer) C.CstxStatusCode {
		return C.cstx_last_change(e.handle, out, errBuf)
	})
}

func (e *nativeEngine) vacuum(_ context.Context) (*cstxproto.VacuumStats, error) {
	return protoResult[cstxproto.VacuumStats]("cstx.vacuum", func(out, errBuf *C.CstxBuffer) C.CstxStatusCode {
		return C.cstx_vacuum(e.handle, out, errBuf)
	})
}

func (e *nativeEngine) verify(_ context.Context) (*cstxproto.VerifyStats, error) {
	return protoResult[cstxproto.VerifyStats]("cstx.verify", func(out, errBuf *C.CstxBuffer) C.CstxStatusCode {
		return C.cstx_verify(e.handle, out, errBuf)
	})
}

func (e *nativeEngine) storageStats(_ context.Context) (*cstxproto.StorageStats, error) {
	return protoResult[cstxproto.StorageStats]("cstx.storage_stats", func(out, errBuf *C.CstxBuffer) C.CstxStatusCode {
		return C.cstx_storage_stats(e.handle, out, errBuf)
	})
}

func (e *nativeEngine) sync(_ context.Context) error {
	return statusCall("cstx.sync", func(errBuf *C.CstxBuffer) C.CstxStatusCode {
		return C.cstx_sync(e.handle, errBuf)
	})
}

func (e *nativeEngine) refresh(_ context.Context) (bool, error) {
	return boolResult("cstx.refresh", func(out *C.uint8_t, errBuf *C.CstxBuffer) C.CstxStatusCode {
		return C.cstx_refresh(e.handle, out, errBuf)
	})
}

func (e *nativeEngine) memoryStats(_ context.Context) (*cstxproto.MemoryStats, error) {
	return protoResult[cstxproto.MemoryStats]("cstx.memory_stats", func(out, errBuf *C.CstxBuffer) C.CstxStatusCode {
		return C.cstx_memory_stats(e.handle, out, errBuf)
	})
}

func (e *nativeEngine) releaseCaches(_ context.Context) error {
	return statusCall("cstx.release_caches", func(errBuf *C.CstxBuffer) C.CstxStatusCode {
		return C.cstx_release_caches(e.handle, errBuf)
	})
}

func searchPartitionsNative(_ context.Context, partitions []*CSTX, query *cstxproto.RagQuery) (*cstxproto.MultiPartitionRagResult, error) {
	payload, bp, err := marshalProto(query)
	if err != nil {
		return nil, err
	}
	defer releaseMarshalBuf(bp)

	n := len(partitions)
	if n == 0 {
		return protoResult[cstxproto.MultiPartitionRagResult]("cstx.search_partitions", func(out, errBuf *C.CstxBuffer) C.CstxStatusCode {
			rc := C.cstx_search_partitions(nil, 0, byteSlice(payload), out, errBuf)
			runtime.KeepAlive(payload)
			return rc
		})
	}

	ptrSize := unsafe.Sizeof((*C.CstxHandle)(nil))
	raw := C.malloc(C.size_t(n) * C.size_t(ptrSize))
	if raw == nil {
		return nil, &Error{Code: CodeInternal, Operation: "cstx.search_partitions", Message: "out of memory allocating handle array"}
	}
	defer C.free(raw)
	handles := unsafe.Slice((**C.CstxHandle)(raw), n)
	for i, part := range partitions {
		if part == nil {
			return nil, &Error{Code: CodeInvalidArgument, Operation: "cstx.search_partitions", Message: "partition handle must not be nil"}
		}
		h, err := peerHandle(part.eng, "cstx.search_partitions")
		if err != nil {
			return nil, err
		}
		handles[i] = h
	}

	return protoResult[cstxproto.MultiPartitionRagResult]("cstx.search_partitions", func(out, errBuf *C.CstxBuffer) C.CstxStatusCode {
		rc := C.cstx_search_partitions((**C.CstxHandle)(raw), C.size_t(n), byteSlice(payload), out, errBuf)
		runtime.KeepAlive(payload)
		runtime.KeepAlive(partitions)
		return rc
	})
}

// --- extensions ----------------------------------------------------------

func (e *nativeEngine) extensionRegister(_ context.Context, contract *cstxproto.ExtensionContract) error {
	payload, bp, err := marshalProto(contract)
	if err != nil {
		return err
	}
	defer releaseMarshalBuf(bp)
	return statusCall("extensions.register", func(errBuf *C.CstxBuffer) C.CstxStatusCode {
		rc := C.cstx_extension_register(e.handle, byteSlice(payload), errBuf)
		runtime.KeepAlive(payload)
		return rc
	})
}

func (e *nativeEngine) extensionExportContract(_ context.Context) (*cstxproto.ExtensionContract, error) {
	return protoResult[cstxproto.ExtensionContract]("extensions.export_contract", func(out, errBuf *C.CstxBuffer) C.CstxStatusCode {
		return C.cstx_extension_export_contract(e.handle, out, errBuf)
	})
}

func (e *nativeEngine) extensionEnable(_ context.Context, name string) error {
	return statusCall("extensions.enable", func(errBuf *C.CstxBuffer) C.CstxStatusCode {
		rc := C.cstx_extension_enable(e.handle, stringSlice(name), errBuf)
		runtime.KeepAlive(name)
		return rc
	})
}

func (e *nativeEngine) extensionList(_ context.Context) (*cstxproto.ExtensionCatalog, error) {
	return protoResult[cstxproto.ExtensionCatalog]("extensions.list", func(out, errBuf *C.CstxBuffer) C.CstxStatusCode {
		return C.cstx_extension_list(e.handle, out, errBuf)
	})
}

func (e *nativeEngine) extensionSchemas(_ context.Context) (*cstxproto.NodeTypeCatalog, error) {
	return protoResult[cstxproto.NodeTypeCatalog]("extensions.schemas", func(out, errBuf *C.CstxBuffer) C.CstxStatusCode {
		return C.cstx_extension_schemas(e.handle, out, errBuf)
	})
}

func (e *nativeEngine) extensionAnchorConcepts(_ context.Context) (*cstxproto.AnchorConceptCatalog, error) {
	return protoResult[cstxproto.AnchorConceptCatalog]("extensions.anchor_concepts", func(out, errBuf *C.CstxBuffer) C.CstxStatusCode {
		return C.cstx_extension_anchor_concepts(e.handle, out, errBuf)
	})
}

// --- graph ---------------------------------------------------------------

func (e *nativeEngine) graphParse(_ context.Context, payload *cstxproto.ParserPayload) (*cstxproto.Graph, uint64, error) {
	if payload == nil {
		return nil, 0, &Error{Code: CodeInvalidArgument, Operation: "graph.parse", Message: "payload must not be nil"}
	}
	encoded, bp, err := marshalProto(payload)
	if err != nil {
		return nil, 0, err
	}
	defer releaseMarshalBuf(bp)
	// Not protoResult: this is the only native call with a second out parameter.
	var records C.uint64_t
	var out, errBuf C.CstxBuffer
	rc := C.cstx_graph_parse(e.handle, byteSlice(encoded), &records, &out, &errBuf)
	runtime.KeepAlive(encoded)
	if err := statusError(rc, "graph.parse", &errBuf); err != nil {
		freeBuffer(&out)
		return nil, 0, err
	}
	defer freeBuffer(&out)
	graph := &cstxproto.Graph{}
	if err := unmarshalProto(bufferBytes(&out), graph); err != nil {
		return nil, 0, fmt.Errorf("cstx: decode graph protobuf for graph.parse: %w", err)
	}
	return graph, uint64(records), nil
}

func (e *nativeEngine) graphIngestNative(_ context.Context, artifact string, data []byte, annotations *structpb.Struct) (*cstxproto.GraphIngestResult, error) {
	var annBytes []byte
	if annotations != nil {
		var bp *[]byte
		var err error
		annBytes, bp, err = marshalProto(annotations)
		if err != nil {
			return nil, err
		}
		defer releaseMarshalBuf(bp)
	}
	return protoResult[cstxproto.GraphIngestResult]("graph.ingest_native", func(out, errBuf *C.CstxBuffer) C.CstxStatusCode {
		rc := C.cstx_graph_ingest_native(e.handle, stringSlice(artifact), byteSlice(data), byteSlice(annBytes), out, errBuf)
		runtime.KeepAlive(artifact)
		runtime.KeepAlive(data)
		runtime.KeepAlive(annBytes)
		return rc
	})
}

func (e *nativeEngine) graphLink(_ context.Context, nodeIDs []string, dataSource string) (*cstxproto.GraphLinkResult, error) {
	selection, bp, err := marshalProto(&cstxproto.GraphSelection{NodeIds: nodeIDs})
	if err != nil {
		return nil, err
	}
	defer releaseMarshalBuf(bp)
	return protoResult[cstxproto.GraphLinkResult]("graph.link", func(out, errBuf *C.CstxBuffer) C.CstxStatusCode {
		rc := C.cstx_graph_link(e.handle, byteSlice(selection), stringSlice(dataSource), out, errBuf)
		runtime.KeepAlive(selection)
		runtime.KeepAlive(dataSource)
		return rc
	})
}

// graphWrite serializes one Graph aggregate and reports how many elements the
// native side actually changed. The three batch writes differ only in which C
// symbol they reach.
func (e *nativeEngine) graphWrite(_ context.Context, graph *cstxproto.Graph, mode cstxproto.WriteMode) (uint64, error) {
	payload, bp, err := marshalProto(graph)
	if err != nil {
		return 0, err
	}
	defer releaseMarshalBuf(bp)
	return countResult("graph.write", func(out *C.uint64_t, errBuf *C.CstxBuffer) C.CstxStatusCode {
		rc := C.cstx_graph_write(e.handle, byteSlice(payload), C.int32_t(mode), out, errBuf)
		runtime.KeepAlive(payload)
		return rc
	})
}

func (e *nativeEngine) graphWritePartial(_ context.Context, graph *cstxproto.Graph, mode cstxproto.WriteMode) (*cstxproto.GraphWriteReport, error) {
	payload, bp, err := marshalProto(graph)
	if err != nil {
		return nil, err
	}
	defer releaseMarshalBuf(bp)
	return protoResult[cstxproto.GraphWriteReport]("graph.write_partial", func(out, errBuf *C.CstxBuffer) C.CstxStatusCode {
		rc := C.cstx_graph_write_partial(e.handle, byteSlice(payload), C.int32_t(mode), out, errBuf)
		runtime.KeepAlive(payload)
		return rc
	})
}

func (e *nativeEngine) graphNode(_ context.Context, nodeID string) (*cstxproto.Node, error) {
	return protoResult[cstxproto.Node]("graph.node", func(out, errBuf *C.CstxBuffer) C.CstxStatusCode {
		rc := C.cstx_graph_node(e.handle, stringSlice(nodeID), out, errBuf)
		runtime.KeepAlive(nodeID)
		return rc
	})
}

func (e *nativeEngine) graphRelationship(_ context.Context, relationshipID string) (*cstxproto.Relationship, error) {
	return protoResult[cstxproto.Relationship]("graph.relationship", func(out, errBuf *C.CstxBuffer) C.CstxStatusCode {
		rc := C.cstx_graph_relationship(e.handle, stringSlice(relationshipID), out, errBuf)
		runtime.KeepAlive(relationshipID)
		return rc
	})
}

func (e *nativeEngine) graphFindNode(_ context.Context, identifier string) (*cstxproto.Node, error) {
	return protoResult[cstxproto.Node]("graph.find_node", func(out, errBuf *C.CstxBuffer) C.CstxStatusCode {
		rc := C.cstx_graph_find_node(e.handle, stringSlice(identifier), out, errBuf)
		runtime.KeepAlive(identifier)
		return rc
	})
}

func (e *nativeEngine) graphDegree(_ context.Context, nodeID string, direction cstxproto.Direction) (uint64, error) {
	return countResult("graph.degree", func(out *C.uint64_t, errBuf *C.CstxBuffer) C.CstxStatusCode {
		rc := C.cstx_graph_degree(e.handle, stringSlice(nodeID), C.int32_t(direction), out, errBuf)
		runtime.KeepAlive(nodeID)
		return rc
	})
}

func (e *nativeEngine) graphUpdateNodeFlags(_ context.Context, change *cstxproto.NodeFlagChange) (uint64, error) {
	payload, bp, err := marshalProto(change)
	if err != nil {
		return 0, err
	}
	defer releaseMarshalBuf(bp)
	return countResult("graph.update_node_flags", func(out *C.uint64_t, errBuf *C.CstxBuffer) C.CstxStatusCode {
		rc := C.cstx_graph_update_node_flags(e.handle, byteSlice(payload), out, errBuf)
		runtime.KeepAlive(payload)
		return rc
	})
}

func (e *nativeEngine) graphPatchNodeAnnotations(_ context.Context, update *cstxproto.NodeAnnotationUpdate) (uint64, error) {
	payload, bp, err := marshalProto(update)
	if err != nil {
		return 0, err
	}
	defer releaseMarshalBuf(bp)
	return countResult("graph.patch_node_annotations", func(out *C.uint64_t, errBuf *C.CstxBuffer) C.CstxStatusCode {
		rc := C.cstx_graph_patch_node_annotations(e.handle, byteSlice(payload), out, errBuf)
		runtime.KeepAlive(payload)
		return rc
	})
}

func (e *nativeEngine) graphFindAnchors(_ context.Context, conceptName string) (*cstxproto.GraphAnchorCatalog, error) {
	return protoResult[cstxproto.GraphAnchorCatalog]("graph.find_anchors", func(out, errBuf *C.CstxBuffer) C.CstxStatusCode {
		rc := C.cstx_graph_find_anchors(e.handle, stringSlice(conceptName), out, errBuf)
		runtime.KeepAlive(conceptName)
		return rc
	})
}

func (e *nativeEngine) graphContains(_ context.Context, nodeID string) (bool, error) {
	return boolResult("graph.contains", func(out *C.uint8_t, errBuf *C.CstxBuffer) C.CstxStatusCode {
		rc := C.cstx_graph_contains(e.handle, stringSlice(nodeID), out, errBuf)
		runtime.KeepAlive(nodeID)
		return rc
	})
}

func (e *nativeEngine) graphNodeCount(_ context.Context) (uint64, error) {
	return countResult("graph.node_count", func(out *C.uint64_t, errBuf *C.CstxBuffer) C.CstxStatusCode {
		return C.cstx_graph_node_count(e.handle, out, errBuf)
	})
}

func (e *nativeEngine) graphRelationshipCount(_ context.Context) (uint64, error) {
	return countResult("graph.relationship_count", func(out *C.uint64_t, errBuf *C.CstxBuffer) C.CstxStatusCode {
		return C.cstx_graph_relationship_count(e.handle, out, errBuf)
	})
}

func (e *nativeEngine) graphStats(_ context.Context) (*cstxproto.GraphStats, error) {
	return protoResult[cstxproto.GraphStats]("graph.stats", func(out, errBuf *C.CstxBuffer) C.CstxStatusCode {
		return C.cstx_graph_stats(e.handle, 0, 0, out, errBuf)
	})
}

func (e *nativeEngine) graphNodes(_ context.Context, query *cstxproto.NodeQuery) (graphCursor, error) {
	payload, bp, err := marshalProto(query)
	if err != nil {
		return nil, err
	}
	defer releaseMarshalBuf(bp)
	var cursor *C.CstxGraphCursor
	err = statusCall("graph.nodes", func(errBuf *C.CstxBuffer) C.CstxStatusCode {
		rc := C.cstx_graph_nodes(e.handle, byteSlice(payload), &cursor, errBuf)
		runtime.KeepAlive(payload)
		return rc
	})
	if err != nil {
		return nil, err
	}
	return newNativeGraphCursor(cursor), nil
}

func (e *nativeEngine) graphRelationships(_ context.Context, query *cstxproto.RelationshipQuery) (graphCursor, error) {
	payload, bp, err := marshalProto(query)
	if err != nil {
		return nil, err
	}
	defer releaseMarshalBuf(bp)
	var cursor *C.CstxGraphCursor
	err = statusCall("graph.relationships", func(errBuf *C.CstxBuffer) C.CstxStatusCode {
		rc := C.cstx_graph_relationships(e.handle, byteSlice(payload), &cursor, errBuf)
		runtime.KeepAlive(payload)
		return rc
	})
	if err != nil {
		return nil, err
	}
	return newNativeGraphCursor(cursor), nil
}

func (e *nativeEngine) graphNeighbors(_ context.Context, query *cstxproto.NeighborQuery) (graphCursor, error) {
	payload, bp, err := marshalProto(query)
	if err != nil {
		return nil, err
	}
	defer releaseMarshalBuf(bp)
	var cursor *C.CstxGraphCursor
	err = statusCall("graph.neighbors", func(errBuf *C.CstxBuffer) C.CstxStatusCode {
		rc := C.cstx_graph_neighbors(e.handle, byteSlice(payload), &cursor, errBuf)
		runtime.KeepAlive(payload)
		return rc
	})
	if err != nil {
		return nil, err
	}
	return newNativeGraphCursor(cursor), nil
}

func (e *nativeEngine) graphQuery(_ context.Context, query *cstxproto.GraphQuery) (graphCursor, error) {
	payload, bp, err := marshalProto(query)
	if err != nil {
		return nil, err
	}
	defer releaseMarshalBuf(bp)
	var cursor *C.CstxGraphCursor
	err = statusCall("graph.query", func(errBuf *C.CstxBuffer) C.CstxStatusCode {
		rc := C.cstx_graph_query(e.handle, byteSlice(payload), &cursor, errBuf)
		runtime.KeepAlive(payload)
		return rc
	})
	if err != nil {
		return nil, err
	}
	return newNativeGraphCursor(cursor), nil
}

func (e *nativeEngine) graphAnalyze(_ context.Context, algorithm *cstxproto.Algorithm, selection *string) (uint8, bool, graphCursor, error) {
	payload, bp, err := marshalProto(algorithm)
	if err != nil {
		return 0, false, nil, err
	}
	defer releaseMarshalBuf(bp)
	var kind C.uint8_t
	var boolean C.uint8_t
	var cursor *C.CstxGraphCursor
	var selectionSlice C.CstxSlice
	if selection != nil {
		selectionSlice = stringSlice(*selection)
	}
	err = statusCall("graph.analyze", func(errBuf *C.CstxBuffer) C.CstxStatusCode {
		rc := C.cstx_graph_analyze(
			e.handle,
			byteSlice(payload),
			selectionSlice,
			&kind,
			&boolean,
			&cursor,
			errBuf,
		)
		runtime.KeepAlive(payload)
		runtime.KeepAlive(selection)
		return rc
	})
	if err != nil {
		return 0, false, nil, err
	}
	if cursor == nil {
		return uint8(kind), boolean != 0, nil, nil
	}
	return uint8(kind), boolean != 0, newNativeGraphCursor(cursor), nil
}

// --- repository ----------------------------------------------------------

func (e *nativeEngine) repoResolve(_ context.Context, revision string) (string, error) {
	return textResult("repo.resolve", func(out, errBuf *C.CstxBuffer) C.CstxStatusCode {
		rc := C.cstx_repo_resolve(e.handle, stringSlice(revision), out, errBuf)
		runtime.KeepAlive(revision)
		return rc
	})
}

func (e *nativeEngine) repoCheckout(_ context.Context, revision string, force bool) (*cstxproto.Commit, error) {
	var nativeForce C.uint8_t
	if force {
		nativeForce = 1
	}
	return protoResult[cstxproto.Commit]("repo.checkout", func(out, errBuf *C.CstxBuffer) C.CstxStatusCode {
		rc := C.cstx_repo_checkout(e.handle, stringSlice(revision), nativeForce, out, errBuf)
		runtime.KeepAlive(revision)
		return rc
	})
}

func (e *nativeEngine) repoCommit(
	_ context.Context,
	message string,
	refName string,
	expectedHead *string,
	metadata *structpb.Struct,
) (*cstxproto.Commit, error) {
	if metadata == nil {
		metadata = &structpb.Struct{}
	}
	metadataBytes, bp, err := marshalProto(metadata)
	if err != nil {
		return nil, err
	}
	defer releaseMarshalBuf(bp)
	return protoResult[cstxproto.Commit]("repo.commit", func(out, errBuf *C.CstxBuffer) C.CstxStatusCode {
		var expected C.CstxSlice
		if expectedHead != nil {
			expected = stringSlice(*expectedHead)
		}
		rc := C.cstx_repo_commit(e.handle, stringSlice(message), stringSlice(refName), expected, byteSlice(metadataBytes), out, errBuf)
		runtime.KeepAlive(refName)
		runtime.KeepAlive(message)
		runtime.KeepAlive(expectedHead)
		runtime.KeepAlive(metadataBytes)
		return rc
	})
}

func (e *nativeEngine) repoPrepare(
	_ context.Context,
	message string,
	refName string,
	expectedHead *string,
	metadata *structpb.Struct,
	timestamp *int64,
) (*cstxproto.PublicationPlan, error) {
	if metadata == nil {
		metadata = &structpb.Struct{}
	}
	metadataBytes, bp, err := marshalProto(metadata)
	if err != nil {
		return nil, err
	}
	defer releaseMarshalBuf(bp)
	var nativeTimestamp C.int64_t
	var hasTimestamp C.uint8_t
	if timestamp != nil {
		nativeTimestamp = C.int64_t(*timestamp)
		hasTimestamp = 1
	}
	return protoResult[cstxproto.PublicationPlan]("repo.prepare", func(out, errBuf *C.CstxBuffer) C.CstxStatusCode {
		var expected C.CstxSlice
		if expectedHead != nil {
			expected = stringSlice(*expectedHead)
		}
		rc := C.cstx_repo_prepare(e.handle, stringSlice(message), stringSlice(refName), expected, byteSlice(metadataBytes), nativeTimestamp, hasTimestamp, out, errBuf)
		runtime.KeepAlive(message)
		runtime.KeepAlive(refName)
		runtime.KeepAlive(expectedHead)
		runtime.KeepAlive(metadataBytes)
		return rc
	})
}

func (e *nativeEngine) repoAccept(_ context.Context, commit string) error {
	return statusCall("repo.accept", func(errBuf *C.CstxBuffer) C.CstxStatusCode {
		rc := C.cstx_repo_accept(e.handle, stringSlice(commit), errBuf)
		runtime.KeepAlive(commit)
		return rc
	})
}

func (e *nativeEngine) repoDiscard(_ context.Context) error {
	return statusCall("repo.discard", func(errBuf *C.CstxBuffer) C.CstxStatusCode {
		return C.cstx_repo_discard(e.handle, errBuf)
	})
}

func (e *nativeEngine) repoSynchronize(_ context.Context, state *cstxproto.RepositoryState) error {
	if state == nil {
		state = &cstxproto.RepositoryState{}
	}
	data, bp, err := marshalProto(state)
	if err != nil {
		return err
	}
	defer releaseMarshalBuf(bp)
	return statusCall("repo.synchronize", func(errBuf *C.CstxBuffer) C.CstxStatusCode {
		rc := C.cstx_repo_synchronize(e.handle, byteSlice(data), errBuf)
		runtime.KeepAlive(data)
		return rc
	})
}

func (e *nativeEngine) repoContains(_ context.Context, object string) (bool, error) {
	return boolResult("repo.contains", func(out *C.uint8_t, errBuf *C.CstxBuffer) C.CstxStatusCode {
		rc := C.cstx_repo_contains(e.handle, stringSlice(object), out, errBuf)
		runtime.KeepAlive(object)
		return rc
	})
}

func (e *nativeEngine) repoMissing(_ context.Context, plan *cstxproto.RepositoryObjectPlan) (*cstxproto.ObjectSelection, error) {
	if plan == nil {
		return nil, &Error{Code: CodeInvalidArgument, Operation: "repo.missing", Message: "repository object plan must not be nil"}
	}
	payload, bp, err := marshalProto(plan)
	if err != nil {
		return nil, err
	}
	defer releaseMarshalBuf(bp)
	return protoResult[cstxproto.ObjectSelection]("repo.missing", func(out, errBuf *C.CstxBuffer) C.CstxStatusCode {
		rc := C.cstx_repo_missing(e.handle, byteSlice(payload), out, errBuf)
		runtime.KeepAlive(payload)
		return rc
	})
}

func (e *nativeEngine) repoReleaseTransientObjects(_ context.Context) error {
	return statusCall("repo.release_transient_objects", func(errBuf *C.CstxBuffer) C.CstxStatusCode {
		return C.cstx_repo_release_transient_objects(e.handle, errBuf)
	})
}

func (e *nativeEngine) repoDiff(_ context.Context, baseRef, headRef string, limit *uint64, detailValue cstxproto.DiffDetail) (*cstxproto.GraphDiff, error) {
	var nativeLimit C.size_t
	var hasLimit C.uint8_t
	if limit != nil {
		nativeLimit = C.size_t(*limit)
		hasLimit = 1
	}
	return protoResult[cstxproto.GraphDiff]("repo.diff", func(out, errBuf *C.CstxBuffer) C.CstxStatusCode {
		rc := C.cstx_repo_diff(e.handle, stringSlice(baseRef), stringSlice(headRef), nativeLimit, hasLimit, C.int32_t(detailValue), out, errBuf)
		runtime.KeepAlive(baseRef)
		runtime.KeepAlive(headRef)
		return rc
	})
}

func (e *nativeEngine) repoHead(_ context.Context, refName string) (*string, error) {
	value, err := textResult("repo.head", func(out, errBuf *C.CstxBuffer) C.CstxStatusCode {
		rc := C.cstx_repo_head(e.handle, stringSlice(refName), out, errBuf)
		runtime.KeepAlive(refName)
		return rc
	})
	if err != nil {
		return nil, err
	}
	if value == "" {
		return nil, nil
	}
	return &value, nil
}

func (e *nativeEngine) repoLog(_ context.Context, revision string, limit int) (*cstxproto.CommitLog, error) {
	return protoResult[cstxproto.CommitLog]("repo.log", func(out, errBuf *C.CstxBuffer) C.CstxStatusCode {
		rc := C.cstx_repo_log(e.handle, stringSlice(revision), C.size_t(limit), out, errBuf)
		runtime.KeepAlive(revision)
		return rc
	})
}

func (e *nativeEngine) repoHistory(
	_ context.Context,
	entityID string,
	revision string,
	limit *int,
) (*cstxproto.EntityHistory, error) {
	var nativeLimit C.size_t
	var hasLimit C.uint8_t
	if limit != nil {
		nativeLimit = C.size_t(*limit)
		hasLimit = 1
	}
	return protoResult[cstxproto.EntityHistory]("repo.history", func(out, errBuf *C.CstxBuffer) C.CstxStatusCode {
		rc := C.cstx_repo_history(e.handle, stringSlice(entityID), stringSlice(revision), nativeLimit, hasLimit, out, errBuf)
		runtime.KeepAlive(entityID)
		runtime.KeepAlive(revision)
		return rc
	})
}

func (e *nativeEngine) repoEntities(
	_ context.Context,
	revision string,
	entityIDs []string,
) (*cstxproto.Graph, error) {
	// Node and relationship ids are one set to the engine, which tells them
	// apart by the `relationship:` prefix.
	selection, bp, err := marshalProto(&cstxproto.GraphSelection{NodeIds: entityIDs})
	if err != nil {
		return nil, err
	}
	defer releaseMarshalBuf(bp)
	return protoResult[cstxproto.Graph]("repo.entities", func(out, errBuf *C.CstxBuffer) C.CstxStatusCode {
		rc := C.cstx_repo_entities(e.handle, stringSlice(revision), byteSlice(selection), out, errBuf)
		runtime.KeepAlive(revision)
		runtime.KeepAlive(selection)
		return rc
	})
}

func (e *nativeEngine) repoBranch(_ context.Context, name, startPoint string) (string, error) {
	return textResult("repo.branch", func(out, errBuf *C.CstxBuffer) C.CstxStatusCode {
		rc := C.cstx_repo_branch(e.handle, stringSlice(name), stringSlice(startPoint), out, errBuf)
		runtime.KeepAlive(name)
		runtime.KeepAlive(startPoint)
		return rc
	})
}

func (e *nativeEngine) repoMerge(
	_ context.Context,
	source string,
	target string,
	expectedHead *string,
	message *string,
) (*cstxproto.Commit, error) {
	return protoResult[cstxproto.Commit]("repo.merge", func(out, errBuf *C.CstxBuffer) C.CstxStatusCode {
		var expected, commitMessage C.CstxSlice
		if expectedHead != nil {
			expected = stringSlice(*expectedHead)
		}
		if message != nil {
			commitMessage = stringSlice(*message)
		}
		rc := C.cstx_repo_merge(e.handle, stringSlice(source), stringSlice(target), expected, commitMessage, out, errBuf)
		runtime.KeepAlive(source)
		runtime.KeepAlive(target)
		runtime.KeepAlive(expectedHead)
		runtime.KeepAlive(message)
		return rc
	})
}

func (e *nativeEngine) repoStat(
	_ context.Context,
	revision string,
	excludeMask uint64,
	includeMask uint64,
) (*cstxproto.GraphStats, error) {
	return protoResult[cstxproto.GraphStats]("repo.stat", func(out, errBuf *C.CstxBuffer) C.CstxStatusCode {
		rc := C.cstx_repo_stat(e.handle, stringSlice(revision), C.uint64_t(excludeMask), C.uint64_t(includeMask), out, errBuf)
		runtime.KeepAlive(revision)
		return rc
	})
}

func (e *nativeEngine) repoDelta(
	_ context.Context,
	revision string,
	startTimestamp *int64,
	endTimestamp *int64,
) (*cstxproto.GraphChangeSummary, error) {
	var start, end C.int64_t
	var hasStart, hasEnd C.uint8_t
	if startTimestamp != nil {
		start = C.int64_t(*startTimestamp)
		hasStart = 1
	}
	if endTimestamp != nil {
		end = C.int64_t(*endTimestamp)
		hasEnd = 1
	}
	return protoResult[cstxproto.GraphChangeSummary]("repo.delta", func(out, errBuf *C.CstxBuffer) C.CstxStatusCode {
		rc := C.cstx_repo_delta(e.handle, stringSlice(revision), start, hasStart, end, hasEnd, out, errBuf)
		runtime.KeepAlive(revision)
		return rc
	})
}

// --- unified graph cursor ------------------------------------------------
type nativeGraphCursor struct{ cursor *C.CstxGraphCursor }

func newNativeGraphCursor(cursor *C.CstxGraphCursor) *nativeGraphCursor {
	result := &nativeGraphCursor{cursor: cursor}
	runtime.SetFinalizer(result, (*nativeGraphCursor).close)
	return result
}

func (c *nativeGraphCursor) page(_ context.Context, limit, page int) (*cstxproto.GraphResultPage, error) {
	if c.cursor == nil {
		return nil, &Error{Code: CodeInvalidArgument, Operation: "cursor.page", Message: "cursor is closed"}
	}
	return protoResult[cstxproto.GraphResultPage]("cursor.page", func(out, errBuf *C.CstxBuffer) C.CstxStatusCode {
		return C.cstx_graph_cursor_page(c.cursor, C.size_t(limit), C.size_t(page), out, errBuf)
	})
}

func (c *nativeGraphCursor) close() {
	if c.cursor != nil {
		C.cstx_graph_cursor_free(c.cursor)
		c.cursor = nil
		runtime.SetFinalizer(c, nil)
	}
}
