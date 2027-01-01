package embeddeddolt

// lockFreeReadOnlyOpen reports whether a strict read-only open on goos may
// install no lock-retry BackOff, and so take Dolt's lock-free read-only
// fallback when another process holds .dolt/noms/LOCK (#8814).
//
// Windows keeps the waiting open. A lock-free reader holds the database's
// chunk journal open, and Go on Windows opens files without
// FILE_SHARE_DELETE, so a concurrent writer's gc (bd gc runs DOLT_GC) cannot
// delete the old journal once it has landed the new manifest. Dolt treats
// that failed delete as fatal, and a database Dolt's SQL engine serves
// crashes its process on a fatal error. On POSIX the unlink succeeds and the
// reader keeps its open file. Lifting this needs Dolt to share delete access
// or to tolerate the failed delete.
func lockFreeReadOnlyOpen(goos string) bool {
	return goos != "windows"
}
