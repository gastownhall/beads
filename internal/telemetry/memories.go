package telemetry

import (
	"context"
	"fmt"

	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/memoryops"
)

// Memories returns the inner store's persistent-memory surface wrapped in this
// layer's instrumentation. It recurses instead of delegating: a blind
// delegation would return the inner surface unspanned and untimed.
func (s *InstrumentedStorage) Memories() (memoryops.Memories, error) {
	inner, err := s.Unwrap().Memories()
	if err != nil {
		return nil, err
	}
	return s.WrapMemories(inner), nil
}

// ImportMemory spans and times an import's memory write and forwards it to the
// store beneath. An import finds the operation by storage.FindMemoryImporter,
// which stops at the outermost layer that carries it: without this method the
// walk would pass this layer by and leave the write unspanned and untimed,
// where `bd remember` and the config write an import made before both have a
// span. Over a store without the operation it reports ErrUnsupported and opens
// no span; FindMemoryImporter never hands this layer out there.
func (s *InstrumentedStorage) ImportMemory(ctx context.Context, key, content, actor string) (written bool, err error) {
	importer, ok := storage.FindMemoryImporter(s.inner)
	if !ok {
		return false, &storage.ErrUnsupported{Op: "ImportMemory", Backend: fmt.Sprintf("%T", storage.UnwrapStore(s.inner))}
	}
	ctx, span, started := s.op(ctx, "ImportMemory")
	written, err = importer.ImportMemory(ctx, key, content, actor)
	s.done(ctx, span, started, err)
	return written, err
}

var _ storage.MemoryImporter = (*InstrumentedStorage)(nil)

// WrapMemories instruments guarded persistent-memory access with this storage
// layer's existing telemetry meter and tracer.
func (s *InstrumentedStorage) WrapMemories(inner memoryops.Memories) memoryops.Memories {
	return &instrumentedMemories{storage: s, inner: inner}
}

type instrumentedMemories struct {
	storage *InstrumentedStorage
	inner   memoryops.Memories
}

func (m *instrumentedMemories) Remember(ctx context.Context, request memoryops.RememberRequest) (result memoryops.RememberResult, err error) {
	ctx, span, started := m.storage.op(ctx, "Memories.Remember")
	result, err = m.inner.Remember(ctx, request)
	m.storage.done(ctx, span, started, err)
	return result, err
}

func (m *instrumentedMemories) Recall(ctx context.Context, request memoryops.RecallRequest) (result memoryops.RecallResult, err error) {
	ctx, span, started := m.storage.op(ctx, "Memories.Recall")
	result, err = m.inner.Recall(ctx, request)
	m.storage.done(ctx, span, started, err)
	return result, err
}

func (m *instrumentedMemories) Forget(ctx context.Context, request memoryops.ForgetRequest) (result memoryops.ForgetResult, err error) {
	ctx, span, started := m.storage.op(ctx, "Memories.Forget")
	result, err = m.inner.Forget(ctx, request)
	m.storage.done(ctx, span, started, err)
	return result, err
}

func (m *instrumentedMemories) List(ctx context.Context, request memoryops.ListRequest) (result memoryops.ListResult, err error) {
	ctx, span, started := m.storage.op(ctx, "Memories.List")
	result, err = m.inner.List(ctx, request)
	m.storage.done(ctx, span, started, err)
	return result, err
}
