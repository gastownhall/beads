package embeddeddolt

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/remedy"
)

// TestLockWaitFromEnv pins the BEADS_LOCK_TIMEOUT grammar (GH#8682): a Go
// duration or bare seconds; unset, empty, malformed and negative values fall
// back to the 60 s default; 0 means no wait. No value is unbounded.
func TestLockWaitFromEnv(t *testing.T) {
	cases := []struct {
		raw  string
		set  bool
		want time.Duration
	}{
		{set: false, want: 60 * time.Second},
		{raw: "", set: true, want: 60 * time.Second},
		{raw: "   ", set: true, want: 60 * time.Second},
		{raw: "abc", set: true, want: 60 * time.Second},
		{raw: "1x", set: true, want: 60 * time.Second},
		{raw: "-5", set: true, want: 60 * time.Second},
		{raw: "-5s", set: true, want: 60 * time.Second},
		{raw: "90", set: true, want: 90 * time.Second},
		{raw: "90s", set: true, want: 90 * time.Second},
		{raw: " 90s ", set: true, want: 90 * time.Second},
		{raw: "2m", set: true, want: 2 * time.Minute},
		{raw: "0", set: true, want: 0},
		{raw: "0s", set: true, want: 0},
	}
	for _, tc := range cases {
		name := tc.raw
		if !tc.set {
			name = "unset"
		}
		t.Run(name, func(t *testing.T) {
			if tc.set {
				t.Setenv(lockWaitEnv, tc.raw)
			} else {
				t.Setenv(lockWaitEnv, "")
			}
			if got := lockWaitFromEnv(); got != tc.want {
				t.Errorf("%s=%q: got %s, want %s", lockWaitEnv, tc.raw, got, tc.want)
			}
		})
	}
}

// TestLockTimeoutErrorMessage pins LockTimeoutError's message and Unwrap
// without cgo or an engine (GH#8682): the driver text stays verbatim, the
// message names the LOCK path, the wait and the BEADS_LOCK_TIMEOUT limit; the
// self-holder line names this pid and the oldest handle's age, and reads it
// as other work in this process or, when nothing else was running, likely a
// nested or leaked open, while the other-process line names the host tools
// that find a cross-container holder. Unwrap exposes both the driver error
// and, when canceled, the context error.
func TestLockTimeoutErrorMessage(t *testing.T) {
	errLocked := errors.New("failed to load database \"beads\": the database is locked by another dolt process")
	base := LockTimeoutError{
		DataDir:  "/ws/.beads/embeddeddolt",
		LockPath: "/ws/.beads/embeddeddolt/beads/.dolt/noms/LOCK",
		Waited:   2 * time.Second,
		Limit:    2 * time.Second,
		Pid:      4242,
		Err:      errLocked,
	}

	other := base
	msg := other.Error()
	for _, want := range []string{
		errLocked.Error(), // driver text verbatim
		other.LockPath,
		"2s", // waited and the effective limit
		lockWaitEnv,
		"lslocks", "fuser", // host tools find a cross-container holder
		"Set " + lockWaitEnv + " to wait longer", // the bound ended the wait
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("other-process message missing %q:\n%s", want, msg)
		}
	}
	if hint := other.Hint(); !strings.Contains(hint, "set "+lockWaitEnv+" to wait longer") {
		t.Errorf("other-process hint does not offer the bound:\n%s", hint)
	}
	if strings.Contains(msg, "pid") {
		t.Errorf("other-process message must not blame this process:\n%s", msg)
	}
	if strings.HasSuffix(msg, "\n") {
		t.Errorf("message must not end in a newline:\n%q", msg)
	}

	self := base
	self.SelfHandles = 2
	self.SelfOldest = 90 * time.Second
	msg = self.Error()
	for _, want := range []string{
		errLocked.Error(),
		self.LockPath,
		lockWaitEnv,
		fmt.Sprintf("pid %d", self.Pid),
		"2 other open handle(s)",
		"oldest open for 1m30s",
		"please report it",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("self-holder message missing %q:\n%s", want, msg)
		}
	}
	if strings.Contains(msg, "lslocks") {
		t.Errorf("self-holder message must not point at other processes:\n%s", msg)
	}

	// A handle older than the wait proves the lock was this process's for
	// all of it, not that the handle leaked: other work in the process holds
	// one the same way, such as another goroutine's transaction that an open
	// under BEADS_LOCK_TIMEOUT=0, a short bound or a signal-time flush's
	// deadline gives up behind. So the message and the hint give both
	// readings, a nested or leaked open only as the likely one when nothing
	// else was running, and offer the bound for the other work unless the
	// caller's context ended the wait.
	concurrent := self
	concurrent.Limit = 0
	concurrent.Waited = 3 * time.Millisecond
	for kind, text := range map[string]string{"message": concurrent.Error(), "hint": concurrent.Hint()} {
		for _, want := range []string{
			"other work in this process", "retry once it is done", "set " + lockWaitEnv + " to wait longer",
			"likely nested or leaked", "bd bug",
		} {
			if !strings.Contains(text, want) {
				t.Errorf("self-wait %s missing %q:\n%s", kind, want, text)
			}
		}
	}
	concurrent.Canceled = true
	concurrent.ctxErr = context.DeadlineExceeded
	for kind, text := range map[string]string{"message": concurrent.Error(), "hint": concurrent.Hint()} {
		if !strings.Contains(text, "other work in this process") || strings.Contains(text, "to wait longer") {
			t.Errorf("canceled self-wait %s must give both readings without offering %s:\n%s", kind, lockWaitEnv, text)
		}
	}

	canceled := base
	canceled.Canceled = true
	canceled.ctxErr = context.DeadlineExceeded
	canceled.Err = fmt.Errorf("open: %w", errLocked)
	if !errors.Is(&canceled, errLocked) {
		t.Errorf("errors.Is(LockTimeoutError, driver sentinel) = false; want true via Unwrap")
	}
	if !errors.Is(&canceled, context.DeadlineExceeded) {
		t.Errorf("errors.Is(LockTimeoutError, context.DeadlineExceeded) = false; want true via Unwrap")
	}
	msg = canceled.Error()
	for _, want := range []string{"Stopped waiting", "context ended", lockWaitEnv} {
		if !strings.Contains(msg, want) {
			t.Errorf("canceled message missing %q:\n%s", want, msg)
		}
	}
	// The caller's context, not the bound, ended this wait, so a larger
	// BEADS_LOCK_TIMEOUT cannot help: neither the message nor the hint may
	// offer it (the other-process case above, which differs only in
	// Canceled, does).
	if strings.Contains(msg, "to wait longer") {
		t.Errorf("canceled message offers %s, which cannot extend a wait the context ended:\n%s", lockWaitEnv, msg)
	}
	hint := canceled.Hint()
	if strings.Contains(hint, "to wait longer") || !strings.Contains(hint, "ended the wait") {
		t.Errorf("canceled hint must say the context ended the wait, not offer %s:\n%s", lockWaitEnv, hint)
	}
	if errors.Is(&other, context.DeadlineExceeded) {
		t.Errorf("errors.Is(non-canceled LockTimeoutError, context.DeadlineExceeded) = true; want false")
	}
}

// TestLockTimeoutErrorSelfHandleTakenDuringWait pins the holder arm for a
// handle of this process that is younger than the wait: it took the lock
// during the wait, after another holder may have had it, so the message names
// this pid and the handle's age but does not call the wait a bd bug, and it
// keeps the host tools that find the earlier holder. A handle as old as the
// wait held the lock for all of it, which is the self-wait arm.
func TestLockTimeoutErrorSelfHandleTakenDuringWait(t *testing.T) {
	e := LockTimeoutError{
		DataDir:     "/ws/.beads/embeddeddolt",
		LockPath:    "/ws/.beads/embeddeddolt/beads/.dolt/noms/LOCK",
		Waited:      60 * time.Second,
		Limit:       60 * time.Second,
		Pid:         4242,
		SelfHandles: 1,
		SelfOldest:  5 * time.Second,
		Err:         errors.New("the database is locked by another dolt process"),
	}
	msg := e.Error()
	for _, want := range []string{
		"pid 4242",
		"took the lock during the wait through 1 other open handle(s)",
		"the oldest open for 5s",
		"lslocks", "fuser -v " + e.LockPath,
		"Set " + lockWaitEnv + " to wait longer",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("message missing %q:\n%s", want, msg)
		}
	}
	for _, unwanted := range []string{"bd bug", "please report it"} {
		if strings.Contains(msg, unwanted) {
			t.Errorf("a handle taken during the wait is not a self-wait, but the message says %q:\n%s", unwanted, msg)
		}
	}
	if hint := e.Hint(); strings.Contains(hint, "bd bug") || !strings.Contains(hint, "fuser -v "+e.LockPath) {
		t.Errorf("hint must point at the host tools, not report a bd bug:\n%s", hint)
	}

	e.SelfOldest = e.Waited
	msg = e.Error()
	if !strings.Contains(msg, "please report it") || strings.Contains(msg, "lslocks") {
		t.Errorf("a handle as old as the wait held the lock for all of it; want the self-wait arm:\n%s", msg)
	}
	if hint := e.Hint(); !strings.Contains(hint, "bd bug") {
		t.Errorf("self-wait hint must ask for a report:\n%s", hint)
	}
}

// TestLockTimeoutErrorQuotesLockPath pins the remedy invariant
// (internal/remedy) on the paste-ready host command, in the message and the
// hint of every arm that offers it: a LOCK path with a space, or with a
// backtick and a separator, goes in as one quoted shell word; the command
// comes last on its line, with no period after it and no literal backticks
// around it, which bash and zsh run as a command substitution when the line
// is pasted, so a backtick in the quoted path would end it and run the rest
// of the path (#7868); and a path no quoting passes on unchanged (a terminal
// escape in a directory name) is left out of the command for a <LOCK>
// placeholder and named escaped, in the message's prose too, so no character
// a terminal acts on is printed.
func TestLockTimeoutErrorQuotesLockPath(t *testing.T) {
	spaced := LockTimeoutError{
		DataDir:  "/Users/me/My Drive/app/.beads/embeddeddolt",
		LockPath: "/Users/me/My Drive/app/.beads/embeddeddolt/beads/.dolt/noms/LOCK",
		Waited:   2 * time.Second,
		Limit:    2 * time.Second,
		Pid:      4242,
	}
	// A checkout directory named with a backtick and a separator, as the
	// rows of cmd/bd's TestPasteReadyCommandsQuoteValues name one.
	backticked := spaced
	backticked.DataDir = "/ws/x`;touch pwned;`/.beads/embeddeddolt"
	backticked.LockPath = backticked.DataDir + "/beads/.dolt/noms/LOCK"
	hostile := spaced
	hostile.DataDir = "/ws/x\r\x1b[2K/.beads/embeddeddolt"
	hostile.LockPath = hostile.DataDir + "/beads/.dolt/noms/LOCK"
	escapedLock := `"/ws/x\r\x1b[2K/.beads/embeddeddolt/beads/.dolt/noms/LOCK"`

	// The path goes in single-quoted on POSIX and double-quoted on Windows,
	// where a backtick or a ; is not literal inside the quotes, so the
	// backticked path takes the placeholder there.
	spacedCommand := "fuser -v '" + spaced.LockPath + "'"
	backtickCommand := "fuser -v '" + backticked.LockPath + "'"
	if runtime.GOOS == "windows" {
		spacedCommand = `fuser -v "` + spaced.LockPath + `"`
		backtickCommand = "fuser -v <LOCK>  (<LOCK>: " + remedy.EscapedValue(backticked.LockPath) + ")"
	}
	for _, row := range []struct {
		name    string
		e       LockTimeoutError
		command string
	}{
		{"space", spaced, spacedCommand},
		{"backtick", backticked, backtickCommand},
		{"terminal escape", hostile, "fuser -v <LOCK>  (<LOCK>: " + escapedLock + ")"},
	} {
		for _, arm := range []struct {
			name        string
			selfHandles int
			canceled    bool
		}{
			{"other process", 0, false},
			{"other process, canceled", 0, true},
			{"handle taken during the wait", 1, false},
			{"handle taken during the wait, canceled", 1, true},
		} {
			e := row.e
			e.SelfHandles = arm.selfHandles
			e.SelfOldest = time.Second // younger than the wait: not a self-wait
			e.Canceled = arm.canceled
			for kind, text := range map[string]string{"message": e.Error(), "hint": e.Hint()} {
				name := row.name + ", " + arm.name + ", " + kind
				if !endsALine(text, "run: "+row.command) {
					t.Errorf("%s does not end a line with the paste-ready command %q (no backticks around it, no period after it):\n%s", name, row.command, text)
				}
				if rest := strings.ReplaceAll(strings.ReplaceAll(text, e.LockPath, ""), e.DataDir, ""); strings.Contains(rest, "`") {
					t.Errorf("%s prints a literal backtick besides the path's own; a pasted `...` is a command substitution:\n%s", name, text)
				}
				if strings.ContainsAny(text, "\r\x1b") {
					t.Errorf("%s prints a character a terminal acts on:\n%q", name, text)
				}
				if row.name == "space" && strings.Contains(text, "fuser -v "+spaced.LockPath) {
					t.Errorf("%s pastes the LOCK path unquoted, which a shell splits at the space:\n%s", name, text)
				}
			}
		}
	}
	if msg := spaced.Error(); !strings.Contains(msg, "database lock "+spaced.LockPath+" after") {
		t.Errorf("message does not name a printable LOCK path as it is:\n%s", msg)
	}

	for _, tc := range []struct {
		name        string
		selfHandles int
		want        []string
	}{
		{"other process", 0, []string{"database lock " + escapedLock}},
		{"self-wait", 1, []string{"database lock " + escapedLock, `data directory "/ws/x\r\x1b[2K/.beads/embeddeddolt"`}},
	} {
		e := hostile
		e.SelfHandles = tc.selfHandles
		e.SelfOldest = time.Minute
		msg := e.Error()
		if strings.ContainsAny(msg, "\r\x1b") {
			t.Errorf("%s: message prints a character a terminal acts on:\n%q", tc.name, msg)
		}
		for _, want := range tc.want {
			if !strings.Contains(msg, want) {
				t.Errorf("%s: message missing %s:\n%s", tc.name, want, msg)
			}
		}
	}
}

// endsALine reports whether a line of text ends with suffix.
func endsALine(text, suffix string) bool {
	for _, line := range strings.Split(text, "\n") {
		if strings.HasSuffix(line, suffix) {
			return true
		}
	}
	return false
}
