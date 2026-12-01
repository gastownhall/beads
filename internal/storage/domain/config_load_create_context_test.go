package domain

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/types"
)

// loadCreateContextRepo is a config repository that answers every read
// LoadCreateContext makes. It fails only the read of failKey. Any other method
// of ConfigSQLRepository is the nil embedded interface and panics if called.
type loadCreateContextRepo struct {
	ConfigSQLRepository
	values  map[string]string
	failKey string
	failErr error
}

func (r *loadCreateContextRepo) GetConfig(_ context.Context, key string) (string, error) {
	if key == r.failKey {
		return "", r.failErr
	}
	return r.values[key], nil
}

func (r *loadCreateContextRepo) GetAllowedPrefixes(context.Context) (string, error) {
	return "", nil
}

func (r *loadCreateContextRepo) GetCustomTypes(context.Context) ([]string, error) {
	return nil, nil
}

func (r *loadCreateContextRepo) GetCustomStatuses(context.Context) ([]types.CustomStatus, error) {
	return nil, nil
}

func (r *loadCreateContextRepo) GetInfraTypes(context.Context) (map[string]bool, error) {
	return map[string]bool{"agent": true}, nil
}

// TestLoadCreateContextFailsWhenTheStatusDefaultReadFails pins that a failed
// read of status.default fails the load. A missing key is "" with a nil error,
// so any error is a real read failure. If the load swallowed it, a create
// would store `open` while the workspace default says otherwise, and the
// caller would see a success.
func TestLoadCreateContextFailsWhenTheStatusDefaultReadFails(t *testing.T) {
	readFailure := errors.New("status.default read failed")
	useCase := NewConfigUseCase(&loadCreateContextRepo{
		values:  map[string]string{"issue_prefix": "tst"},
		failKey: "status.default",
		failErr: readFailure,
	})

	_, err := useCase.LoadCreateContext(context.Background())
	if !errors.Is(err, readFailure) {
		t.Fatalf("LoadCreateContext with a failing status.default read: err = %v, want it to wrap the read failure", err)
	}
	if !strings.Contains(err.Error(), "status.default") {
		t.Errorf("err = %v, want it to name status.default", err)
	}
}

// TestLoadCreateContextTrimsTheStatusDefault is the control for the test above:
// the same repository with no failing key loads, so the failure above is the
// status.default read and nothing else in the fake.
func TestLoadCreateContextTrimsTheStatusDefault(t *testing.T) {
	useCase := NewConfigUseCase(&loadCreateContextRepo{
		values: map[string]string{"issue_prefix": "tst", "status.default": "  parked \n"},
	})

	got, err := useCase.LoadCreateContext(context.Background())
	if err != nil {
		t.Fatalf("LoadCreateContext: %v", err)
	}
	if got.DefaultStatus != "parked" {
		t.Errorf("DefaultStatus = %q, want %q", got.DefaultStatus, "parked")
	}
}
