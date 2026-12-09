package cstx

import (
	"context"
	"sync/atomic"

	"github.com/chainreactors/libcstx/go/proto/cstxproto"
)

// ExtensionBuilder constructs one canonical protobuf extension contract. It
// is a convenience for code-defined extensions, not a second wire format.
type ExtensionBuilder struct {
	contract *cstxproto.ExtensionContract
	name     string
}

// NewExtensionBuilder creates a builder for one extension's protobuf contract.
func NewExtensionBuilder(name, version string) *ExtensionBuilder {
	contract := &cstxproto.ExtensionContract{
		ContractVersion: 1,
		Extensions:      map[string]*cstxproto.ExtensionDefinition{},
	}
	contract.Extensions[name] = &cstxproto.ExtensionDefinition{
		Name:    name,
		Version: version,
		Parsers: map[string]*cstxproto.ParserType{},
	}
	return &ExtensionBuilder{contract: contract, name: name}
}

func (b *ExtensionBuilder) definition() *cstxproto.ExtensionDefinition {
	return b.contract.Extensions[b.name]
}

// Schema sets this extension's runtime schema document.
//
// One JSON document declares every node and relation type the extension
// contributes — the same artifact `make codegen` produces for the built-in
// extension. Nothing else is needed to make the types usable.
func (b *ExtensionBuilder) Schema(document string) *ExtensionBuilder {
	b.definition().Schema = document
	return b
}

// Parser adds one generated parser declaration.
func (b *ExtensionBuilder) Parser(name string, parserType *cstxproto.ParserType) *ExtensionBuilder {
	b.definition().Parsers[name] = parserType
	return b
}

// Rule adds one declarative native linker rule.
func (b *ExtensionBuilder) Rule(rule *cstxproto.JoinRule) *ExtensionBuilder {
	b.definition().Rules = append(b.definition().Rules, rule)
	return b
}

// Build returns the canonical generated protobuf message.
func (b *ExtensionBuilder) Build() *cstxproto.ExtensionContract { return b.contract }

// Extensions is the unified extension lifecycle and schema namespace.
type Extensions struct {
	eng        engine
	generation atomic.Uint64
}

// Generation returns a monotonically increasing counter bumped whenever an
// extension is registered or enabled on this runtime. Callers that cache
// exported extension metadata per runtime can compare this counter in O(1)
// without crossing the FFI boundary.
func (e *Extensions) Generation() uint64 {
	return e.generation.Load()
}

// Register atomically registers one canonical protobuf extension contract.
func (e *Extensions) Register(ctx context.Context, contract *cstxproto.ExtensionContract) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	if contract == nil {
		return &Error{Code: CodeInvalidArgument, Operation: "extensions.register", Message: "contract must not be nil"}
	}
	if err := e.eng.extensionRegister(ctx, contract); err != nil {
		return err
	}
	e.generation.Add(1)
	return nil
}

// ExportContract returns the canonical registered extension contract.
// Consumers should derive any metadata view from this generated protobuf
// instead of maintaining a second schema registry.
func (e *Extensions) ExportContract(ctx context.Context) (*cstxproto.ExtensionContract, error) {
	if err := contextError(ctx); err != nil {
		return nil, err
	}
	return e.eng.extensionExportContract(ctx)
}

// Enable explicitly enables one linked native Rust extension.
func (e *Extensions) Enable(ctx context.Context, name string) error {
	if err := contextError(ctx); err != nil {
		return err
	}
	if err := e.eng.extensionEnable(ctx, name); err != nil {
		return err
	}
	e.generation.Add(1)
	return nil
}

// List returns linked and registered extension metadata.
func (e *Extensions) List(ctx context.Context) (*cstxproto.ExtensionCatalog, error) {
	if err := contextError(ctx); err != nil {
		return nil, err
	}
	return e.eng.extensionList(ctx)
}

// Schemas returns retained schemas in deterministic order.
func (e *Extensions) Schemas(ctx context.Context) (*cstxproto.NodeTypeCatalog, error) {
	if err := contextError(ctx); err != nil {
		return nil, err
	}
	return e.eng.extensionSchemas(ctx)
}

// AnchorConcepts lists native concepts and their member node types.
func (e *Extensions) AnchorConcepts(ctx context.Context) (*cstxproto.AnchorConceptCatalog, error) {
	if err := contextError(ctx); err != nil {
		return nil, err
	}
	return e.eng.extensionAnchorConcepts(ctx)
}
