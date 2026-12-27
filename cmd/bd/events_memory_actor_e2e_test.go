//go:build cgo && unix

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/steveyegge/beads/internal/hooks"
	"github.com/steveyegge/beads/internal/httpclient"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/memoryops"
)

// memoryRecordPayload is the journal's memory member as a consumer decodes it.
// The pointers keep an empty string apart from an absent member.
type memoryRecordPayload struct {
	Key      string  `json:"key"`
	Content  *string `json:"content"`
	Previous *string `json:"previous"`
}

// TestEmbeddedMemoryWritesJournalTheRequestingActor reads the journal after
// each command that writes a memory and checks the record names the identity
// that asked for the write. The actor is resolved by the command, carried in
// the request and written by the storage seam, so only a test through the
// command sees it dropped: with `Actor: getActor()` removed from `bd remember`
// or `bd forget` every storage test still passes.
//
// `bd import` is here for the same reason and two more. Its memory lines are
// documented as equivalent to `bd remember`, and until they went through the
// store's import operation they wrote the row and no record at all. And an
// import restates a whole file, so a line whose value is already stored must
// add nothing: the post-merge hook imports the same file on every merge.
func TestEmbeddedMemoryWritesJournalTheRequestingActor(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt integration tests")
	}
	t.Parallel()
	bd := buildEmbeddedBD(t)
	dir, _, _ := bdInit(t, bd, "--prefix", "mja", "--skip-hooks", "--skip-agents")
	env := append(envWithout(bdEnv(dir), "BD_EVENTS_JOURNAL"), "BD_EVENTS_JOURNAL=1")

	run := func(args ...string) string {
		t.Helper()
		stdout, _ := runBDOut(t, bd, dir, env, args...)
		return stdout
	}
	// importLines answers what the import printed and what it reports as
	// JSON, from two imports of the same file.
	importLines := func(actor string, lines ...string) (printed string, memories int) {
		t.Helper()
		path := filepath.Join(t.TempDir(), "memories.jsonl")
		if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, printed = runBDOut(t, bd, dir, env, "import", path, "--actor", actor)
		var report struct {
			Memories int `json:"memories"`
		}
		reported := run("import", path, "--actor", actor, "--json")
		if err := json.Unmarshal([]byte(reported), &report); err != nil {
			t.Fatalf("bd import --json printed %q: %v", reported, err)
		}
		return printed, report.Memories
	}

	run("remember", "--key", "told", "one", "--actor", "alice")
	run("forget", "told", "--actor", "bob")
	importLines("carol", `{"_type":"memory","key":"imported","value":"first"}`)
	importLines("dave",
		`{"_type":"memory","key":"imported","value":"second"}`,
		// `bd remember` refuses a value of only whitespace. The import has
		// always accepted the line, so it still writes the row, and records
		// it as it records any other line.
		`{"_type":"memory","key":"blank","value":"  "}`,
	)
	// The same file again, by another actor: both values are stored already,
	// so nothing is written and nothing is recorded. The import still counts
	// both lines, as it did when it wrote every line: the count is of the
	// file's memory lines, and a script that reads it must not see it fall to
	// nothing on the second import of a file.
	printed, reported := importLines("erin",
		`{"_type":"memory","key":"imported","value":"second"}`,
		`{"_type":"memory","key":"blank","value":"  "}`,
	)
	if !strings.Contains(printed, " and 2 memories") {
		t.Errorf("the import of a file whose memories are all stored printed %q, want it to count 2 memories", printed)
	}
	if reported != 2 {
		t.Errorf("the import of a file whose memories are all stored reported %d memories as JSON, want 2", reported)
	}

	type want struct {
		op, actor, key, content, previous string
	}
	const absent = "<absent>"
	wants := []want{
		{"memory_remember", "alice", "told", "one", absent},
		{"memory_forget", "bob", "told", absent, "one"},
		{"memory_remember", "carol", "imported", "first", absent},
		{"memory_remember", "dave", "imported", "second", "first"},
		{"memory_remember", "dave", "blank", "  ", absent},
	}
	str := func(p *string) string {
		if p == nil {
			return absent
		}
		return *p
	}
	var got []want
	for _, rec := range decodeEventRecords(t, run("events", "export")) {
		if !strings.HasPrefix(rec.Op, "memory_") {
			continue
		}
		var payload memoryRecordPayload
		if err := json.Unmarshal(rec.Memory, &payload); err != nil {
			t.Fatalf("seq %d: memory member %q: %v", rec.Seq, rec.Memory, err)
		}
		got = append(got, want{rec.Op, rec.Actor, payload.Key, str(payload.Content), str(payload.Previous)})
	}
	if len(got) != len(wants) {
		t.Fatalf("memory records = %+v, want %+v", got, wants)
	}
	for i := range wants {
		if got[i] != wants[i] {
			t.Errorf("memory record %d = %+v, want %+v", i, got[i], wants[i])
		}
	}

	// The line `bd remember` refuses was still imported, as before.
	if out := run("memories"); !strings.Contains(out, "blank") {
		t.Errorf("the whitespace-only memory line was not imported: bd memories printed %q", out)
	}
}

// TestEmbeddedJSONLLoadsJournalMemories covers the two loads of a workspace's
// own JSONL file, neither of which is `bd import`: the explicit one (`bd init
// --from-jsonl`, and `bd bootstrap` by the same function) and the automatic
// one a command runs when it finds an empty database beside a file. Each
// writes memories by its own code, and each wrote them with no record until it
// was sent through the import's memory operation; putting the plain config
// write back in either passes every other test.
//
// The explicit load also runs before any actor is resolved, so it is where an
// actor resolved per memory shows: one `git config user.name` process a line.
func TestEmbeddedJSONLLoadsJournalMemories(t *testing.T) {
	if os.Getenv("BEADS_TEST_EMBEDDED_DOLT") != "1" {
		t.Skip("set BEADS_TEST_EMBEDDED_DOLT=1 to run embedded dolt integration tests")
	}
	t.Parallel()
	bd := buildEmbeddedBD(t)

	type record struct{ actor, key, content string }
	writeJSONL := func(t *testing.T, beadsDir, prefix string) {
		t.Helper()
		lines := []string{
			fmt.Sprintf(`{"id":"%s-1","title":"one","status":"open","priority":2,"issue_type":"task","created_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z"}`, prefix),
			`{"_type":"memory","key":"a","value":"one"}`,
			`{"_type":"memory","key":"b","value":"two"}`,
			`{"_type":"memory","key":"c","value":"three"}`,
		}
		if err := os.MkdirAll(beadsDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(beadsDir, "issues.jsonl"), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// The loads write from a map, so the records come in no fixed order.
	memoryRecords := func(t *testing.T, dir string, env []string) []record {
		t.Helper()
		stdout, _ := runBDOut(t, bd, dir, env, "events", "export")
		var got []record
		for _, rec := range decodeEventRecords(t, stdout) {
			if rec.Op != "memory_remember" {
				continue
			}
			var payload memoryRecordPayload
			if err := json.Unmarshal(rec.Memory, &payload); err != nil {
				t.Fatalf("seq %d: memory member %q: %v", rec.Seq, rec.Memory, err)
			}
			if payload.Content == nil || payload.Previous != nil {
				t.Errorf("seq %d: memory member %s; want a content and no previous", rec.Seq, rec.Memory)
				continue
			}
			got = append(got, record{rec.Actor, payload.Key, *payload.Content})
		}
		sort.Slice(got, func(i, j int) bool { return got[i].key < got[j].key })
		return got
	}
	check := func(t *testing.T, got []record, actor string) {
		t.Helper()
		want := []record{{actor, "a", "one"}, {actor, "b", "two"}, {actor, "c", "three"}}
		if len(got) != len(want) {
			t.Fatalf("memory records = %+v, want %+v", got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("memory record %d = %+v, want %+v", i, got[i], want[i])
			}
		}
	}

	t.Run("init --from-jsonl", func(t *testing.T) {
		dir := t.TempDir()
		initGitRepoAt(t, dir)
		writeJSONL(t, filepath.Join(dir, ".beads"), "jfl")

		// A git that logs its arguments and then runs the real one.
		realGit, err := exec.LookPath("git")
		if err != nil {
			t.Fatal(err)
		}
		shimDir, gitLog := t.TempDir(), filepath.Join(t.TempDir(), "git.log")
		shim := fmt.Sprintf("#!/bin/sh\necho \"$*\" >> \"$GITLOG\"\nexec %q \"$@\"\n", realGit)
		if err := os.WriteFile(filepath.Join(shimDir, "git"), []byte(shim), 0o700); err != nil { //nolint:gosec // G306: a test's executable shim
			t.Fatal(err)
		}
		env := append(envWithout(envWithout(bdEnv(dir), "BD_EVENTS_JOURNAL"), "PATH"),
			"BD_EVENTS_JOURNAL=1",
			"GITLOG="+gitLog,
			"PATH="+shimDir+string(os.PathListSeparator)+os.Getenv("PATH"),
		)
		runBDOut(t, bd, dir, env, "init", "--quiet", "--prefix", "jfl", "--from-jsonl", "--non-interactive", "--skip-hooks", "--skip-agents")

		// initGitRepoAt named the repository's user "Test", and nothing else
		// names an actor here.
		check(t, memoryRecords(t, dir, env), "Test")

		logged, err := os.ReadFile(gitLog)
		if err != nil {
			t.Fatal(err)
		}
		asked := 0
		for _, line := range strings.Split(string(logged), "\n") {
			if line == "config user.name" {
				asked++
			}
		}
		// The command asks once more for itself, so the bar is a count that
		// does not grow with the file: fewer asks than memories.
		if asked == 0 || asked >= 3 {
			t.Errorf("git config user.name ran %d times for 3 memories, want 1 or 2: the actor is resolved once for the load", asked)
		}
	})

	t.Run("automatic import", func(t *testing.T) {
		dir, beadsDir, _ := bdInit(t, bd, "--prefix", "aij", "--skip-hooks", "--skip-agents", "--no-adopt")
		writeJSONL(t, beadsDir, "aij")
		env := append(envWithout(bdEnv(dir), "BD_EVENTS_JOURNAL"), "BD_EVENTS_JOURNAL=1")
		// A command that writes imports the file into the empty database
		// first.
		if stdout, stderr := runBDOut(t, bd, dir, env, "create", "trigger"); !strings.Contains(stdout+stderr, "auto-imported") {
			t.Fatalf("bd create did not import the JSONL file\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
		}
		check(t, memoryRecords(t, dir, env), "auto-import")
	})

	// The automatic import writes by its own transaction and not by the
	// store's import operation, so it has its own comparison to lose: a line
	// whose value is stored already must add nothing there as well. The
	// database is empty of issues and holds two memories when the file
	// arrives, one with the file's value and one with another.
	t.Run("automatic import over stored memories", func(t *testing.T) {
		dir, beadsDir, _ := bdInit(t, bd, "--prefix", "aio", "--skip-hooks", "--skip-agents", "--no-adopt")
		env := append(envWithout(bdEnv(dir), "BD_EVENTS_JOURNAL"), "BD_EVENTS_JOURNAL=1")
		runBDOut(t, bd, dir, env, "remember", "--key", "a", "one", "--actor", "earlier")
		runBDOut(t, bd, dir, env, "remember", "--key", "b", "old", "--actor", "earlier")
		writeJSONL(t, beadsDir, "aio")
		if stdout, stderr := runBDOut(t, bd, dir, env, "create", "trigger"); !strings.Contains(stdout+stderr, "auto-imported") {
			t.Fatalf("bd create did not import the JSONL file\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
		}

		type imported struct{ key, content, previous string }
		const absent = "<absent>"
		str := func(p *string) string {
			if p == nil {
				return absent
			}
			return *p
		}
		var got []imported
		stdout, _ := runBDOut(t, bd, dir, env, "events", "export")
		for _, rec := range decodeEventRecords(t, stdout) {
			if rec.Op != "memory_remember" || rec.Actor != "auto-import" {
				continue
			}
			var payload memoryRecordPayload
			if err := json.Unmarshal(rec.Memory, &payload); err != nil {
				t.Fatalf("seq %d: memory member %q: %v", rec.Seq, rec.Memory, err)
			}
			got = append(got, imported{payload.Key, str(payload.Content), str(payload.Previous)})
		}
		sort.Slice(got, func(i, j int) bool { return got[i].key < got[j].key })
		want := []imported{{"b", "two", "old"}, {"c", "three", absent}}
		if len(got) != len(want) {
			t.Fatalf("the automatic import recorded %+v, want %+v: the line whose value was stored adds no record", got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Errorf("automatic import record %d = %+v, want %+v", i, got[i], want[i])
			}
		}
	})
}

// TestImportMemoryOnAConnectedWorkspaceWritesNothing pins what `bd import`
// does with a memory line on a `bd connect` workspace: it fails at the line,
// on the config write that store has never supported, before anything is
// written. The HTTP store does serve Memories().Remember, and an import sent
// through it left every memory on the server and then failed at its issues.
// The store is tried bare and behind the three decorators a command wraps it
// in when hooks and telemetry are both on, because the check for the HTTP
// store has to see through all of them.
func TestImportMemoryOnAConnectedWorkspaceWritesNothing(t *testing.T) {
	// Telemetry is on by its environment alone, and the hook layer is added
	// for a runner. The environment is cleared first, because a shell that
	// exports OTEL_SDK_DISABLED would keep the telemetry layer off.
	clearTelemetryEnv(t)
	t.Setenv("BD_OTEL_STDOUT", "true")
	decorated := wireStorageDecorators(&httpclient.Store{}, hooks.NewRunner(t.TempDir()), false)
	layers := 0
	for s := decorated; ; layers++ {
		inner, ok := s.(storage.Unwrapper)
		if !ok {
			break
		}
		s = inner.Unwrap()
	}
	if layers != 3 {
		t.Fatalf("the decorated store has %d layers over the HTTP store, want the 3 of a command with hooks and telemetry on", layers)
	}
	for name, connected := range map[string]storage.DoltStorage{
		// A store with no wire: a request it tried to send would panic.
		"bare":      &httpclient.Store{},
		"decorated": decorated,
	} {
		t.Run(name, func(t *testing.T) {
			if _, ok := storage.FindMemoryImporter(connected); ok {
				t.Fatal("the HTTP store has an ImportMemory: decide what a partly failed import leaves on the server before it is used")
			}
			err := importMemory(context.Background(), connected, "key", "value", "importer")
			var unsupported *storage.ErrUnsupported
			if !errors.As(err, &unsupported) || unsupported.Op != "SetConfig" {
				t.Fatalf("importMemory on the HTTP store = %v, want the unsupported SetConfig", err)
			}
		})
	}
}

// importingStore is a store with the import's memory operation, as the
// embedded and the server store are.
type importingStore struct {
	storage.DoltStorage
	lines []string
	err   error // when set, the operation fails with it and writes nothing
}

func (s *importingStore) ImportMemory(_ context.Context, key, content, actor string) (bool, error) {
	if s.err != nil {
		return false, s.err
	}
	s.lines = append(s.lines, key+"="+content+" by "+actor)
	return true, nil
}

// importCountingLayer is a decorator that does work around the operation, as
// the telemetry layer does with its span.
type importCountingLayer struct {
	storage.DoltStorage
	seen int
}

func (l *importCountingLayer) Unwrap() storage.DoltStorage { return l.DoltStorage }

func (l *importCountingLayer) ImportMemory(ctx context.Context, key, content, actor string) (bool, error) {
	l.seen++
	importer, ok := storage.FindMemoryImporter(l.DoltStorage)
	if !ok {
		return false, &storage.ErrUnsupported{Op: "ImportMemory", Backend: "test"}
	}
	return importer.ImportMemory(ctx, key, content, actor)
}

// plainLayer is a decorator that knows nothing of the operation, as the hook
// and the external-dependency layers are.
type plainLayer struct{ storage.DoltStorage }

func (l plainLayer) Unwrap() storage.DoltStorage { return l.DoltStorage }

// TestImportMemoryCallsTheOutermostLayerThatCarriesIt pins that an import
// does not reach past a decorator for the store's operation. It did, by a
// type assertion on storage.UnwrapStore's result, and an imported memory then
// had no telemetry span, where `bd remember` and the config write the import
// made before both have one.
func TestImportMemoryCallsTheOutermostLayerThatCarriesIt(t *testing.T) {
	inner := &importingStore{}
	layer := &importCountingLayer{DoltStorage: plainLayer{inner}}
	if err := importMemory(context.Background(), plainLayer{layer}, "key", "value", "importer"); err != nil {
		t.Fatal(err)
	}
	if layer.seen != 1 || len(inner.lines) != 1 || inner.lines[0] != "key=value by importer" {
		t.Fatalf("the decorator saw %d imports and the store wrote %q, want 1 and the one line: the import passed the decorator by", layer.seen, inner.lines)
	}

	// A decorator that carries the operation over a store without it is no
	// importer: the line goes the way the store's kind decides.
	registered := &registeredStore{}
	layer = &importCountingLayer{DoltStorage: registered}
	if err := importMemory(context.Background(), layer, "key", "value", "importer"); err != nil {
		t.Fatal(err)
	}
	if layer.seen != 0 || len(registered.remembered) != 1 {
		t.Fatalf("over a store without the operation the decorator saw %d imports and Remember %d, want 0 and 1", layer.seen, len(registered.remembered))
	}
}

// registeredStore is a store as backend.Register plugs one in: the engine
// interface with a Memories role, and no ImportMemory, which a store outside
// this module cannot know of.
type registeredStore struct {
	storage.DoltStorage
	raw           []string
	remembered    []memoryops.RememberRequest
	rememberCalls int   // every Remember call, the failed ones included
	memoriesErr   error // when set, Memories() answers it
	rememberErr   error // when set, Remember fails a valid line with it
	configErr     error // when set, the plain config write fails with it and writes nothing
}

func (s *registeredStore) SetConfig(_ context.Context, key, value string) error {
	if s.configErr != nil {
		return s.configErr
	}
	s.raw = append(s.raw, key+"="+value)
	return nil
}

func (s *registeredStore) Memories() (memoryops.Memories, error) {
	if s.memoriesErr != nil {
		return nil, s.memoriesErr
	}
	return &registeredMemories{store: s}, nil
}

type registeredMemories struct {
	memoryops.Memories
	store *registeredStore
}

func (m *registeredMemories) Remember(_ context.Context, request memoryops.RememberRequest) (memoryops.RememberResult, error) {
	m.store.rememberCalls++
	if strings.TrimSpace(request.Content) == "" {
		return memoryops.RememberResult{}, fmt.Errorf("%w: content is empty", memoryops.ErrValidation)
	}
	if m.store.rememberErr != nil {
		return memoryops.RememberResult{}, m.store.rememberErr
	}
	m.store.remembered = append(m.store.remembered, request)
	return memoryops.RememberResult{}, nil
}

// TestImportMemoryOnARegisteredStoreGoesThroughRemember pins what an import
// does on a store that has no import operation and is not the HTTP store: the
// line goes through Memories().Remember with the import's actor, because that
// is the one door such a store records by. With the plain config write there
// the import succeeded and recorded nothing. A line Remember refuses keeps the
// plain write, as the import has always accepted it.
func TestImportMemoryOnARegisteredStoreGoesThroughRemember(t *testing.T) {
	inner := &registeredStore{}
	store := wireStorageDecorators(inner, nil, true)
	ctx := context.Background()

	if err := importMemory(ctx, store, "key", "value", "importer"); err != nil {
		t.Fatal(err)
	}
	if len(inner.raw) != 0 || len(inner.remembered) != 1 {
		t.Fatalf("a memory line made %d plain config writes and %d Remember calls, want 0 and 1", len(inner.raw), len(inner.remembered))
	}
	if got := inner.remembered[0]; got.Key != "key" || got.Content != "value" || got.Actor != "importer" {
		t.Fatalf("Remember got key %q, content %q, actor %q; want key, value, importer", got.Key, got.Content, got.Actor)
	}

	if err := importMemory(ctx, store, "blank", "  ", "importer"); err != nil {
		t.Fatal(err)
	}
	if len(inner.remembered) != 1 || len(inner.raw) != 1 || inner.raw[0] != kvPrefix+memoryPrefix+"blank=  " {
		t.Fatalf("a line Remember refuses made the plain writes %q and %d Remember calls in all, want the one write of the blank line and 1", inner.raw, len(inner.remembered))
	}
}

// TestImportMemoryOnAStoreWithoutAMemoriesRoleWritesPlainly pins what an
// import does on a registered store that leaves the Memories role out, which
// the backend contract allows: its Memories() answers a typed ErrUnsupported,
// and the line gets the plain config write an import made before memories
// were journaled. Returning that error failed the whole import at its first
// memory line, on a store that had imported the same file before.
func TestImportMemoryOnAStoreWithoutAMemoriesRoleWritesPlainly(t *testing.T) {
	for name, refusal := range map[string]error{
		"typed":   &storage.ErrUnsupported{Op: "Memories", Backend: "narrow"},
		"wrapped": fmt.Errorf("narrow backend: %w", &storage.ErrUnsupported{Op: "Memories", Backend: "narrow"}),
	} {
		t.Run(name, func(t *testing.T) {
			inner := &registeredStore{memoriesErr: refusal}
			store := wireStorageDecorators(inner, nil, true)
			if err := importMemory(context.Background(), store, "key", "value", "importer"); err != nil {
				t.Fatalf("importMemory on a store without the Memories role = %v, want the plain write", err)
			}
			if len(inner.remembered) != 0 || len(inner.raw) != 1 || inner.raw[0] != kvPrefix+memoryPrefix+"key=value" {
				t.Fatalf("the line made the plain writes %q and %d Remember calls, want the one plain write and 0", inner.raw, len(inner.remembered))
			}
		})
	}
}

// TestImportMemoryReportsEveryFailedWrite pins that importMemory never loses
// a memory line without a word. A failure of the store's import operation, of
// Memories() or of Remember reaches the caller, and none of them is turned
// into the plain config write, which records nothing. Only two answers mean
// "write it plainly": a Remember that refuses the line as invalid, and a
// Memories() that answers the role is unsupported. A plain write that fails
// reaches the caller from both. A Remember that answers unsupported is not
// one of the two: the backend contract puts that refusal on Memories(), so
// the import fails there, where it wrote the line plainly before memories
// were journaled.
func TestImportMemoryReportsEveryFailedWrite(t *testing.T) {
	ctx := context.Background()
	broken := errors.New("the disk is full")

	t.Run("the import operation", func(t *testing.T) {
		inner := &importingStore{err: broken}
		store := wireStorageDecorators(inner, nil, true)
		if err := importMemory(ctx, store, "key", "value", "importer"); !errors.Is(err, broken) {
			t.Fatalf("importMemory = %v, want the operation's error", err)
		}
	})

	t.Run("Memories", func(t *testing.T) {
		inner := &registeredStore{memoriesErr: broken}
		store := wireStorageDecorators(inner, nil, true)
		if err := importMemory(ctx, store, "key", "value", "importer"); !errors.Is(err, broken) {
			t.Fatalf("importMemory = %v, want the error of Memories()", err)
		}
		if len(inner.raw) != 0 {
			t.Fatalf("a failed Memories() was followed by the plain writes %q, want none: only an unsupported role is", inner.raw)
		}
	})

	t.Run("Remember", func(t *testing.T) {
		inner := &registeredStore{rememberErr: broken}
		store := wireStorageDecorators(inner, nil, true)
		if err := importMemory(ctx, store, "key", "value", "importer"); !errors.Is(err, broken) {
			t.Fatalf("importMemory = %v, want the error of Remember", err)
		}
		if len(inner.raw) != 0 || len(inner.remembered) != 0 {
			t.Fatalf("a failed Remember was followed by the plain writes %q and %d stored lines, want none: only a refusal of the line as invalid is", inner.raw, len(inner.remembered))
		}
	})

	t.Run("an unsupported Remember", func(t *testing.T) {
		inner := &registeredStore{rememberErr: &storage.ErrUnsupported{Op: "Remember", Backend: "narrow"}}
		store := wireStorageDecorators(inner, nil, true)
		err := importMemory(ctx, store, "key", "value", "importer")
		var unsupported *storage.ErrUnsupported
		if !errors.As(err, &unsupported) || unsupported.Op != "Remember" {
			t.Fatalf("importMemory = %v, want the unsupported Remember", err)
		}
		if len(inner.raw) != 0 {
			t.Fatalf("an unsupported Remember was followed by the plain writes %q, want none: only an unsupported Memories() is", inner.raw)
		}
	})

	t.Run("the plain write on a store without the Memories role", func(t *testing.T) {
		inner := &registeredStore{memoriesErr: &storage.ErrUnsupported{Op: "Memories", Backend: "narrow"}, configErr: broken}
		store := wireStorageDecorators(inner, nil, true)
		if err := importMemory(ctx, store, "key", "value", "importer"); !errors.Is(err, broken) {
			t.Fatalf("importMemory = %v, want the error of the plain write", err)
		}
	})

	t.Run("the plain write of a line Remember refuses", func(t *testing.T) {
		inner := &registeredStore{configErr: broken}
		store := wireStorageDecorators(inner, nil, true)
		if err := importMemory(ctx, store, "blank", "  ", "importer"); !errors.Is(err, broken) {
			t.Fatalf("importMemory = %v, want the error of the plain write", err)
		}
		if len(inner.remembered) != 0 {
			t.Fatalf("the refused line was stored by Remember %d times, want 0", len(inner.remembered))
		}
	})
}

// TestImportStopsAtAFailedMemoryLine pins that every loop over a file's
// memory lines stops at the first line importMemory fails and returns that
// line's error, naming its key: the loop of `bd import`, and the JSONL load
// behind `bd init --from-jsonl`, `bd bootstrap` and the automatic import.
// Each file has two memory lines and the store counts its Remember calls, so
// a loop that went on to the second line fails here, and so does one that
// dropped the error. An unsupported Remember stops a loop as any other error
// does: only an unsupported Memories() keeps the plain write.
func TestImportStopsAtAFailedMemoryLine(t *testing.T) {
	ctx := context.Background()
	failures := []struct {
		name string
		err  error
	}{
		{"an untyped error", errors.New("the disk is full")},
		{"an unsupported Remember", &storage.ErrUnsupported{Op: "Remember", Backend: "narrow"}},
	}

	path := filepath.Join(t.TempDir(), "issues.jsonl")
	lines := `{"_type":"memory","key":"a","value":"one"}` + "\n" + `{"_type":"memory","key":"b","value":"two"}` + "\n"
	if err := os.WriteFile(path, []byte(lines), 0o600); err != nil {
		t.Fatal(err)
	}
	// The three doors of the JSONL load. Each answers whether it returned no
	// result beside its error.
	loads := []struct {
		name string
		load func(storage.DoltStorage) (bool, error)
	}{
		{"importFromLocalJSONLFull", func(s storage.DoltStorage) (bool, error) {
			result, err := importFromLocalJSONLFull(ctx, s, path)
			return result == nil, err
		}},
		{"importFromLocalJSONL", func(s storage.DoltStorage) (bool, error) {
			count, err := importFromLocalJSONL(ctx, s, path)
			return count == 0, err
		}},
		{"importFromLocalJSONLConflictSkip", func(s storage.DoltStorage) (bool, error) {
			result, err := importFromLocalJSONLConflictSkip(ctx, s, path)
			return result == nil, err
		}},
	}

	for _, failure := range failures {
		t.Run("bd import, "+failure.name, func(t *testing.T) {
			inner := &registeredStore{rememberErr: failure.err}
			oldStore := store
			store = inner
			t.Cleanup(func() { store = oldStore })
			memories := []memoryRecord{{Type: "memory", Key: "a", Value: "one"}, {Type: "memory", Key: "b", Value: "two"}}
			err := runImportRecordsClassic(ctx, nil, memories, "issues.jsonl")
			if !errors.Is(err, failure.err) || !strings.Contains(err.Error(), `"a"`) {
				t.Fatalf("bd import = %v, want the error of the first memory line, naming its key", err)
			}
			if inner.rememberCalls != 1 || len(inner.raw) != 0 {
				t.Fatalf("bd import made %d Remember calls and the plain writes %q, want 1 and none: the loop stops at the failed line", inner.rememberCalls, inner.raw)
			}
		})

		for _, door := range loads {
			t.Run(door.name+", "+failure.name, func(t *testing.T) {
				inner := &registeredStore{rememberErr: failure.err}
				empty, err := door.load(inner)
				if !errors.Is(err, failure.err) || !empty {
					t.Fatalf("the JSONL load = (no result: %v), %v; want no result and the error of the memory line", empty, err)
				}
				// The load keeps its memory lines in a map, so either line
				// may be the first.
				if !strings.Contains(err.Error(), kvPrefix+memoryPrefix+`a"`) && !strings.Contains(err.Error(), kvPrefix+memoryPrefix+`b"`) {
					t.Fatalf("the JSONL load = %v, want the error to name the failed line's key", err)
				}
				if inner.rememberCalls != 1 || len(inner.raw) != 0 {
					t.Fatalf("the JSONL load made %d Remember calls and the plain writes %q, want 1 and none: the loop stops at the failed line", inner.rememberCalls, inner.raw)
				}
			})
		}
	}
}
