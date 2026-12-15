package embeddeddolt

// lockFreeReadOnlyOpen reports whether read-only SQL opens on goos should
// use Dolt's lock-free read-only fallback when the exclusive journal lock is
// held (OpenSQLReadOnly). Windows is excluded: a lock-free reader keeps the
// chunk journal file open, and Go's Windows file sharing (no
// FILE_SHARE_DELETE) then blocks a concurrent writer's gc journal delete,
// which Dolt turns into a writer panic (UpdateGCGen wraps the sharing
// violation in a Fatalf, and SQL-engine databases are FatalBehaviorCrash);
// there, read-only opens keep waiting for the lock exactly like writable
// ones. POSIX unlink keeps an opened journal readable after removal, so the
// fallback is safe beside a writer and a gc.
//
// The parameter (not a build tag) keeps the Windows branch reachable from a
// Linux CI test.
func lockFreeReadOnlyOpen(goos string) bool {
	return goos != "windows"
}
