package storage

import (
	"context"
	"testing"
)

type noTokenStore struct{ DoltStorage }

type tokenStore struct {
	DoltStorage
	token string
}

func (s tokenStore) ChangeToken(context.Context) (string, error) { return s.token, nil }

type unwrappingStore struct {
	DoltStorage
	inner DoltStorage
}

func (s unwrappingStore) Unwrap() DoltStorage { return s.inner }

func TestStoreChangeToken(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		store DoltStorage
		want  string
	}{
		{"nil store", nil, ""},
		{"store without the capability", noTokenStore{}, ""},
		{"store with the capability", tokenStore{token: "t1"}, "t1"},
		{"decorated store with the capability", unwrappingStore{inner: tokenStore{token: "t2"}}, "t2"},
		{"decorated store without the capability", unwrappingStore{inner: noTokenStore{}}, ""},
	}
	for _, tc := range cases {
		got, err := StoreChangeToken(t.Context(), tc.store)
		if err != nil {
			t.Fatalf("%s: StoreChangeToken: %v", tc.name, err)
		}
		if got != tc.want {
			t.Fatalf("%s: StoreChangeToken = %q, want %q", tc.name, got, tc.want)
		}
	}
}
