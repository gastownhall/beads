package schema

import (
	"context"
	"errors"
)

// MigrationVersionAt returns the highest main-sequence migration version
// recorded in schema_migrations AS OF ref, e.g. the tracking ref a pull just
// fetched ("remotes/origin/main"). It exists for the proxied-server pull's
// pre-merge guard: a merge of a remote whose schema version is newer than
// the local database's would change the schema under every library client of
// the shared server, so the route compares this with the local CurrentVersion
// and refuses the merge when the remote is ahead.
//
// ok is false, with a nil error, when ref carries no readable cursor: the ref
// does not exist locally, its schema_migrations predates the content_hash
// column (or the table itself), or it records no hashed version. Those are
// the shapes remoteMaxAtRef treats as "cannot read" and RemoteRefUnavailableErr
// / MissingMigrationObjectErr classify; the caller treats them as "unknown"
// and merges as before, because refusing would break every pre-1.4 remote. A
// genuine query error (a dropped connection, a malformed ref) is returned.
//
// Inside a transaction that has just run CALL DOLT_FETCH, pass the fetched
// commit's hash (DOLT_HASHOF of the tracking ref), not the ref's name: a read
// AS OF the name there still sees the ref as it was before the fetch (dolt
// 2.6). See versioncontrolops.PullParams.BeforeMerge.
//
// ref must be non-empty. ReadMigrationContentHashes reads the session's
// working set for "", which is not the local schema version a guard wants:
// the local side is CurrentVersion.
//
// Like remoteMaxAtRef it counts only rows with a content hash, which every
// migration since the content-hash cursor records; a version below it with
// no hash cannot be the "newer than local" one this guards against.
func MigrationVersionAt(ctx context.Context, db DBConn, ref string) (version int, ok bool, err error) {
	if ref == "" {
		return 0, false, errors.New("migration version at ref: ref is empty (use CurrentVersion for the local database)")
	}
	hashes, err := ReadMigrationContentHashes(ctx, db, ref)
	if err != nil {
		if RemoteRefUnavailableErr(err) || MissingMigrationObjectErr(err) {
			return 0, false, nil
		}
		return 0, false, err
	}
	if len(hashes) == 0 {
		return 0, false, nil
	}
	return maxVersion(hashes), true, nil
}
