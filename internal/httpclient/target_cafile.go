package httpclient

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// CheckSidecarCAFile vets a ca_file that http_target.json names for the
// workspace at beadsDir. LoadTarget and SaveTarget call it, and `bd connect
// --ca-file` calls it before dialing.
//
// The sidecar sits inside the workspace, so a repository can ship one. A
// ca_file becomes the target's whole trust root, so the sidecar may only name
// a file that is plainly the user's own configuration:
//
//   - not under /proc or /dev (the process's own cwd, fds and devices, which
//     resolve into whatever directory bd runs in);
//   - not inside the workspace or the repository that contains it, after
//     symlinks are resolved;
//   - owned by the current user (unix).
//
// A trust root that does not meet this, a system-managed one for example, is
// configured from the environment instead, with BEADS_HTTP_CA_FILE, which a
// repository cannot set. A file that does not exist is left to the dial,
// which refuses it with the CA reader's own message.
func CheckSidecarCAFile(beadsDir, caFile string) error {
	if caFile == "" {
		return nil
	}
	if err := checkCAFileAbsolute(caFile); err != nil {
		return err
	}
	refuse := func(why string) error {
		return fmt.Errorf(
			"ca_file in %s is %q, which %s; a trust root named by the workspace's own sidecar must be a file you own outside the workspace and its repository — move it (and re-run `bd connect --ca-file`), or configure it with %s instead",
			TargetFileName, caFile, why, CAFileEnv)
	}
	if underSpecialFS(filepath.Clean(caFile)) {
		return refuse("is under /proc or /dev")
	}
	real, err := filepath.EvalSymlinks(caFile)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return refuse(fmt.Sprintf("cannot be resolved (%v)", err))
	}
	if underSpecialFS(real) {
		return refuse("resolves under /proc or /dev")
	}
	for _, root := range workspaceRoots(beadsDir) {
		if pathWithin(real, root) {
			return refuse(fmt.Sprintf("resolves inside %s", root))
		}
	}
	info, err := os.Stat(real)
	if err != nil {
		return refuse(fmt.Sprintf("cannot be inspected (%v)", err))
	}
	if !caFileOwnedByCurrentUser(info) {
		return refuse("is not owned by the current user")
	}
	return nil
}

func underSpecialFS(path string) bool {
	for _, root := range []string{"/proc", "/dev"} {
		if path == root || strings.HasPrefix(path, root+"/") {
			return true
		}
	}
	return false
}

// workspaceRoots is the workspace directory beadsDir belongs to and, when it
// sits in a git checkout, that checkout's top level, each with symlinks
// resolved where they can be. The user's home directory is never a root: a
// workspace or a dotfiles checkout at $HOME would otherwise refuse every CA
// the user keeps under it.
func workspaceRoots(beadsDir string) []string {
	abs, err := filepath.Abs(beadsDir)
	if err != nil {
		return nil
	}
	home := ""
	if h, err := os.UserHomeDir(); err == nil && h != "" {
		home = h
		if real, err := filepath.EvalSymlinks(h); err == nil {
			home = real
		}
	}
	// The workspace is the directory a .beads sits in; a beads directory
	// under any other name (BEADS_DIR) is its own workspace.
	workspace := abs
	if filepath.Base(abs) == ".beads" {
		workspace = filepath.Dir(abs)
	}
	if real, err := filepath.EvalSymlinks(workspace); err == nil {
		workspace = real
	}
	var roots []string
	if workspace != home {
		roots = append(roots, workspace)
	}
	for dir := workspace; ; {
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
			if dir != workspace && dir != home {
				roots = append(roots, dir)
			}
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return roots
}

// pathWithin reports whether path is root or lies beneath it.
func pathWithin(path, root string) bool {
	rel, err := filepath.Rel(root, path)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}
