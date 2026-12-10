package uow

import (
	"context"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/storage/domain"
)

// baseDeps stands for the base use case: it reads the stored column.
type baseDeps struct{ domain.DependencyUseCase }

func (*baseDeps) ReadsStoredBlockedColumn() {}

// overlayDeps is a decorator that exposes what it wraps.
type overlayDeps struct{ domain.DependencyUseCase }

func (o *overlayDeps) Unwrap() domain.DependencyUseCase { return o.DependencyUseCase }

func (*overlayDeps) IsBlockedBatch(context.Context, []string) (map[string]bool, error) {
	return map[string]bool{"x": true}, nil
}

// opaqueDeps is a decorator that does not.
type opaqueDeps struct{ domain.DependencyUseCase }

// TestStoredColumnDependencyUseCaseFailsClosed pins the peel behind
// BlockingRequest.IsBlockedColumn on the unit-of-work arm: the base is
// answered as is, unwrapping decorators are peeled down to it, and a layer
// that neither is the base nor exposes what it wraps is an error rather than
// a flag that might be its own spelled as the column.
func TestStoredColumnDependencyUseCaseFailsClosed(t *testing.T) {
	base := &baseDeps{}
	if got, err := StoredColumnDependencyUseCase(base); err != nil || got != domain.DependencyUseCase(base) {
		t.Errorf("base: %T, %v; want the base", got, err)
	}
	wrapped := &overlayDeps{&overlayDeps{base}}
	if got, err := StoredColumnDependencyUseCase(wrapped); err != nil || got != domain.DependencyUseCase(base) {
		t.Errorf("two unwrapping layers: %T, %v; want the base", got, err)
	}
	for name, d := range map[string]domain.DependencyUseCase{
		"opaque over the base":     &opaqueDeps{base},
		"unwrapper over an opaque": &overlayDeps{&opaqueDeps{base}},
		"unwrapper over no base":   &overlayDeps{&opaqueDeps{}},
	} {
		if got, err := StoredColumnDependencyUseCase(d); err == nil || !strings.Contains(err.Error(), "stored is_blocked column") {
			t.Errorf("%s: %T, %v; want a refusal", name, got, err)
		}
	}
}
