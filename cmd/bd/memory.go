package main

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/steveyegge/beads/internal/config"
	"github.com/steveyegge/beads/internal/memoryapi"
	"github.com/steveyegge/beads/internal/metrics"
	"github.com/steveyegge/beads/internal/remedy"
	"github.com/steveyegge/beads/internal/storage"
	"github.com/steveyegge/beads/internal/storage/kvkeys"
	"github.com/steveyegge/beads/internal/storage/uow"
	"github.com/steveyegge/beads/memoryops"
)

// openMemories hands back the persistent-memory role for whichever route this
// invocation is on, each through its OWN capability accessor — the store's for
// the direct route and the provider's for the proxied one.
//
// directRequirement is the message `ensureDirectMode` reports when a workspace
// is reachable by neither route. It is per-verb because the shipped text names
// the verb.
func openMemories(directRequirement string) (memoryops.Memories, error) {
	if usesProxiedServer() {
		return proxiedMemories()
	}
	if err := ensureDirectMode(directRequirement); err != nil {
		return nil, err
	}
	return store.Memories()
}

// proxiedMemories hands back the guarded persistent-memory surface for this
// invocation's proxied-server provider, through the provider's OWN capability
// accessor — the same two-step proxiedWorkspaceConfig performs.
func proxiedMemories() (memoryops.Memories, error) {
	if uowProvider == nil {
		return nil, errors.New("proxied-server UOW provider not initialized")
	}
	return memoriesFromProvider(uowProvider)
}

// memoriesFromProvider is that accessor step for a provider the caller names.
//
// It takes the provider rather than reading the global one because `bd prime`
// opens a provider SCOPED to its read — prime is in noDbCommands, so the root
// pre-run opens nothing — and one spelling of "ask this provider for the memory
// surface" is the whole point of having an accessor at all.
func memoriesFromProvider(provider uow.UnitOfWorkProvider) (memoryops.Memories, error) {
	src, ok := provider.(uow.MemoriesSource)
	if !ok {
		return nil, fmt.Errorf("proxied-server provider %T does not offer the persistent-memory surface", provider)
	}
	return src.Memories()
}

// noteDirectMemoryWrite marks the invocation as having written, which is what
// the auto-commit epilogue in main.go keys on.
//
// It is DIRECT-ROUTE ONLY, and both halves of that matter. A direct memory
// write lands in the Dolt working set and nothing else commits it, so a verb
// that forgets to call this stores a memory that exists until the process exits
// and then sits uncommitted — visible to the session that wrote it and to
// nothing after. A proxied write already committed inside the role's unit of
// work, so flagging it there would ask the epilogue to commit a second time on
// a route with nothing outstanding.
//
// The RunEs cannot make that distinction themselves: openMemories hides which
// route they are on, which is the point. So the guard lives here, once, the way
// noteDirectConfigWrite does for the settings plane.
func noteDirectMemoryWrite() {
	if !usesProxiedServer() {
		commandDidWrite.Store(true)
	}
}

// memoryPrefix is prepended (after kvPrefix) to all memory keys.
const memoryPrefix = kvkeys.MemoryPrefix

// memoryKeyFlag allows explicit key override for bd remember.
var memoryKeyFlag string

// matchesKnownCommand reports whether insight is a single bare word that
// matches the name or an alias of a top-level bd command. It is used to catch
// `bd remember <subcommand>` mistakes before they become accidental memories.
// Multi-word insights (the normal case) always pass, since they contain
// whitespace and so cannot be a single command token.
func matchesKnownCommand(cmd *cobra.Command, insight string) (string, bool) {
	word := strings.TrimSpace(insight)
	if word == "" || strings.ContainsAny(word, " \t\r\n") {
		return "", false
	}
	for _, c := range cmd.Root().Commands() {
		if strings.EqualFold(c.Name(), word) {
			return c.Name(), true
		}
		for _, alias := range c.Aliases {
			if strings.EqualFold(alias, word) {
				return c.Name(), true
			}
		}
	}
	return "", false
}

// memoryForceFlag is `bd remember --force`: write even when the corpus budget
// would be crossed or the note matches the decline pattern. It only has meaning
// when memories.budget-chars or memories.decline-pattern is set.
var memoryForceFlag bool

// memoryConfigInt reads an integer config key (stubbable for tests), the way
// primeConfigInt does for the prime-side injection caps.
var memoryConfigInt = func(key string) int {
	return config.GetInt(key)
}

// memoryCorpusBudget resolves the memories.budget-chars ceiling. 0 — the
// default — means OFF, and so does a negative value: the budget is opt-in, and
// a nonsense setting must not turn into a refusal the operator never asked for.
func memoryCorpusBudget() int {
	budget := memoryConfigInt("memories.budget-chars")
	if budget < 0 {
		return 0
	}
	return budget
}

// memoryDeclinePatternKey and memoryDeclineReasonKey name the second guard of
// `bd remember`: a workspace sets a pattern, and a note whose content matches
// it is declined with the workspace's own sentence. Both are unset by default.
const (
	memoryDeclinePatternKey = "memories.decline-pattern"
	memoryDeclineReasonKey  = "memories.decline-reason"
)

// memoryDeclinePatternEnv is the variable viper's AutomaticEnv reads
// memories.decline-pattern from. When it is set and not empty it outranks
// every config file, and config.yaml does not show it.
const memoryDeclinePatternEnv = "BD_MEMORIES_DECLINE_PATTERN"

// memoryDeclineMaxShown bounds how many distinct matches a decline line
// quotes, so a note that matches a hundred times still gets one short line.
const memoryDeclineMaxShown = 5

// memoryConfigString reads a string config key (stubbable for tests), the
// string twin of memoryConfigInt.
var memoryConfigString = func(key string) string {
	return config.GetString(key)
}

// memoryDeclineSettings resolves the two decline settings. An empty pattern,
// the default, means the guard is off, whatever the reason holds.
func memoryDeclineSettings() (pattern, reason string) {
	return memoryConfigString(memoryDeclinePatternKey), strings.TrimSpace(memoryConfigString(memoryDeclineReasonKey))
}

// memoryDeclinePatternFromEnv reports whether the pattern in force came from
// memoryDeclinePatternEnv rather than a config file. viper skips an empty
// variable, so only a non-empty one counts.
func memoryDeclinePatternFromEnv() bool {
	return os.Getenv(memoryDeclinePatternEnv) != ""
}

// memoryDeclineHint is the way out a decline refusal offers. A note that
// matched can be reworded. A pattern that does not compile refuses every note,
// so no rewording gets past it: the hint names where the pattern is set
// instead, the environment variable when it came from there and the config
// key otherwise.
func memoryDeclineHint(broken, fromEnv bool) string {
	switch {
	case !broken:
		return "reword the note, or pass --force"
	case fromEnv:
		return "fix or unset " + memoryDeclinePatternEnv + ", or pass --force"
	default:
		return "fix it with bd config set " + memoryDeclinePatternKey + " <pattern>, remove it with bd config unset " + memoryDeclinePatternKey + ", or pass --force"
	}
}

// memoryDeclineMatches lists the distinct matches of re in content, in the
// order they first occur, and how many distinct matches were left off the
// list because it is capped at memoryDeclineMaxShown.
//
// An empty match does not count. It quotes nothing, and a pattern that can
// match the empty string (a stray trailing "|", an optional group, a bare
// anchor) would otherwise decline every note at "". Such a pattern declines
// only where it matches text, so `MUST|NEVER|` behaves as `MUST|NEVER`.
func memoryDeclineMatches(re *regexp.Regexp, content string) (shown []string, more int) {
	seen := map[string]bool{}
	for _, span := range re.FindAllStringIndex(content, -1) {
		if span[0] == span[1] {
			continue
		}
		m := content[span[0]:span[1]]
		if seen[m] {
			continue
		}
		seen[m] = true
		if len(shown) < memoryDeclineMaxShown {
			shown = append(shown, strconv.Quote(m))
		} else {
			more++
		}
	}
	return shown, more
}

// rememberDeclineVerdict is the whole decline decision as one pure function,
// the way rememberBudgetVerdict is for the budget: given the workspace's
// pattern and sentence, the note's content and --force, it answers with the
// line to print (empty = say nothing), whether the write must be refused, and
// whether the pattern is broken, which picks the refusal's hint
// (memoryDeclineHint).
//
// The line can carry text a cloned repository's config.yaml sets: the
// sentence, or a broken pattern, which the regexp error quotes. The caller
// prints it to a terminal through remedy.PrintedText, as HandleError does.
//
// The pattern is a Go regexp matched against the content with case as written.
// Four outcomes:
//   - no pattern set: silent, and the command behaves as it did before the
//     guard existed.
//   - the content does not match: silent.
//   - the content matches, no --force: refuse, quoting what matched and then
//     the workspace's sentence, so the writer learns the rule at the moment
//     it applies.
//   - the content matches with --force: write, and say so, for the same reason
//     a forced budget crossing says so.
//
// A pattern that does not compile is treated as a match of everything: the
// write is refused (or, under --force, reported), because a guard that is
// broken should not pass silently. `bd config set` refuses such a pattern, so
// this is reached only when config.yaml or the environment was edited by hand.
func rememberDeclineVerdict(pattern, reason, content string, force bool) (line string, refuse, broken bool) {
	if pattern == "" {
		return "", false, false
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		if force {
			return fmt.Sprintf("bd remember: %s does not compile (%v) — stored anyway (--force)", memoryDeclinePatternKey, err), false, true
		}
		return fmt.Sprintf("bd remember: %s does not compile (%v) — refused, because the note cannot be checked", memoryDeclinePatternKey, err), true, true
	}
	shown, more := memoryDeclineMatches(re, content)
	if len(shown) == 0 {
		return "", false, false
	}
	matched := strings.Join(shown, ", ")
	if more > 0 {
		matched += fmt.Sprintf(" and %d more", more)
	}
	if force {
		return fmt.Sprintf("bd remember: the note matches %s at %s — stored anyway (--force)", memoryDeclinePatternKey, matched), false, false
	}
	line = fmt.Sprintf("bd remember: declined: the note matches %s at %s", memoryDeclinePatternKey, matched)
	if reason != "" {
		line += ". " + reason
	}
	return line, true, false
}

// memoryCorpusChars sums len(key)+len(content) over a corpus.
//
// The unit is BYTES (Go len), deliberately the same unit prime's
// --max-memory-chars cap counts in, so the two numbers are comparable. They are
// not the same MEASURE: prime counts each entry as it renders it — the key and
// value plus a few bytes of heading or bullet markup per memory, and the
// compact form truncates long values — so a corpus sitting exactly at a budget
// equal to prime.max-memory-chars can still have memories elided at injection.
// A budget meant to keep prime from eliding anything has to sit below that cap.
func memoryCorpusChars(memories map[string]string) int {
	total := 0
	for k, v := range memories {
		total += len(k) + len(v)
	}
	return total
}

// projectedMemoryCorpusChars is that sum AFTER a write of content under key
// would apply. An OVERWRITE replaces the key's old content in the sum instead
// of adding to it — the delta, not the sum — which is what makes editing an
// existing memory possible at all once a corpus is near its ceiling.
func projectedMemoryCorpusChars(existing map[string]string, key, content string) int {
	total := memoryCorpusChars(existing)
	if old, ok := existing[key]; ok {
		total -= len(key) + len(old)
	}
	return total + len(key) + len(content)
}

// memoryBudgetLine renders the ONE stderr line the budget check emits, and
// says whether the write must be refused.
//
// Three outcomes, in order of severity:
//   - over budget, no --force: refuse, naming the override.
//   - over budget with --force: write, but SAY SO — a forced crossing that
//     printed nothing would make the budget invisible exactly when it matters.
//   - at or above 80% of budget and within it: write, warn. That is the whole
//     point of a budget over a tripwire: the warning arrives while there is
//     still room to act on it.
//
// Below 80%, and whenever the budget is off, it returns "" and the command is
// silent — byte-identical to the pre-budget behavior.
//
// The percentage FLOORS within the budget and CEILINGS over it, and the
// rounding is not cosmetic: floor(201*100/200) is 100, and "100%" is exactly
// the at-budget reading this code deliberately ALLOWS — so a floored refusal
// would report the number of the case it is not. Ceiling above the line makes
// every over-budget line read 101% or more, and the split is on the VALUE, not
// on --force, so the same projection never reports two different percentages
// depending on a flag. Both forms are int64 arithmetic, so a large budget
// cannot overflow the comparison.
func memoryBudgetLine(projected, budget int, force bool) (line string, refuse bool) {
	if budget <= 0 {
		return "", false
	}
	pct := int(int64(projected) * 100 / int64(budget))
	if projected > budget {
		pct = int((int64(projected)*100 + int64(budget) - 1) / int64(budget))
	}
	switch {
	case projected > budget && !force:
		return fmt.Sprintf("bd remember: memory corpus would be %d chars, budget is %d (%d%%) — refused; use --force to override", projected, budget, pct), true
	case projected > budget:
		return fmt.Sprintf("bd remember: memory corpus at %d of %d chars (%d%%) — over budget, written anyway (--force)", projected, budget, pct), false
	case int64(projected)*5 >= int64(budget)*4:
		return fmt.Sprintf("bd remember: memory corpus at %d of %d chars (%d%%)", projected, budget, pct), false
	}
	return "", false
}

// rememberBudgetVerdict is the whole budget decision as ONE pure function:
// given the corpus as it stands, the write about to be made, the budget and
// --force, it answers with the line to print (empty = say nothing) and whether
// the write must be refused. The command around it only has to fetch the
// corpus and obey.
//
// Keeping it pure is what lets every branch — off, boundary, overwrite delta,
// force, warn — be pinned by a test that needs neither a database nor cgo.
func rememberBudgetVerdict(existing map[string]string, key, content string, budget int, force bool) (line string, refuse bool) {
	if budget <= 0 {
		return "", false
	}
	return memoryBudgetLine(projectedMemoryCorpusChars(existing, key, content), budget, force)
}

// isBareMemoryKey reports whether a `bd remember` argument is shaped like a
// key rather than like content: one or more runs of lowercase ASCII letters
// and digits, joined by single dots or hyphens. It has no length or segment
// cap, so it accepts every non-empty key memoryapi.DeriveKey mints and also
// the longer and dotted keys an explicit --key stores.
//
// It is a CLI intent decision, not a key rule: --key accepts any string, and
// a key outside this shape (uppercase, an underscore, a space, a doubled or
// trailing separator) is still read with bd recall. Such arguments keep the
// content path, as do the empty and separator-only ones the role refuses.
func isBareMemoryKey(s string) bool {
	if s == "" {
		return false
	}
	atStart := true // at the start of the string or just after a separator
	for i := 0; i < len(s); i++ {
		switch c := s[i]; {
		case 'a' <= c && c <= 'z', '0' <= c && c <= '9':
			atStart = false
		case c == '.' || c == '-':
			if atStart {
				return false
			}
			atStart = true
		default:
			return false
		}
	}
	return !atStart
}

// rememberBareKeyPath implements the desire-path / footgun guard for
// `bd remember <bare-slug>` (no --key): a bare slug naming an EXISTING memory
// is recalled instead of stored; a bare slug naming nothing is refused. The
// caller only invokes it when memoryKeyFlag == "" and the insight is a bare
// key (isBareMemoryKey), having already read that exact key. As in
// printRecallResult, presence is found (row existence), never existing != "":
// a bare slug naming a memory stored as the empty string recalls it.
//
// suggestion, when not empty, is a key holding a memory that the refusal
// should point at (the bare key's derived key); it is named in a separate
// hint, never recalled in the key's place.
func rememberBareKeyPath(key, insight, existing string, found bool, suggestion string) error {
	if found {
		if jsonOutput {
			return outputJSON(map[string]interface{}{
				"key":    key,
				"value":  existing,
				"found":  true,
				"action": "recalled",
			})
		}
		keyArg, keyNote := remedy.CommandArg(runtime.GOOS, key, "<key>")
		fmt.Fprintf(os.Stderr,
			"(recalled %q -- a bare existing key READS. To overwrite: bd remember \"<new content>\" --key %s%s)\n",
			key, keyArg, keyNote)
		fmt.Printf("%s\n", existing)
		return nil
	}
	keyArg, keyNote := remedy.CommandArg(runtime.GOOS, key, "<key>")
	message := fmt.Sprintf(
		"no memory named %q to recall -- and refusing to store a bare key-like token as its own content. "+
			"bd remember WRITES (its positional arg is CONTENT, not a key). "+
			"To browse keys: bd memories. To store it anyway, run: bd remember %q --key %s%s",
		key, insight, keyArg, keyNote)
	if suggestion == "" {
		return HandleErrorRespectJSON("%s", message)
	}
	suggestionArg, suggestionNote := remedy.CommandArg(runtime.GOOS, suggestion, "<key>")
	return HandleErrorWithHintRespectJSON(message, fmt.Sprintf(
		"did you mean %s? A memory exists under that derived key; to read it, run: bd recall %s%s",
		remedy.PrintedWord(suggestion), suggestionArg, suggestionNote))
}

// printRememberResult renders the `bd remember` success output. commitErr is
// the memory commit's failure, if any; the memory is stored either way.
func printRememberResult(verb, key, insight string, commitErr error) error {
	if jsonOutput {
		payload := map[string]interface{}{
			"key":    key,
			"value":  insight,
			"action": strings.ToLower(verb),
		}
		memoryCommitFields(payload, commitErr)
		return outputJSON(payload)
	}
	fmt.Printf("%s [%s]: %s\n", verb, key, truncateMemory(insight, 80))
	return nil
}

// memoryCommitFields tells a `--json` consumer that the write landed but its
// Dolt commit did not, which the exit code no longer says (see the commit
// sites). The fields are added only then, so a committed write's payload keeps
// its shipped shape. dirty_config_keys names the internal keys the kv.* screen
// refused, which is what the user has to commit or revert. commit_indeterminate
// marks an error after which the store cannot say whether the commit landed
// (storage.ErrCommitIndeterminate, such as a connection lost during
// DOLT_COMMIT). committed stays false beside it, so a consumer that reads only
// committed never takes a memory that may be uncommitted for a committed one;
// `bd dolt commit` settles it either way.
func memoryCommitFields(payload map[string]interface{}, commitErr error) {
	if commitErr == nil {
		return
	}
	payload["committed"] = false
	payload["commit_error"] = commitErr.Error()
	if errors.Is(commitErr, storage.ErrCommitIndeterminate) {
		payload["commit_indeterminate"] = true
	}
	var refused *storage.ConfigCommitRefusedError
	if errors.As(commitErr, &refused) {
		payload["dirty_config_keys"] = refused.Keys
	}
}

// printMemoriesResult renders the `bd memories` output.
func printMemoriesResult(memories map[string]string, search string) error {
	if jsonOutput {
		return outputJSON(memories)
	}

	if len(memories) == 0 {
		if search != "" {
			fmt.Printf("No memories matching %q\n", search)
		} else {
			fmt.Println("No memories stored. Use 'bd remember \"insight\"' to add one.")
		}
		return nil
	}

	keys := make([]string, 0, len(memories))
	for k := range memories {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	if search != "" {
		fmt.Printf("Memories matching %q:\n\n", search)
	} else {
		fmt.Printf("Memories (%d):\n\n", len(memories))
	}
	for _, k := range keys {
		v := memories[k]
		fmt.Printf("  %s\n", k)
		fmt.Printf("    %s\n\n", truncateMemory(v, 120))
	}
	return nil
}

// printForgetNotFound renders the `bd forget` missing-key output (including
// the SilentExit contract).
func printForgetNotFound(key string) error {
	if jsonOutput {
		if jerr := outputJSON(map[string]string{
			"key":   key,
			"found": "false",
		}); jerr != nil {
			return jerr
		}
		return SilentExit()
	}
	fmt.Fprintf(os.Stderr, "No memory with key %q\n", key)
	return SilentExit()
}

// printForgetResult renders the `bd forget` success output. commitErr is as
// for printRememberResult.
func printForgetResult(key, existing string, commitErr error) error {
	if jsonOutput {
		payload := map[string]interface{}{
			"key":     key,
			"deleted": "true",
		}
		memoryCommitFields(payload, commitErr)
		return outputJSON(payload)
	}
	fmt.Printf("Forgot [%s]: %s\n", key, truncateMemory(existing, 80))
	return nil
}

// printRecallResult renders the `bd recall` output (including the not-found
// SilentExit contract). Presence comes from found — ROW EXISTENCE, per the
// role's RecallResult.Found — never from value != "": a memory stored as the
// empty string is found and recalls as "", and only an absent key is a miss.
func printRecallResult(key, value string, found bool) error {
	if jsonOutput {
		if jerr := outputJSON(map[string]interface{}{
			"key":   key,
			"value": value,
			"found": found,
		}); jerr != nil {
			return jerr
		}
		if !found {
			return SilentExit()
		}
		return nil
	}
	if !found {
		fmt.Fprintf(os.Stderr, "No memory with key %q\n", key)
		return SilentExit()
	}
	fmt.Printf("%s\n", value)
	return nil
}

// rememberCmd stores a memory.
var rememberCmd = &cobra.Command{
	Use:   `remember "<insight>"`,
	Short: "Store a persistent memory",
	Long: `Store a memory that persists across sessions and account rotations.

Memories are injected at prime time (bd prime) so you have them
in every session without manual loading.

The positional arg is the memory CONTENT (the key is auto-generated from it
unless --key is given). As a convenience, if the arg is a bare key naming an
existing memory, it is RECALLED instead of stored (same as 'bd recall');
a bare key naming nothing is refused. Use --key to store slug-like content.

Corpus budget (opt-in, off by default): set the memories.budget-chars config
key to a byte ceiling for the whole memory corpus (sum of len(key)+len(content)).
A write that would cross it is refused, and --force overrides; a write that
lands at or above 80% of the budget warns. With the key unset nothing changes.
bd prime's --max-memory-chars also counts bytes, but of each memory as
injected, formatting included, so a budget equal to that cap does not
guarantee prime injects every memory; set the budget below it for that.

Decline pattern (opt-in, off by default): set the memories.decline-pattern
config key to a Go regular expression, and optionally memories.decline-reason
to one sentence. A note whose content matches the pattern is refused with the
matched text and that sentence, and --force overrides. The match is on the
content only, with case as written. With the pattern unset nothing changes.

Examples:
  bd remember "always run tests with -race flag"
  bd remember "Dolt phantom DBs hide in three places" --key dolt-phantoms
  bd remember "auth module uses JWT not sessions" --key auth-jwt
  bd remember dolt-phantoms        # bare existing key: reads it (= bd recall)`,
	GroupID:       "setup",
	Args:          cobra.ExactArgs(1),
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		CheckReadonly("remember") // also covers the migration freeze check (dc-6jaq)

		evt := metrics.NewCommandEvent("remember")
		defer func() {
			if c := metrics.Global(); c != nil {
				c.CloseEventAndAdd(evt)
			}
		}()

		insight := args[0]

		// Guard against a subcommand-like first argument being silently stored
		// as memory content. `bd remember` is a leaf command, so a mistaken
		// `bd remember recall` (or any bare bd command name) would otherwise
		// store the word "recall" as a memory instead of doing what the user
		// intended (GH#4401). A genuine insight is a phrase, so only a single
		// bare word that matches a known command is treated as suspect, and an
		// explicit --key signals deliberate intent and bypasses the guard.
		//
		// It stays at the FRONT DOOR and stays FIRST: it reads the cobra command
		// tree, which no role can see, and it must answer before any storage is
		// opened so that `bd remember list` in a directory with no workspace
		// still says "looks like a command".
		if memoryKeyFlag == "" {
			if name, ok := matchesKnownCommand(cmd, insight); ok {
				return HandleErrorWithHintRespectJSON(
					fmt.Sprintf("%q looks like a command, not something to remember", insight),
					fmt.Sprintf("Did you mean 'bd %s'? To store %q as a memory anyway, give it an explicit key: bd remember %q --key <key>", name, insight, insight),
				)
			}
		}

		memories, err := openMemories("remember requires direct database access")
		if err != nil {
			return HandleError("%v", err)
		}

		// Desire path + footgun guard: `bd remember <x>` is a WRITE whose positional arg is
		// the CONTENT, not a key -- but "remember X" reads as a getter in English, so agents
		// routinely type `bd remember some-key` meaning "do you remember X?". The tell-tale of
		// a mistyped read is content shaped like a key (isBareMemoryKey: a lowercase slug);
		// real prose insights never are. When that happens and no explicit --key was given:
		//   - the key EXISTS  -> pave the desire path: recall it instead of writing
		//   - no such key     -> refuse; storing a key-like token as its own content would
		//                        create a junk memory that hides the mistake
		// Passing --key states write intent and bypasses both branches.
		//
		// It stays ABOVE the role because it decides WHETHER TO WRITE AT ALL, and
		// because it exists to disambiguate English: an HTTP POST is not ambiguous
		// and must not inherit it. The read below is a plain Recall, so this whole
		// branch touches nothing.
		//
		// The read is of the argument ITSELF, never of its derivation (GH#7275).
		// The old test, DeriveKey(insight) == insight, missed every key the
		// derivation changes -- more than eight segments, over 60 bytes, a dot --
		// and sent those reads on to Remember, which stored the key as content
		// under the derived key and overwrote whatever memory was there.
		if memoryKeyFlag == "" && isBareMemoryKey(insight) {
			recalled, err := memories.Recall(rootCtx, memoryops.RecallRequest{Key: insight})
			if err != nil {
				return HandleErrorRespectJSON("recalling memory: %v", err)
			}
			// On a miss the derived key is read for a SUGGESTION only: its
			// memory answers a different question, so the refusal names the
			// key and never its content.
			var suggestion string
			if derived := memoryapi.DeriveKey(insight); !recalled.Found && derived != "" && derived != insight {
				alt, err := memories.Recall(rootCtx, memoryops.RecallRequest{Key: derived})
				if err != nil {
					return HandleErrorRespectJSON("recalling memory: %v", err)
				}
				if alt.Found {
					suggestion = derived
				}
			}
			return rememberBareKeyPath(insight, insight, recalled.Value, recalled.Found, suggestion)
		}

		// Corpus budget (memories.budget-chars, OPT-IN, 0 = off). The
		// wheelhouse-side tripwire only REPORTS the corpus size, so the corpus
		// re-trips red every few days and nothing ever stops the write that
		// crossed the line. This is the stop.
		//
		// It sits here, between the read-shaped branches above and the write
		// below, because it is the last thing that can decide NOT to write —
		// and above the role because a budget is a front-door policy, not a
		// property of the memory plane (an HTTP POST must not inherit it).
		//
		// When the budget is off the whole block is skipped: no extra List, no
		// output, nothing. Behavior is then byte-identical to the pre-budget
		// command, which is what TestRememberBudgetVerdictOffIsSilent and the embedded
		// budget_off_is_silent case pin.
		//
		// The key an overwrite is credited against is ResolveKey's, the one
		// rule every Remember implementation lands a write under, so it cannot
		// drift from the store's key. A write ResolveKey refuses (empty
		// content, a whitespace-only --key, content that derives no key) skips
		// the budget: Remember refuses it below with its own validation
		// sentence, and a refused write crosses nothing.
		budgetKey, budgetKeyErr := memoryapi.ResolveKey(memoryKeyFlag, insight)
		var budgetLine string

		// Decline pattern (memories.decline-pattern, opt-in, unset = off). It
		// is a front-door policy like the budget and sits beside it for the
		// same reasons, and before it because a declined note needs no read
		// of the corpus. With the pattern unset the block prints nothing and
		// reads nothing, which TestRememberDeclineVerdictOffIsSilent and the
		// embedded decline_off_is_silent case pin. A write ResolveKey refuses
		// skips it, as it skips the budget, so that refusal keeps its own
		// sentence.
		var declineLine string
		if pattern, reason := memoryDeclineSettings(); pattern != "" && budgetKeyErr == nil {
			line, refuse, broken := rememberDeclineVerdict(pattern, reason, insight, memoryForceFlag)
			if refuse {
				// Said once, on one stream, as the budget refusal is. Unlike
				// the budget line, this one can repeat text a cloned
				// repository's config.yaml sets, so the terminal route
				// spells it through remedy.PrintedText, as HandleError does:
				// an escape or carriage return in it would otherwise redraw
				// the line and the hint the user reads. The JSON encoder
				// escapes control characters itself.
				hint := memoryDeclineHint(broken, memoryDeclinePatternFromEnv())
				if jsonOutput {
					jsonStdoutError(line, hint)
				} else {
					fmt.Fprintln(os.Stderr, remedy.PrintedText(line))
					fmt.Fprintf(os.Stderr, "Hint: %s\n", remedy.PrintedText(hint))
				}
				return SilentExit()
			}
			declineLine = line
		}
		if budget := memoryCorpusBudget(); budget > 0 && budgetKeyErr == nil {
			// ADVISORY, not atomic: this List and the Remember below are
			// separate transactions, so two concurrent writers can both measure
			// a corpus inside the budget and both land, leaving it over. The
			// budget is a guardrail against a corpus drifting past its ceiling
			// one deliberate write at a time, not a hard limit — no locking.
			corpus, err := memories.List(rootCtx, memoryops.ListRequest{})
			if err != nil {
				return HandleErrorRespectJSON("reading the memory corpus for the budget check: %v", err)
			}
			line, refuse := rememberBudgetVerdict(corpus.Memories, budgetKey, insight, budget, memoryForceFlag)
			if refuse {
				// The budget line IS the refusal sentence, so it prints as
				// itself: routing it through HandleError would prefix it with
				// "Error: " and reword text agents will match on.
				//
				// It is said ONCE, on exactly one stream, the way
				// HandleErrorWithHintRespectJSON does it: --json gets only the
				// machine-readable envelope on stdout (printing the prose to
				// stderr as well would make the same refusal arrive twice),
				// and every other route gets the bare sentence on stderr,
				// where it can never corrupt structured output. Both routes
				// carry the same hint, so a terminal user is offered the same
				// ways out as a JSON consumer.
				const hint = "raise memories.budget-chars, forget a memory, or pass --force"
				if jsonOutput {
					jsonStdoutError(line, hint)
				} else {
					fmt.Fprintln(os.Stderr, line)
					fmt.Fprintf(os.Stderr, "Hint: %s\n", hint)
				}
				return SilentExit()
			}
			// Not a refusal: the write happens first and the line reports the
			// corpus that now exists, so no line ever describes a write that
			// did not land.
			budgetLine = line
		}

		result, err := memories.Remember(rootCtx, memoryops.RememberRequest{Key: memoryKeyFlag, Content: insight})
		if err != nil {
			// The role's two refusals ARE this command's shipped sentences —
			// "memory content cannot be empty" and "could not generate key from
			// content; use --key to specify one" — so they print as themselves.
			// Wrapping would reword output an agent may be matching on into
			// "storing memory: validation failed: ..." to say the same thing.
			if errors.Is(err, memoryops.ErrValidation) {
				return HandleErrorRespectJSON("%s", strings.TrimPrefix(err.Error(), memoryops.ErrValidation.Error()+": "))
			}
			return HandleErrorRespectJSON("storing memory: %v", err)
		}
		noteDirectMemoryWrite()
		// The memory is stored by now, so a commit the kv.* screen refuses (a
		// dirty internal key such as `bd rename-prefix` leaves) or that fails
		// is a warning, not the command's failure: exit 1 would report a write
		// that landed as one that did not. v1.0.1 (#3052) warned and carried on
		// the same way; --json gets the same news in memoryCommitFields.
		commitErr := commitMemoryWrite(rootCtx, store, "remember")
		if commitErr != nil {
			WarnError("%v", commitErr)
		}

		if declineLine != "" {
			fmt.Fprintln(os.Stderr, remedy.PrintedText(declineLine))
		}
		if budgetLine != "" {
			fmt.Fprintln(os.Stderr, budgetLine)
		}

		// Remembered versus Updated is Replaced, observed in the SAME
		// transaction as the write. The shipped code read the row first and
		// described a moment that had already passed.
		verb := "Remembered"
		if result.Replaced {
			verb = "Updated"
		}
		return printRememberResult(verb, result.Key, result.Value, commitErr)
	},
}

// memoriesCmd lists and searches memories.
var memoriesCmd = &cobra.Command{
	Use:   "memories [search]",
	Short: "List or search persistent memories",
	Long: `List all memories, or search by keyword.

Examples:
  bd memories              # list all memories
  bd memories dolt         # search for memories about dolt
  bd memories "race flag"  # search for a phrase`,
	GroupID:       "setup",
	Args:          cobra.MaximumNArgs(1),
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		evt := metrics.NewCommandEvent("memories")
		defer func() {
			if c := metrics.Global(); c != nil {
				c.CloseEventAndAdd(evt)
			}
		}()

		var search string
		if len(args) > 0 {
			search = args[0]
		}

		memories, err := openMemories("memories requires direct database access")
		if err != nil {
			return HandleError("%v", err)
		}
		// The term goes to the role RAW. Case folding is List's, so the two
		// routes cannot come to disagree about what matches — which is the
		// whole reason the filter moved down.
		result, err := memories.List(rootCtx, memoryops.ListRequest{Search: search})
		if err != nil {
			return HandleErrorRespectJSON("listing memories: %v", err)
		}

		// The ECHO, on the other hand, has always been lowercased: `bd memories
		// FOO` prints `No memories matching "foo"`. It is a wart — a front door
		// should say back what the user typed — but it is shipped output, and
		// this commit is a convergence, not a change. Fixing it is a one-liner
		// with its own test, like truncateMemory's rune splitting.
		return printMemoriesResult(result.Memories, strings.ToLower(search))
	},
}

// forgetCmd removes a memory.
var forgetCmd = &cobra.Command{
	Use:   "forget <key>",
	Short: "Remove a persistent memory",
	Long: `Remove a memory by its key.

Use 'bd memories' to see available keys.

Examples:
  bd forget dolt-phantoms
  bd forget auth-jwt`,
	GroupID:       "setup",
	Args:          cobra.ExactArgs(1),
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		CheckReadonly("forget")

		evt := metrics.NewCommandEvent("forget")
		defer func() {
			if c := metrics.Global(); c != nil {
				c.CloseEventAndAdd(evt)
			}
		}()

		memories, err := openMemories("forget requires direct database access")
		if err != nil {
			return HandleError("%v", err)
		}
		// No pre-read here, deliberately: the value printed below is the one
		// the role's transaction actually deleted, not the one an earlier read
		// happened to see.
		result, err := memories.Forget(rootCtx, memoryops.ForgetRequest{Key: args[0]})
		if err != nil {
			return HandleErrorRespectJSON("forgetting memory: %v", err)
		}
		if !result.Found {
			return printForgetNotFound(result.Key)
		}
		noteDirectMemoryWrite()
		// As for remember: the delete landed, so a refused or failed commit
		// warns and the command still succeeds.
		commitErr := commitMemoryWrite(rootCtx, store, "forget")
		if commitErr != nil {
			WarnError("%v", commitErr)
		}

		return printForgetResult(result.Key, result.Value, commitErr)
	},
}

// recallCmd retrieves a specific memory by key.
var recallCmd = &cobra.Command{
	Use:   "recall <key>",
	Short: "Retrieve a specific memory",
	Long: `Retrieve the full content of a memory by its key.

Examples:
  bd recall dolt-phantoms
  bd recall auth-jwt`,
	GroupID:       "setup",
	Args:          cobra.ExactArgs(1),
	SilenceUsage:  true,
	SilenceErrors: true,
	RunE: func(cmd *cobra.Command, args []string) error {
		evt := metrics.NewCommandEvent("recall")
		defer func() {
			if c := metrics.Global(); c != nil {
				c.CloseEventAndAdd(evt)
			}
		}()

		memories, err := openMemories("recall requires direct database access")
		if err != nil {
			return HandleError("%v", err)
		}
		result, err := memories.Recall(rootCtx, memoryops.RecallRequest{Key: args[0]})
		if err != nil {
			return HandleErrorRespectJSON("recalling memory: %v", err)
		}

		return printRecallResult(result.Key, result.Value, result.Found)
	},
}

// truncateMemory shortens a string to maxLen for display.
func truncateMemory(s string, maxLen int) string {
	// Replace newlines with spaces for single-line display
	s = strings.ReplaceAll(s, "\n", " ")
	return truncate(s, maxLen)
}

func init() {
	rememberCmd.Flags().StringVar(&memoryKeyFlag, "key", "", "Explicit key for the memory (auto-generated from content if not set). If a memory with this key already exists, it will be updated in place")
	rememberCmd.Flags().BoolVar(&memoryForceFlag, "force", false, "Store even when the write would cross the memories.budget-chars corpus budget or the note matches memories.decline-pattern (no effect when neither is set)")

	rootCmd.AddCommand(rememberCmd)
	rootCmd.AddCommand(memoriesCmd)
	rootCmd.AddCommand(forgetCmd)
	rootCmd.AddCommand(recallCmd)
}
