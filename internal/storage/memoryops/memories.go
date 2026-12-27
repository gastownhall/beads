// Package memoryops holds the transaction-level body of
// memoryops.Memories: the kv.memory. encoding and the four operations, each
// written so that the existence PROBE and the act it qualifies happen inside
// ONE transaction.
//
// It lives here rather than in internal/workapi/store<role>/ for the reason
// internal/storage/issueops' relations.go and edges.go do: this role's writes
// are "read the row, then write over it and report what was there", and
// storage.DoltStorage publishes methods rather than transactions, so a body
// written against it could not scope the two calls together. The shipped
// commands did exactly that — GetConfig, then SetConfig — and papered over the
// gap with `existing, _ :=`, which makes "Remembered" versus "Updated" and the
// value `bd forget` prints hopeful rather than true.
//
// There is no exported constructor and no exported body type, so there is
// nothing for a depguard entry to deny: every function here takes a *sql.Tx,
// which no front door holds. That is why the cmd-bd-role-constructors list in
// .golangci.yml gains no entry for this role.
//
// TWO THINGS THIS PACKAGE DELIBERATELY DOES NOT DO:
//
//   - NO CACHE WORK. DoltStore's config-adjacent caches key on status.custom,
//     types.custom and types.infra only (dolt/config.go), and no kv.* key feeds
//     one, so these raw-row writes leave nothing stale behind them. Stated so
//     the next reader does not have to re-derive it from the cache code.
//   - NO DOLT COMMIT. The store wrappers run these under the same runners the
//     legacy SetConfig/DeleteConfig calls used (withRetryTx on the server-backed
//     store, withConn(write) on the embedded one), and durability on that route
//     stays the CLI's auto-commit epilogue. The unit-of-work route keeps its
//     per-write commit. The two routes' Dolt history shapes differ today and
//     continue to.
package memoryops

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/steveyegge/beads/internal/storage/issueops"
	"github.com/steveyegge/beads/internal/storage/kvkeys"
)

// StorageKey encodes a user key as the config-table key it is stored under.
//
// IT IS THE ONE ENCODE IN THE TREE, and the strip below is the one decode. Both
// implementations of the role reach them — the store-backed InTx functions in
// this file and the unit-of-work body, which composes the config use case
// instead of these functions but must agree with them byte for byte or the two
// routes stop seeing each other's memories. A second copy of
// `kvkeys.Prefix + kvkeys.MemoryPrefix + key` is the drift kvkeys was created to
// end.
func StorageKey(userKey string) string {
	return kvkeys.MemoryConfigKeyPrefix + userKey
}

// UserKey decodes a config-table key back to the user key a memory was stored
// under, and reports whether the key is in the memory plane at all. It is the
// strip MemoriesFromConfig applies, exported for a caller that holds one full
// config key rather than a map: an import, whose memory lines arrive as config
// keys and are journaled under their user keys.
func UserKey(storageKey string) (string, bool) {
	return strings.CutPrefix(storageKey, kvkeys.MemoryConfigKeyPrefix)
}

// MemoriesFromConfig narrows a whole config map to the memory plane, stripping
// the prefix so the keys are the ones the caller named.
//
// THE PREFIX IS THE FULL "kv.memory.", not "kv.". The config table holds
// settings rows, generic `bd kv` rows and memory rows at once, and the two
// mistakes this function exists to not make are filtering on the shorter prefix
// — which serves every `bd kv set` value as a memory — and trimming a different
// number of bytes than it matched, which re-keys every answer. Both are silent:
// they produce a plausible map.
func MemoriesFromConfig(all map[string]string) map[string]string {
	memories := make(map[string]string)
	for key, value := range all {
		if userKey, ok := UserKey(key); ok {
			memories[userKey] = value
		}
	}
	return memories
}

// RememberInTx stores one memory and reports whether it replaced one, both in
// the caller's transaction, and journals the write in that same transaction.
//
// The probe is not tolerant: a read that fails fails the write. That is
// strictly better than the shipped `existing, _ :=`, because a database that
// cannot be read is a database the write was about to fail against anyway — and
// the alternative is reporting "Remembered" over a value the caller has just
// destroyed.
//
// replaced is about the ROW, not the value: a memory stored as the empty string
// reports true, just as Recall reports it found.
//
// The probe is RecallInTx, which reads the row's VALUE, because the journal
// record carries the value being replaced (issueops.EventMemory.Previous). The
// journal row is written by issueops.RecordMemoryEventInTx AFTER the config
// write, in the same tx, so it commits or rolls back with it; a disabled journal
// makes that a no-op. actor is the acting identity, "" when the caller has none
// (see RememberRequest.Actor).
func RememberInTx(ctx context.Context, tx *sql.Tx, key, content, actor string) (replaced bool, err error) {
	previous, replaced, err := RecallInTx(ctx, tx, key)
	if err != nil {
		return false, err
	}
	if err := writeMemoryInTx(ctx, tx, key, content, actor, previous, replaced); err != nil {
		return false, err
	}
	return replaced, nil
}

// ImportInTx stores one memory line of an import and reports whether it wrote
// anything, both in the caller's transaction.
//
// It differs from RememberInTx in one thing: a line whose value the row
// already holds writes nothing and records nothing. An import restates a whole
// file, and the same file is imported again on every merge by the post-merge
// hook, so a record per unchanged line would fill the journal with records
// whose previous value equals their content, and retention would pay for them
// with issue records. `bd remember` of the stored value keeps its record,
// because that is a command someone gave. A caller that passes both lines of
// a key its file carries twice with two values, as `bd import` does, still
// records both on every import: each line differs from what the other stored.
//
// Like RememberInTx it validates nothing: a key or a value `bd remember` would
// refuse is written and recorded as any other line, so that every row an
// import puts in the memory plane has its record.
func ImportInTx(ctx context.Context, tx *sql.Tx, key, content, actor string) (written bool, err error) {
	previous, found, err := RecallInTx(ctx, tx, key)
	if err != nil {
		return false, err
	}
	if found && previous == content {
		return false, nil
	}
	if err := writeMemoryInTx(ctx, tx, key, content, actor, previous, found); err != nil {
		return false, err
	}
	return true, nil
}

// writeMemoryInTx is the write half RememberInTx and ImportInTx share: the
// config row, then its journal record, which carries previous when the row
// existed.
func writeMemoryInTx(ctx context.Context, tx *sql.Tx, key, content, actor, previous string, replaced bool) error {
	if err := issueops.SetConfigInTx(ctx, tx, StorageKey(key), content); err != nil {
		return err
	}
	memory := &issueops.EventMemory{Key: key, Content: &content}
	if replaced {
		memory.Previous = &previous
	}
	return issueops.RecordMemoryEventInTx(ctx, tx, issueops.EventMemoryRemember, memory, actor)
}

// RecallInTx reads one memory in the caller's transaction and reports whether
// its row exists. A stored empty value is therefore distinct from no row.
func RecallInTx(ctx context.Context, tx *sql.Tx, key string) (value string, found bool, err error) {
	storageKey := StorageKey(key)
	err = tx.QueryRowContext(ctx, "SELECT value FROM config WHERE `key` = ?", storageKey).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("recall memory %s: %w", storageKey, err)
	}
	return value, true, nil
}

// ForgetInTx removes one memory and returns what it held, both in the caller's
// transaction — which is what makes the returned value the one that was
// actually deleted rather than the one an earlier read happened to see — and
// journals the removal in that same transaction.
//
// A forget that deletes nothing journals nothing, exactly as a dep_remove
// naming an edge already gone records nothing: the journal is a record of
// mutations, and there was none.
//
// The delete names the one encoded key. There is no LIKE and no prefix sweep in
// it, so forgetting "a" cannot take "a-b" with it.
func ForgetInTx(ctx context.Context, tx *sql.Tx, key, actor string) (previous string, found bool, err error) {
	storageKey := StorageKey(key)
	previous, found, err = RecallInTx(ctx, tx, key)
	if err != nil {
		return "", false, err
	}
	if !found {
		return "", false, nil
	}
	if err := issueops.DeleteConfigInTx(ctx, tx, storageKey); err != nil {
		return "", false, err
	}
	memory := &issueops.EventMemory{Key: key, Previous: &previous}
	if err := issueops.RecordMemoryEventInTx(ctx, tx, issueops.EventMemoryForget, memory, actor); err != nil {
		return "", false, err
	}
	return previous, true, nil
}

// ListInTx reads the whole memory plane in the caller's transaction, keyed by
// user key.
//
// It reads the whole config table and narrows in Go rather than issuing a LIKE.
// The plane is tens of rows inside a table of tens of rows, so the query would
// buy nothing; what it would cost is a second definition of which rows are
// memories, expressed in a pattern language where `_` is a wildcard and
// "kv.memory." contains one.
func ListInTx(ctx context.Context, tx *sql.Tx) (map[string]string, error) {
	all, err := issueops.GetAllConfigInTx(ctx, tx)
	if err != nil {
		return nil, err
	}
	return MemoriesFromConfig(all), nil
}
