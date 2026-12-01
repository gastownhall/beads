package storage

import "context"

// StoreChangeToken returns s's ChangeToken, or an empty token when s (after
// unwrapping its decorators) is not a ChangeTokener.
func StoreChangeToken(ctx context.Context, s DoltStorage) (string, error) {
	if s == nil {
		return "", nil
	}
	t, ok := UnwrapStore(s).(ChangeTokener)
	if !ok {
		return "", nil
	}
	return t.ChangeToken(ctx)
}
