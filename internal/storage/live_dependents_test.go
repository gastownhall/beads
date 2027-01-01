package storage

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/steveyegge/beads/internal/types"
)

// liveDependentsStore offers the LiveDependentsReader capability and records
// the candidates it was asked about, so a test can tell whether the read
// reached it.
type liveDependentsStore struct {
	DoltStorage
	protected map[string]bool
	err       error
	asked     [][]string
}

func (s *liveDependentsStore) ReadLiveDependents(_ context.Context, candidates []*types.Issue) (map[string]bool, error) {
	ids := make([]string, len(candidates))
	for i, issue := range candidates {
		ids[i] = issue.ID
	}
	s.asked = append(s.asked, ids)
	return s.protected, s.err
}

// TestReadLiveDependentsFindsTheCapabilityBehindDecorators pins the read the
// retention doors outside the Sweeper role hold back live dependents with: it
// reaches the innermost store's LiveDependentsReader behind any decorators
// and returns what that store returns; a store without the capability at any
// layer is an error, never an empty set, because a door that deleted on that
// guess would orphan live work; a failed read is returned as it is; and no
// candidates ask nothing, on any store.
func TestReadLiveDependentsFindsTheCapabilityBehindDecorators(t *testing.T) {
	ctx := context.Background()
	candidates := []*types.Issue{{ID: "bd-parent"}, {ID: "bd-lone"}}
	protected := map[string]bool{"bd-parent": true}

	for decorators := range 3 {
		t.Run(fmt.Sprintf("decorators=%d", decorators), func(t *testing.T) {
			inner := &liveDependentsStore{protected: protected}
			var s DoltStorage = inner
			for range decorators {
				s = capabilityHidingDecorator{s}
			}
			got, err := ReadLiveDependents(ctx, s, candidates)
			if err != nil {
				t.Fatalf("ReadLiveDependents: %v", err)
			}
			if !maps.Equal(got, protected) {
				t.Fatalf("ReadLiveDependents = %v, want %v", got, protected)
			}
			if want := [][]string{{"bd-parent", "bd-lone"}}; !slices.EqualFunc(inner.asked, want, slices.Equal[[]string]) {
				t.Fatalf("asked = %v, want %v: one read of the caller's candidates", inner.asked, want)
			}
		})
	}

	t.Run("without the capability", func(t *testing.T) {
		got, err := ReadLiveDependents(ctx, capabilityHidingDecorator{&configSearchStore{}}, candidates)
		if !errors.Is(err, ErrLiveDependentsUnsupported) || got != nil {
			t.Fatalf("ReadLiveDependents = %v, %v; want no set and ErrLiveDependentsUnsupported", got, err)
		}
	})

	t.Run("a failed read is returned", func(t *testing.T) {
		readErr := errors.New("dependencies table unreadable")
		inner := &liveDependentsStore{protected: protected, err: readErr}
		if _, err := ReadLiveDependents(ctx, capabilityHidingDecorator{inner}, candidates); !errors.Is(err, readErr) {
			t.Fatalf("ReadLiveDependents error = %v, want %v", err, readErr)
		}
	})

	t.Run("no candidates ask nothing", func(t *testing.T) {
		inner := &liveDependentsStore{protected: protected}
		for _, s := range []DoltStorage{inner, capabilityHidingDecorator{&configSearchStore{}}} {
			got, err := ReadLiveDependents(ctx, s, nil)
			if err != nil || got != nil {
				t.Fatalf("ReadLiveDependents(%T, no candidates) = %v, %v; want nil, nil", s, got, err)
			}
		}
		if len(inner.asked) != 0 {
			t.Fatalf("asked = %v, want no read for no candidates", inner.asked)
		}
	})
}
