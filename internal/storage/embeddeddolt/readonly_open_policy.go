package embeddeddolt

// lockFreeReadOnlyOpen reports whether a strict read-only open on goos may
// skip the lock-retry BackOff and so take Dolt's lock-free read-only fallback
// when another process holds .dolt/noms/LOCK (GH#8814).
//
// Windows keeps the waiting open. A lock-free reader holds the chunk journal
// open, and Go on Windows opens files without FILE_SHARE_DELETE, so a
// concurrent writer's full gc cannot delete the old journal; Dolt treats that
// failed delete as fatal and the writer's engine panics after the new
// manifest has landed. On POSIX the unlink succeeds and the reader keeps its
// open inode. Lifting this needs Dolt to share delete access or to tolerate
// the failed delete.
func lockFreeReadOnlyOpen(goos string) bool {
	return goos != "windows"
}
