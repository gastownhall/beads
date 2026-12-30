package httpclient

import (
	"bufio"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// A ca_file named by a workspace's own http_target.json becomes the target's
// whole trust root, and that sidecar lives in the workspace, where a
// repository can ship one. So the dial trusts a sidecar ca_file only when:
//
//   - it is written in clean form: no surrounding whitespace, and nothing
//     filepath.Clean would change ("..", ".", repeated separators), so the
//     string that is vetted is the string that is opened;
//   - the file the dial actually opens (after every symlink) lies outside
//     the workspace and every git checkout enclosing it, compared by
//     os.SameFile, and not under /proc or /dev;
//   - it passes the CA reader's own ownership and permission checks
//     (checkCAFilePermissions: owned by root or the current user, not
//     writable by anyone else, nor any directory above it).
//
// The check runs inside readCAFile, on the path checkCAFilePermissions
// resolved and the file descriptor it opened, so there is one resolution for
// the check and the read. A missing file is refused by that read like any
// other. LoadTarget does not run it: a refused ca_file must not stop the
// workspace from loading, since `bd connect --ca-file`, `bd connect --clear`
// and BEADS_HTTP_CA_FILE are how it gets replaced.

// CheckSidecarCAFile vets caFile as a sidecar ca_file for the workspace at
// beadsDir, reading it the way the dial will. `bd connect --ca-file` calls it
// before it dials or writes anything.
func CheckSidecarCAFile(beadsDir, caFile string) error {
	if err := checkCAFileAbsolute(caFile); err != nil {
		return err
	}
	src := resolvedCA{path: caFile, label: "ca_file", sidecarDir: beadsDir}
	if why := sidecarCASpellingProblem(caFile); why != "" {
		return sidecarCARefusal(src, why)
	}
	_, err := readCAFile(caFile, src)
	return err
}

// CAFromSidecar reports whether target's CAFile is a ca_file LoadTarget read
// from a workspace's http_target.json. Such a CA is the dial's to resolve and
// vet: BEADS_HTTP_CA_FILE first when its pattern names the target, else the
// ca_file under CheckSidecarCAFile's rules. A caller must not build a
// transport for it with DialOptionsForFile, which trusts the file it is given
// as given; that is for a CA the user names (`bd connect --ca-file`).
func CAFromSidecar(target Target) bool {
	return target.sidecarDir != "" && target.CAFile != ""
}

// TrustRoot resolves and vets, without dialing, the trust root a dial of
// target uses (TransportFor's resolution): BEADS_HTTP_CA_FILE when its
// pattern names target, else Target.CAFile, a sidecar's ca_file only under
// CheckSidecarCAFile's rules. It returns the CA file and the setting that
// named it (CAFileEnv or "ca_file"), both "" for the system roots, or the
// refusal the dial would return. A command about to send a secret calls it
// first, so a trust root the dial would refuse stops it before the secret is
// read, and so it can say where the trust comes from.
func TrustRoot(target Target) (path, setting string, err error) {
	resolved, err := resolveCAFile(target)
	if err != nil {
		return "", "", err
	}
	if !resolved.configured() {
		return "", "", nil
	}
	if _, err := transportForResolved(resolved); err != nil {
		return "", "", err
	}
	return resolved.path, resolved.label, nil
}

// sidecarCASpellingProblem describes why caFile is not in clean form, or "".
func sidecarCASpellingProblem(caFile string) string {
	if caFile == "" {
		return ""
	}
	if strings.TrimSpace(caFile) != caFile {
		return "has surrounding whitespace"
	}
	if filepath.Clean(caFile) != caFile {
		return fmt.Sprintf("is not in clean form (it cleans to %q)", filepath.Clean(caFile))
	}
	return ""
}

// sidecarCARefusal is the refusal for a sidecar ca_file the dial will not
// trust, with the fixes that work for it.
func sidecarCARefusal(src resolvedCA, why string) error {
	target, host := "<url>", "<host>"
	if src.target != "" {
		target = src.target
		if u, err := url.Parse(src.target); err == nil && u.Hostname() != "" {
			host = u.Host
		}
	}
	return fmt.Errorf(
		"ca_file %q in %s %s, so bd will not trust it: a CA named by the workspace's own sidecar must be outside the workspace and its repository, and not under /proc or /dev. To fix it, run `bd connect %s --ca-file <a CA file outside the workspace>` (replaces it), set %s=%s=<CA file> in your shell environment (used instead of it), or run `bd connect --clear`",
		src.path, TargetFileName, why, target, CAFileEnv, host)
}

// checkSidecarCAContainment is readCAFile's workspace check for a sidecar
// ca_file. named is the path as configured; real is the path
// checkCAFilePermissions resolved and readCAFile opened; opened is that open
// file's own stat.
func checkSidecarCAContainment(src resolvedCA, named, real string, opened os.FileInfo) error {
	if underSpecialFS(filepath.Clean(named)) || underSpecialFS(real) {
		return sidecarCARefusal(src, "is under /proc or /dev")
	}
	canonical, err := filepath.EvalSymlinks(real)
	if err != nil {
		return sidecarCARefusal(src, fmt.Sprintf("cannot be resolved (%v)", err))
	}
	if underSpecialFS(canonical) {
		return sidecarCARefusal(src, "resolves under /proc or /dev")
	}
	info, err := os.Stat(canonical)
	if err != nil || !os.SameFile(info, opened) {
		return sidecarCARefusal(src, "changed while it was being checked")
	}
	roots := workspaceRoots(src.sidecarDir)
	for dir := filepath.Dir(canonical); ; {
		if di, err := os.Stat(dir); err == nil {
			for _, root := range roots {
				if os.SameFile(di, root.info) {
					return sidecarCARefusal(src, fmt.Sprintf("is inside %s", root.path))
				}
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return nil
		}
		dir = parent
	}
}

func underSpecialFS(path string) bool {
	if runtime.GOOS == "darwin" || runtime.GOOS == "windows" {
		// Case-insensitive filesystems: /DEV/fd names /dev/fd.
		path = strings.ToLower(filepath.ToSlash(path))
	}
	for _, root := range []string{"/proc", "/dev"} {
		if path == root || strings.HasPrefix(path, root+"/") {
			return true
		}
	}
	return false
}

type workspaceRoot struct {
	path string
	info os.FileInfo
}

// workspaceRoots is the workspace beadsDir belongs to and every git checkout
// enclosing it, out to the outermost one (a submodule's superproject), plus,
// for a linked worktree, the main checkout its .git file names. The user's
// home directory and the filesystem root are never enclosing checkout roots
// (a dotfiles checkout at $HOME, or a checkout at /, would otherwise refuse
// every CA under them), though a workspace there is still its own workspace.
func workspaceRoots(beadsDir string) []workspaceRoot {
	abs, err := filepath.Abs(beadsDir)
	if err != nil {
		return nil
	}
	// The workspace is the directory a .beads sits in; a beads directory
	// under any other name (BEADS_DIR) is its own workspace.
	workspace := abs
	if filepath.Base(abs) == ".beads" {
		workspace = filepath.Dir(abs)
	}
	var broad []os.FileInfo
	for _, dir := range broadCheckoutDirs() {
		if info, err := os.Stat(dir); err == nil {
			broad = append(broad, info)
		}
	}
	var roots []workspaceRoot
	add := func(dir string, checkout bool) {
		info, err := os.Stat(dir)
		if err != nil {
			return
		}
		if checkout {
			for _, b := range broad {
				if os.SameFile(info, b) {
					return
				}
			}
		}
		for _, r := range roots {
			if os.SameFile(r.info, info) {
				return
			}
		}
		roots = append(roots, workspaceRoot{path: dir, info: info})
	}
	add(workspace, false)
	starts := []string{workspace}
	for i := 0; i < len(starts) && i < 8; i++ {
		for dir := starts[i]; ; {
			gitPath := filepath.Join(dir, ".git")
			if fi, err := os.Lstat(gitPath); err == nil {
				add(dir, true)
				if fi.Mode().IsRegular() {
					if main := linkedWorktreeMain(dir, gitPath); main != "" {
						starts = append(starts, main)
					}
				}
			}
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
			dir = parent
		}
	}
	return roots
}

// linkedWorktreeMain reads a .git file ("gitdir: <path>") and, when it names
// a linked worktree's gitdir (<main>/.git/worktrees/<name>), returns <main>.
// A submodule's gitdir (<super>/.git/modules/<name>) needs nothing: its
// superproject already encloses it.
func linkedWorktreeMain(dir, gitFile string) string {
	f, err := os.Open(gitFile) // #nosec G304 -- a .git file in a workspace ancestor, read only to locate the checkout it belongs to
	if err != nil {
		return ""
	}
	defer f.Close() //nolint:errcheck // read-only fd
	line, err := bufio.NewReader(f).ReadString('\n')
	if err != nil && line == "" {
		return ""
	}
	gitdir, ok := strings.CutPrefix(strings.TrimSpace(line), "gitdir:")
	if !ok {
		return ""
	}
	gitdir = strings.TrimSpace(gitdir)
	if !filepath.IsAbs(gitdir) {
		gitdir = filepath.Join(dir, gitdir)
	}
	gitdir = filepath.Clean(gitdir)
	sep := string(filepath.Separator)
	marker := sep + ".git" + sep + "worktrees" + sep
	if i := strings.LastIndex(gitdir, marker); i > 0 {
		return gitdir[:i]
	}
	return ""
}

// broadCheckoutDirs are directories never treated as an enclosing checkout
// root: $HOME and the filesystem root. A variable so a test can stand a
// temporary directory in for them.
var broadCheckoutDirs = func() []string {
	dirs := []string{string(filepath.Separator)}
	if wd, err := os.Getwd(); err == nil {
		if vol := filepath.VolumeName(wd); vol != "" {
			dirs = append(dirs, vol+string(filepath.Separator))
		}
	}
	if h, err := os.UserHomeDir(); err == nil && h != "" {
		dirs = append(dirs, h)
	}
	return dirs
}
