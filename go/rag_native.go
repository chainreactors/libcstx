package cstx

// RAG crosses the ABI as two retained native objects rather than as plain
// calls: an index session holding a projection and a suspended retrieval.
// Each owns a C pointer, so each gets the same explicit-close-plus-finalizer
// treatment as a graph cursor.

/*
#include "cstx_ffi.h"
*/
import "C"

import (
	"context"
	"runtime"

	"github.com/chainreactors/libcstx/go/proto/cstxproto"
)

func (e *nativeEngine) ragIndex(_ context.Context, plan *cstxproto.RagIndexPlan) (ragIndexSession, error) {
	payload, bp, err := marshalProto(plan)
	if err != nil {
		return nil, err
	}
	defer releaseMarshalBuf(bp)
	var session *C.CstxRagIndexSession
	err = statusCall("graph.rag.index", func(errBuf *C.CstxBuffer) C.CstxStatusCode {
		rc := C.cstx_rag_index(e.handle, byteSlice(payload), &session, errBuf)
		runtime.KeepAlive(payload)
		return rc
	})
	if err != nil {
		return nil, err
	}
	return newNativeRagIndexSession(session), nil
}

func (e *nativeEngine) ragRetrieve(_ context.Context, query *cstxproto.RagQuery) (ragRetrieval, error) {
	payload, bp, err := marshalProto(query)
	if err != nil {
		return nil, err
	}
	defer releaseMarshalBuf(bp)
	var retrieval *C.CstxRagRetrieval
	err = statusCall("graph.rag.retrieve", func(errBuf *C.CstxBuffer) C.CstxStatusCode {
		rc := C.cstx_rag_retrieve(e.handle, byteSlice(payload), &retrieval, errBuf)
		runtime.KeepAlive(payload)
		return rc
	})
	if err != nil {
		return nil, err
	}
	return newNativeRagRetrieval(retrieval), nil
}

func (e *nativeEngine) ragLexicalStats(_ context.Context, query *cstxproto.RagQuery) (*cstxproto.CorpusStats, error) {
	payload, bp, err := marshalProto(query)
	if err != nil {
		return nil, err
	}
	defer releaseMarshalBuf(bp)
	return protoResult[cstxproto.CorpusStats]("graph.rag.lexical_stats", func(out, errBuf *C.CstxBuffer) C.CstxStatusCode {
		rc := C.cstx_rag_lexical_stats(e.handle, byteSlice(payload), out, errBuf)
		runtime.KeepAlive(payload)
		return rc
	})
}

// --- index session -------------------------------------------------------

type nativeRagIndexSession struct{ session *C.CstxRagIndexSession }

func newNativeRagIndexSession(session *C.CstxRagIndexSession) *nativeRagIndexSession {
	result := &nativeRagIndexSession{session: session}
	runtime.SetFinalizer(result, (*nativeRagIndexSession).close)
	return result
}

func (s *nativeRagIndexSession) closedError(operation string) error {
	return &Error{Code: CodeNotInitialized, Operation: operation, Message: "index session is closed"}
}

func (s *nativeRagIndexSession) metadata(_ context.Context) (*cstxproto.RagIndexResult, error) {
	if s.session == nil {
		return nil, s.closedError("graph.rag.index.metadata")
	}
	return protoResult[cstxproto.RagIndexResult]("graph.rag.index.metadata", func(out, errBuf *C.CstxBuffer) C.CstxStatusCode {
		return C.cstx_rag_index_session_metadata(s.session, out, errBuf)
	})
}

func (s *nativeRagIndexSession) pending(_ context.Context, offset, limit int) (*cstxproto.RagRecordPage, error) {
	if s.session == nil {
		return nil, s.closedError("graph.rag.index.pending")
	}
	return protoResult[cstxproto.RagRecordPage]("graph.rag.index.pending", func(out, errBuf *C.CstxBuffer) C.CstxStatusCode {
		return C.cstx_rag_index_session_pending(s.session, C.size_t(offset), C.size_t(limit), out, errBuf)
	})
}

func (s *nativeRagIndexSession) deletes(_ context.Context) ([]string, error) {
	if s.session == nil {
		return nil, s.closedError("graph.rag.index.deletes")
	}
	var selection cstxproto.ObjectSelection
	if err := unmarshalBufferResult("graph.rag.index.deletes", &selection, func(out, errBuf *C.CstxBuffer) C.CstxStatusCode {
		return C.cstx_rag_index_session_deletes(s.session, out, errBuf)
	}); err != nil {
		return nil, err
	}
	return selection.GetObjectIds(), nil
}

func (s *nativeRagIndexSession) close() {
	if s.session != nil {
		C.cstx_rag_index_session_close(s.session)
		C.cstx_rag_index_session_free(s.session)
		s.session = nil
		runtime.SetFinalizer(s, nil)
	}
}

// --- retrieval -----------------------------------------------------------

type nativeRagRetrieval struct{ retrieval *C.CstxRagRetrieval }

func newNativeRagRetrieval(retrieval *C.CstxRagRetrieval) *nativeRagRetrieval {
	result := &nativeRagRetrieval{retrieval: retrieval}
	runtime.SetFinalizer(result, (*nativeRagRetrieval).close)
	return result
}

func (r *nativeRagRetrieval) requests(_ context.Context) (*cstxproto.RecallPlan, error) {
	if r.retrieval == nil {
		return nil, &Error{Code: CodeNotInitialized, Operation: "graph.rag.retrieve.requests", Message: "retrieval is closed"}
	}
	return protoResult[cstxproto.RecallPlan]("graph.rag.retrieve.requests", func(out, errBuf *C.CstxBuffer) C.CstxStatusCode {
		return C.cstx_rag_retrieval_requests(r.retrieval, out, errBuf)
	})
}

func (r *nativeRagRetrieval) complete(_ context.Context, results *cstxproto.RecallResults) (*cstxproto.RagResult, error) {
	if r.retrieval == nil {
		return nil, &Error{Code: CodeNotInitialized, Operation: "graph.rag.complete", Message: "retrieval is closed"}
	}
	payload, bp, err := marshalProto(results)
	if err != nil {
		return nil, err
	}
	defer releaseMarshalBuf(bp)
	return protoResult[cstxproto.RagResult]("graph.rag.complete", func(out, errBuf *C.CstxBuffer) C.CstxStatusCode {
		rc := C.cstx_rag_retrieval_complete(r.retrieval, byteSlice(payload), out, errBuf)
		runtime.KeepAlive(payload)
		return rc
	})
}

func (r *nativeRagRetrieval) close() {
	if r.retrieval != nil {
		C.cstx_rag_retrieval_close(r.retrieval)
		C.cstx_rag_retrieval_free(r.retrieval)
		r.retrieval = nil
		runtime.SetFinalizer(r, nil)
	}
}
