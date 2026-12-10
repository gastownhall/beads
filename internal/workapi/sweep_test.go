package workapi

import (
	"errors"
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/steveyegge/beads/internal/types"
	"github.com/steveyegge/beads/issueops"
)

// The DATABASE-FREE half of issueops.Sweeper: what a request means, which
// candidates survive the recheck, and what counts as a citation. The
// conformance contract asserts what only a real backend can show.

func TestValidateSweepRequestRequiresATier(t *testing.T) {
	for _, test := range []struct {
		name string
		tier issueops.SweepTier
	}{
		{"unset", ""},
		{"unrecognized", issueops.SweepTier("wisps")},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := ValidateSweepRequest(issueops.SweepRequest{Tier: test.tier, IDPattern: "*"})
			if !errors.Is(err, issueops.ErrValidation) {
				t.Fatalf("ValidateSweepRequest(tier=%q) error = %v, want ErrValidation", test.tier, err)
			}
		})
	}
}

// TestValidateSweepRequestGatesTheDurableTier is the safety invariant Q9 moved
// below the front doors: an unfiltered DURABLE sweep is a refusal, and the
// same request on the ephemeral tier is not.
func TestValidateSweepRequestGatesTheDurableTier(t *testing.T) {
	cutoff := time.Now()
	for _, test := range []struct {
		name    string
		request issueops.SweepRequest
		refused bool
	}{
		{"durable, no filter", issueops.SweepRequest{Tier: issueops.SweepDurable}, true},
		{"durable, cutoff", issueops.SweepRequest{Tier: issueops.SweepDurable, ClosedBefore: &cutoff}, false},
		{"durable, pattern", issueops.SweepRequest{Tier: issueops.SweepDurable, IDPattern: "*"}, false},
		// The deliberate keystroke the refusal points at: "*" is how a caller
		// says "everything closed" on purpose.
		{"durable, star", issueops.SweepRequest{Tier: issueops.SweepDurable, IDPattern: "*"}, false},
		{"ephemeral, no filter", issueops.SweepRequest{Tier: issueops.SweepEphemeral}, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			err := ValidateSweepRequest(test.request)
			if got := errors.Is(err, issueops.ErrValidation); got != test.refused {
				t.Fatalf("ValidateSweepRequest() error = %v, want refused=%v", err, test.refused)
			}
		})
	}
}

// TestValidateSweepRequestRefusesAMalformedPattern pins the defect fix: both
// front doors used to discard filepath.Match's error, so a bad glob reported
// "nothing matched" on a command whose job is to delete what it matched.
func TestValidateSweepRequestRefusesAMalformedPattern(t *testing.T) {
	err := ValidateSweepRequest(issueops.SweepRequest{Tier: issueops.SweepDurable, IDPattern: "[bad"})
	if !errors.Is(err, issueops.ErrValidation) {
		t.Fatalf("ValidateSweepRequest(pattern=%q) error = %v, want ErrValidation", "[bad", err)
	}
	if !strings.Contains(err.Error(), "[bad") {
		t.Fatalf("refusal %q does not quote the pattern the caller sent", err)
	}
}

func TestBuildSweepCandidateFilterSelectsOneClosedTier(t *testing.T) {
	cutoff := time.Date(2026, 4, 26, 18, 30, 18, 0, time.UTC)
	for _, test := range []struct {
		tier      issueops.SweepTier
		ephemeral bool
	}{
		{issueops.SweepEphemeral, true},
		{issueops.SweepDurable, false},
	} {
		t.Run(string(test.tier), func(t *testing.T) {
			filter := BuildSweepCandidateFilter(issueops.SweepRequest{Tier: test.tier, ClosedBefore: &cutoff})
			if filter.Status == nil || *filter.Status != types.StatusClosed {
				t.Fatalf("filter.Status = %v, want closed", filter.Status)
			}
			if filter.EphemeralTier == nil || *filter.EphemeralTier != test.ephemeral {
				t.Fatalf("filter.EphemeralTier = %v, want %v", filter.EphemeralTier, test.ephemeral)
			}
			// The tier field replaces the raw flag on purpose: an Ephemeral
			// filter would (a) miss typed wisps minted without the flag and
			// (b) route the candidate search to the wisps plane alone, hiding
			// legacy typed wisps in the issues table.
			if filter.Ephemeral != nil {
				t.Fatalf("filter.Ephemeral = %v, want nil — the sweep selects by tier, not the raw flag", filter.Ephemeral)
			}
			if filter.ClosedBefore == nil || !filter.ClosedBefore.Equal(cutoff) {
				t.Fatalf("filter.ClosedBefore = %v, want %v", filter.ClosedBefore, cutoff)
			}
		})
	}
}

// TestBuildSweepCandidateFilterCopiesTheCutoff pins the no-mutation promise on
// the one pointer the request carries.
func TestBuildSweepCandidateFilterCopiesTheCutoff(t *testing.T) {
	cutoff := time.Date(2026, 4, 26, 18, 30, 18, 0, time.UTC)
	filter := BuildSweepCandidateFilter(issueops.SweepRequest{Tier: issueops.SweepDurable, ClosedBefore: &cutoff})
	if filter.ClosedBefore == &cutoff {
		t.Fatal("filter shares the caller's *time.Time; a builder must not hand back an alias of a request field")
	}
}

// TestFilterSweepCandidatesRechecksClosedAtCutoff is the recheck's own table,
// moved here from cmd/bd when the role took it below both front doors.
func TestFilterSweepCandidatesRechecksClosedAtCutoff(t *testing.T) {
	cutoff := time.Date(2026, 3, 27, 20, 1, 44, 0, time.UTC)
	oldClosedAt := cutoff.Add(-time.Second)
	recentClosedAt := cutoff.Add(time.Second)

	candidates := []*types.Issue{
		{ID: "old-closed", Status: types.StatusClosed, ClosedAt: &oldClosedAt},
		{ID: "recent-closed", Status: types.StatusClosed, ClosedAt: &recentClosedAt},
		{ID: "missing-closed-at", Status: types.StatusClosed},
		{ID: "open-with-old-closed-at", Status: types.StatusOpen, ClosedAt: &oldClosedAt},
		{ID: "pinned-old", Status: types.StatusClosed, ClosedAt: &oldClosedAt, Pinned: true},
		nil,
	}

	filtered, skips := FilterSweepCandidates(candidates, "", &cutoff, ProtectedLabels{})

	if len(filtered) != 1 || filtered[0].ID != "old-closed" {
		t.Fatalf("filtered IDs = %v, want only old-closed", sweepCandidateIDs(filtered))
	}
	for _, check := range []struct {
		name string
		got  int
	}{
		{"Pinned", skips.Pinned},
		{"ClosedAtOrAfterCutoff", skips.ClosedAtOrAfterCutoff},
		{"UnknownClosedAt", skips.UnknownClosedAt},
		{"NotClosed", skips.NotClosed},
		{"Unreadable", skips.Unreadable},
	} {
		if check.got != 1 {
			t.Errorf("skips.%s = %d, want 1", check.name, check.got)
		}
	}
}

func TestFilterSweepCandidatesWithoutCutoffStillRequiresClosedAt(t *testing.T) {
	closedAt := time.Date(2026, 4, 26, 18, 30, 18, 0, time.UTC)
	candidates := []*types.Issue{
		{ID: "closed", Status: types.StatusClosed, ClosedAt: &closedAt},
		{ID: "closed-missing-time", Status: types.StatusClosed},
	}

	filtered, skips := FilterSweepCandidates(candidates, "", nil, ProtectedLabels{})

	if len(filtered) != 1 || filtered[0].ID != "closed" {
		t.Fatalf("filtered IDs = %v, want only closed", sweepCandidateIDs(filtered))
	}
	if skips.UnknownClosedAt != 1 {
		t.Fatalf("skips.UnknownClosedAt = %d, want 1", skips.UnknownClosedAt)
	}
	if skips.ClosedAtOrAfterCutoff != 0 {
		t.Fatalf("skips.ClosedAtOrAfterCutoff = %d, want 0 without a cutoff", skips.ClosedAtOrAfterCutoff)
	}
}

// TestFilterSweepCandidatesNarrowsByPatternBeforeProtecting pins the ORDER
// issueops.Sweeper.Sweep states: a pinned row the pattern excluded is not
// counted as protected, because it was never a candidate.
func TestFilterSweepCandidatesNarrowsByPatternBeforeProtecting(t *testing.T) {
	closedAt := time.Date(2026, 4, 26, 18, 30, 18, 0, time.UTC)
	candidates := []*types.Issue{
		{ID: "keep-1", Status: types.StatusClosed, ClosedAt: &closedAt},
		{ID: "keep-pinned", Status: types.StatusClosed, ClosedAt: &closedAt, Pinned: true},
		{ID: "other-pinned", Status: types.StatusClosed, ClosedAt: &closedAt, Pinned: true},
	}

	filtered, skips := FilterSweepCandidates(candidates, "keep-*", nil, ProtectedLabels{})

	if len(filtered) != 1 || filtered[0].ID != "keep-1" {
		t.Fatalf("filtered IDs = %v, want only keep-1", sweepCandidateIDs(filtered))
	}
	if skips.Pinned != 1 {
		t.Fatalf("skips.Pinned = %d, want 1 — only the pinned row the pattern ADMITTED is a protection", skips.Pinned)
	}
}

func TestMatchesSweepPatternAdmitsEverythingWhenEmpty(t *testing.T) {
	if !MatchesSweepPattern("", "anything-at-all") {
		t.Fatal("an empty pattern must admit every id")
	}
	if MatchesSweepPattern("[bad", "anything") {
		t.Fatal("a malformed pattern must not match; ValidateSweepRequest is what refuses it")
	}
}

// TestNotDoneStatusesForSweepIncludesActiveCustomStatuses is the clause
// issueops.SweepRequest.ProtectReferenced calls required rather than
// best-effort: a workspace's own active status has to protect what it cites.
func TestNotDoneStatusesForSweepIncludesActiveCustomStatuses(t *testing.T) {
	statuses := NotDoneStatusesForSweep([]types.CustomStatus{
		{Name: "reviewing", Category: types.CategoryActive},
		{Name: "shipped", Category: types.CategoryDone},
	})
	found := map[types.Status]bool{}
	for _, s := range statuses {
		found[s] = true
	}
	if !found["reviewing"] {
		t.Error("an active custom status must be scanned for citations")
	}
	if found["shipped"] {
		t.Error("a done custom status must not be scanned: it is not a live bead")
	}
	if !found[types.StatusOpen] || !found[types.StatusInProgress] {
		t.Error("the built-in active statuses must always be scanned")
	}
}

func TestCandidateIDMatcherWordBoundaries(t *testing.T) {
	candidates := map[string]bool{
		"be-ref-001":   true,
		"be-ref-001.1": true,
		"be-ref-002":   true,
	}
	matcher := NewCandidateIDMatcher(candidates)

	found := make(map[string]bool)
	matcher.FindAll("see (be-ref-001), be-ref-001.1 and xbe-ref-002 but not be-ref-002x", found)

	if !found["be-ref-001"] {
		t.Fatal("expected be-ref-001 to match at punctuation boundaries")
	}
	if !found["be-ref-001.1"] {
		t.Fatal("expected be-ref-001.1 to match at punctuation boundaries")
	}
	if found["be-ref-002"] {
		t.Fatal("did not expect be-ref-002 to match inside word boundaries")
	}
}

// TestPartitionSweepReferencedBoundsTheSample pins the published cap: the
// sample is at most issueops.SweepReferencedSampleLimit long while the COUNT
// is the whole protected set, so a caller can tell a truncated sample from a
// complete one.
func TestPartitionSweepReferencedBoundsTheSample(t *testing.T) {
	const protected = issueops.SweepReferencedSampleLimit + 25
	candidates := make([]*types.Issue, 0, protected+1)
	referenced := make(map[string]bool, protected)
	for i := 0; i < protected; i++ {
		id := fmt.Sprintf("be-ref-%03d", i)
		candidates = append(candidates, &types.Issue{ID: id})
		referenced[id] = true
	}
	candidates = append(candidates, &types.Issue{ID: "be-free"})

	kept, count, sample := PartitionSweepReferenced(candidates, referenced)

	if len(kept) != 1 || kept[0].ID != "be-free" {
		t.Fatalf("kept = %v, want only the uncited candidate", sweepCandidateIDs(kept))
	}
	if count != protected {
		t.Fatalf("referenced count = %d, want %d — the COUNT is the whole set", count, protected)
	}
	if len(sample) != issueops.SweepReferencedSampleLimit {
		t.Fatalf("sample length = %d, want the published cap %d", len(sample), issueops.SweepReferencedSampleLimit)
	}
	if sample[0] != "be-ref-000" {
		t.Fatalf("sample[0] = %q, want the first candidate — the sample keeps candidate order", sample[0])
	}
}

// TestCandidateIDMatcherLargeFixture is the NFR-02 budget from be-5sn, moved
// here with the scan itself: 10K bodies of ~5KB each, matched against 100
// candidates, in under five seconds. It is written against the MATCHER,
// because the store round trips it used to include measured the fixture.
func TestCandidateIDMatcherLargeFixture(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping large fixture bench")
	}

	const (
		bodyCount          = 10_000
		candidateCount     = 100
		seededRefCount     = 20
		bodyPadding        = 5_000 // bytes of filler per bead
		maxDurationSeconds = 5
	)

	candidates := make(map[string]bool, candidateCount)
	for i := 0; i < candidateCount; i++ {
		candidates[fmt.Sprintf("be-ref-%03d", i)] = true
	}

	seeded := make([]string, seededRefCount)
	i := 0
	for id := range candidates {
		if i >= seededRefCount {
			break
		}
		seeded[i] = id
		i++
	}

	// Padding text that does NOT contain any candidate ID substring.
	pad := strings.Repeat("x", bodyPadding)

	bodies := make([]string, bodyCount)
	seededIdx := 0
	for j := 0; j < bodyCount; j++ {
		bodies[j] = pad
		if seededIdx < seededRefCount && j%500 == 0 {
			bodies[j] = fmt.Sprintf("%s %s %s", pad[:100], seeded[seededIdx], pad[100:])
			seededIdx++
		}
	}

	matcher := NewCandidateIDMatcher(candidates)
	found := make(map[string]bool)
	start := time.Now()
	for _, body := range bodies {
		matcher.FindAll(body, found)
	}
	elapsed := time.Since(start)

	// The race detector adds multi-x overhead that invalidates a wall-clock
	// budget, so only enforce the bound in non-race builds. The correctness
	// assertions below still run under -race.
	if !raceEnabled && elapsed > maxDurationSeconds*time.Second {
		t.Errorf("scan took %v; must complete in <%ds on a %d-body fixture", elapsed, maxDurationSeconds, bodyCount)
	}

	if len(found) != seededIdx {
		t.Errorf("expected %d referenced IDs, got %d", seededIdx, len(found))
	}
	for _, id := range seeded[:seededIdx] {
		if !found[id] {
			t.Errorf("expected %s to be in the reference set but it was not", id)
		}
	}
}

func sweepCandidateIDs(issues []*types.Issue) []string {
	ids := make([]string, len(issues))
	for i, issue := range issues {
		ids[i] = issue.ID
	}
	return ids
}

func TestValidateSweepRequestGatesTheWispsPlane(t *testing.T) {
	cutoff := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := ValidateSweepRequest(issueops.SweepRequest{Tier: issueops.SweepWispsPlane}); !errors.Is(err, issueops.ErrValidation) {
		t.Fatalf("unfiltered wisps-plane sweep error = %v, want ErrValidation: it reaches no-history (durable-tier) rows", err)
	}
	for _, req := range []issueops.SweepRequest{
		{Tier: issueops.SweepWispsPlane, ClosedBefore: &cutoff},
		{Tier: issueops.SweepWispsPlane, IDPattern: "*"},
	} {
		if err := ValidateSweepRequest(req); err != nil {
			t.Errorf("ValidateSweepRequest(%+v) = %v, want nil", req, err)
		}
	}
}

func TestBuildSweepCandidateFilterForTheWispsPlaneHasNoTierConstraint(t *testing.T) {
	cutoff := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	req := issueops.SweepRequest{Tier: issueops.SweepWispsPlane, ClosedBefore: &cutoff}
	if !SweepSearchesWispsPlaneOnly(req) {
		t.Fatal("SweepSearchesWispsPlaneOnly(wisps-plane) = false; the plane IS the selection")
	}
	filter := BuildSweepCandidateFilter(req)
	if filter.Status == nil || *filter.Status != types.StatusClosed {
		t.Fatalf("Status = %v, want closed", filter.Status)
	}
	if filter.EphemeralTier != nil || filter.Ephemeral != nil {
		t.Fatalf("wisps-plane filter carries a flag constraint (EphemeralTier=%v, Ephemeral=%v); "+
			"that would drop no-history rows", filter.EphemeralTier, filter.Ephemeral)
	}
	if filter.ClosedBefore == nil || !filter.ClosedBefore.Equal(cutoff) || filter.ClosedBefore == &cutoff {
		t.Fatalf("ClosedBefore = %v, want a copy of %v", filter.ClosedBefore, cutoff)
	}
	for _, tier := range []issueops.SweepTier{issueops.SweepEphemeral, issueops.SweepDurable} {
		if SweepSearchesWispsPlaneOnly(issueops.SweepRequest{Tier: tier}) {
			t.Errorf("SweepSearchesWispsPlaneOnly(%s) = true; tier queries merge both planes", tier)
		}
	}
}

func TestSweepLiveDependentsCountOnlyProtectingEdgesFromLiveSources(t *testing.T) {
	dep := func(source, target string, typ types.DependencyType) *types.Dependency {
		return &types.Dependency{IssueID: source, DependsOnID: target, Type: typ}
	}
	incoming := map[string][]*types.Dependency{
		"root":    {dep("step-open", "root", types.DepParentChild), dep("step-done", "root", types.DepParentChild)},
		"tracked": {dep("convoy", "tracked", types.DepTracks)},
		"gate":    {dep("waiter", "gate", types.DepBlocks)},
		"linked":  {dep("reader", "linked", types.DepRelated)},
		"orphan":  {dep("step-done", "orphan", types.DepParentChild), nil},
	}

	sources := SweepLiveDependentSources(incoming)
	if want := []string{"convoy", "step-done", "step-open", "waiter"}; strings.Join(sources, ",") != strings.Join(want, ",") {
		t.Fatalf("SweepLiveDependentSources = %v, want %v (sorted, protecting edges only)", sources, want)
	}

	live := map[string]bool{"step-open": true, "convoy": true, "waiter": true, "reader": true}
	protected := SweepLiveDependentTargets(incoming, live)
	for _, id := range []string{"root", "tracked", "gate"} {
		if !protected[id] {
			t.Errorf("%s not protected; a live source depends on it through a protecting edge", id)
		}
	}
	for _, id := range []string{"linked", "orphan"} {
		if protected[id] {
			t.Errorf("%s protected; its only live source is a non-protecting edge or none is live", id)
		}
	}

	candidates := []*types.Issue{{ID: "root"}, {ID: "linked"}, {ID: "tracked"}, {ID: "orphan"}}
	kept, count := PartitionSweepLiveDependents(candidates, protected)
	if count != 2 || len(kept) != 2 || kept[0].ID != "linked" || kept[1].ID != "orphan" {
		t.Fatalf("PartitionSweepLiveDependents = %d kept %v, count %d; want [linked orphan] and 2", len(kept), kept, count)
	}
}

func TestSweepLiveDependentTargetsPropagatesThroughProtectedCandidates(t *testing.T) {
	dep := func(source, target string) *types.Dependency {
		return &types.Dependency{IssueID: source, DependsOnID: target, Type: types.DepParentChild}
	}
	incoming := map[string][]*types.Dependency{
		"root":    {dep("middle", "root")},
		"middle":  {dep("leaf", "middle")},
		"cycle-a": {dep("cycle-b", "cycle-a")},
		"cycle-b": {dep("cycle-a", "cycle-b")},
	}

	protected := SweepLiveDependentTargets(incoming, map[string]bool{"leaf": true})
	for _, id := range []string{"middle", "root"} {
		if !protected[id] {
			t.Errorf("%s not protected; it is transitively depended on by a live source", id)
		}
	}
	for _, id := range []string{"cycle-a", "cycle-b"} {
		if protected[id] {
			t.Errorf("%s protected without a live path into its closed cycle", id)
		}
	}
}

func TestValidateSweepRequestRefusesANegativeLimit(t *testing.T) {
	err := ValidateSweepRequest(issueops.SweepRequest{Tier: issueops.SweepEphemeral, Limit: -1})
	if !errors.Is(err, issueops.ErrValidation) {
		t.Fatalf("negative Limit error = %v, want ErrValidation", err)
	}
	if err := ValidateSweepRequest(issueops.SweepRequest{Tier: issueops.SweepEphemeral, Limit: 0}); err != nil {
		t.Fatalf("zero Limit (no cap) error = %v, want nil", err)
	}
}

func TestLimitSweepCandidatesTakesTheOldestClosedFirst(t *testing.T) {
	at := func(day int) *time.Time {
		ts := time.Date(2026, 1, day, 0, 0, 0, 0, time.UTC)
		return &ts
	}
	candidates := []*types.Issue{
		{ID: "c", ClosedAt: at(3)},
		{ID: "b2", ClosedAt: at(1)},
		{ID: "a", ClosedAt: at(2)},
		{ID: "b1", ClosedAt: at(1)},
	}

	kept, remaining := LimitSweepCandidates(candidates, 3)
	var got []string
	for _, issue := range kept {
		got = append(got, issue.ID)
	}
	if strings.Join(got, ",") != "b1,b2,a" || remaining != 1 {
		t.Fatalf("LimitSweepCandidates(3) = %v, remaining %d; want [b1 b2 a] (closed_at, then id) and 1", got, remaining)
	}
	if candidates[0].ID != "c" {
		t.Fatal("LimitSweepCandidates reordered the caller's slice")
	}
	for _, limit := range []int{0, 4, 10} {
		if kept, remaining := LimitSweepCandidates(candidates, limit); len(kept) != 4 || remaining != 0 {
			t.Errorf("LimitSweepCandidates(%d) kept %d, remaining %d; want all 4 and 0", limit, len(kept), remaining)
		}
	}
}

// TestRetainedTypesFromSettingParsesBothForms pins the two spellings the
// types.retained setting takes — the JSON array `bd config set` writes for
// list keys and the legacy comma-separated form — and that an unset value
// retains nothing.
func TestRetainedTypesFromSettingParsesBothForms(t *testing.T) {
	for _, test := range []struct {
		name  string
		value string
		want  []string
	}{
		{"unset", "", nil},
		{"blank", "   ", nil},
		{"csv", "op, fact ,,op", []string{"op", "fact"}},
		{"json", `["op"," fact ",""]`, []string{"op", "fact"}},
		{"unknown names are kept", "not-a-registered-type", []string{"not-a-registered-type"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := RetainedTypesFromSetting(test.value)
			if len(got) != len(test.want) {
				t.Fatalf("RetainedTypesFromSetting(%q) = %v, want %v", test.value, got, test.want)
			}
			for _, name := range test.want {
				if !got[name] {
					t.Errorf("RetainedTypesFromSetting(%q) = %v, missing %q", test.value, got, name)
				}
			}
		})
	}
}

// TestRetainedTypesFromSettingCanonicalizes pins the one canonicalizing read
// of types.retained: each stored name protects itself, its canonical form under
// both alias tables, and its lower-case form when that is a built-in type. So
// a value an older server, an older client or `bd sql` stored with an alias or
// a case variant still protects the type rows actually carry, and a custom
// type is matched verbatim. A name the write check would refuse (`[op]`,
// `"op"`, `op fact`) also protects each fragment of it, read the same way, so
// a value stored past that check still protects what it names. The want sets
// are exact: the read may over-protect by these forms and by nothing else.
func TestRetainedTypesFromSettingCanonicalizes(t *testing.T) {
	for _, test := range []struct {
		name  string
		value string
		want  []string
	}{
		{"a built-in matches itself", "chore", []string{"chore"}},
		{"the Normalize alias table", "feat", []string{"feat", "feature"}},
		{"an alias in another case", "Feat", []string{"Feat", "feature"}},
		{"an alias only Normalize knows", "investigation", []string{"investigation", "spike"}},
		{"an alias only NormalizeIssueType knows", "mol", []string{"mol", "molecule"}},
		{"the other one", "MR", []string{"MR", "merge-request"}},
		{"the tables agree", "adr", []string{"adr", "decision"}},
		{"a built-in in another case", "Chore", []string{"Chore", "chore"}},
		{"upper case", "TASK", []string{"TASK", "task"}},
		{"the event built-in", "Event", []string{"Event", "event"}},
		{"a custom type is verbatim", "op", []string{"op"}},
		{"a mixed-case custom type is verbatim", "OpRecord", []string{"OpRecord"}},
		{"the union of every name", `["op","feat","Bug"]`, []string{"op", "feat", "feature", "Bug", "bug"}},
		{"the comma form unions too", "fact, mol", []string{"fact", "mol", "molecule"}},
		{"a bracketed name protects the name inside", "[op]", []string{"[op]", "op"}},
		{"a quoted name protects the name inside", `"op"`, []string{`"op"`, "op"}},
		{"a spaced name protects each word", "op fact", []string{"op fact", "op", "fact"}},
		{"a truncated JSON array protects its names", `["op","fact"`, []string{`["op"`, "op", `"fact"`, "fact"}},
		{"a fragment is read canonically too", "[Feat]", []string{"[Feat]", "Feat", "feature"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			got := RetainedTypesFromSetting(test.value)
			want := make(map[string]bool, len(test.want))
			for _, name := range test.want {
				want[name] = true
			}
			if !maps.Equal(got, want) {
				t.Errorf("RetainedTypesFromSetting(%q) = %v, want %v", test.value, got, want)
			}
		})
	}
}

// TestPartitionSweepRetainedTypesMatchesTheCanonicalRead pins that the
// partition matches rows against the canonical read rather than the stored
// spelling: a stored `feat` or `Chore` holds back the `feature` and `chore`
// rows bd actually writes.
func TestPartitionSweepRetainedTypesMatchesTheCanonicalRead(t *testing.T) {
	feature := &types.Issue{ID: "bd-f", IssueType: types.TypeFeature}
	chore := &types.Issue{ID: "bd-c", IssueType: types.TypeChore}
	task := &types.Issue{ID: "bd-t", IssueType: types.TypeTask}
	kept, held := PartitionSweepRetainedTypes([]*types.Issue{feature, chore, task}, RetainedTypesFromSetting("feat,Chore"))
	if held != 2 || len(kept) != 1 || kept[0] != task {
		t.Errorf("PartitionSweepRetainedTypes(feat,Chore) kept %v, held %d; want only %s kept and 2 held", kept, held, task.ID)
	}
}

// TestPartitionSweepRetainedTypes is the option C partition: a candidate of a
// retained type is held back and counted. A retaining sweep never calls it —
// the bodies skip the read under RetainIDs — so it has no RetainIDs input.
func TestPartitionSweepRetainedTypes(t *testing.T) {
	op := &types.Issue{ID: "be-op", IssueType: types.IssueType("op")}
	task := &types.Issue{ID: "be-task", IssueType: types.TypeTask}
	fact := &types.Issue{ID: "be-fact", IssueType: types.IssueType("fact")}
	candidates := []*types.Issue{op, task, fact}

	for _, test := range []struct {
		name     string
		retained map[string]bool
		wantKept []string
		wantHeld int
	}{
		{"nothing retained", nil, []string{"be-op", "be-task", "be-fact"}, 0},
		{"retained types are held back", map[string]bool{"op": true, "fact": true}, []string{"be-task"}, 2},
		{"an unknown name matches nothing", map[string]bool{"never-registered": true}, []string{"be-op", "be-task", "be-fact"}, 0},
	} {
		t.Run(test.name, func(t *testing.T) {
			kept, held := PartitionSweepRetainedTypes(candidates, test.retained)
			if held != test.wantHeld {
				t.Errorf("held = %d, want %d", held, test.wantHeld)
			}
			var got []string
			for _, issue := range kept {
				got = append(got, issue.ID)
			}
			if strings.Join(got, ",") != strings.Join(test.wantKept, ",") {
				t.Errorf("kept = %v, want %v (candidate order preserved)", got, test.wantKept)
			}
		})
	}
	if len(candidates) != 3 || candidates[0] != op {
		t.Errorf("PartitionSweepRetainedTypes reordered or truncated its input: %v", candidates)
	}
}

// TestFilterSweepCandidatesHoldsBackProtectedLabels is the labels.protected
// half of the recheck, on the same terms the retained-type partition and the
// pinned flag hold rows back: a closed, old-enough candidate carrying one of
// the setting's labels is kept out and counted, whatever the request narrows
// by — and the empty set (an unset setting) keeps it deletable, exactly as
// before the mechanism existed (PR #8747).
func TestFilterSweepCandidatesHoldsBackProtectedLabels(t *testing.T) {
	cutoff := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	oldClosedAt := cutoff.Add(-24 * time.Hour)
	protected := ProtectedLabelsFromSetting(`["gt:merge-request"]`)

	candidates := []*types.Issue{
		{ID: "labeled-old", Status: types.StatusClosed, ClosedAt: &oldClosedAt, Labels: []string{"gt:merge-request"}},
		{ID: "pinned-labeled", Status: types.StatusClosed, ClosedAt: &oldClosedAt, Pinned: true, Labels: []string{"gt:merge-request"}},
		{ID: "labeled-open", Status: types.StatusOpen, Labels: []string{"gt:merge-request"}},
		{ID: "plain-old", Status: types.StatusClosed, ClosedAt: &oldClosedAt},
	}

	filtered, skips := FilterSweepCandidates(candidates, "", &cutoff, protected)

	if len(filtered) != 1 || filtered[0].ID != "plain-old" {
		t.Fatalf("filtered IDs = %v, want only plain-old", sweepCandidateIDs(filtered))
	}
	if skips.ProtectedLabel != 2 {
		t.Errorf("skips.ProtectedLabel = %d, want 2 (labeled-old and labeled-open; the label decides before the closed_at recheck)", skips.ProtectedLabel)
	}
	// Pinned decides before the label, so the pinned-and-labeled row counts as
	// Pinned, never both.
	if skips.Pinned != 1 {
		t.Errorf("skips.Pinned = %d, want 1", skips.Pinned)
	}
	if skips.NotClosed != 0 {
		t.Errorf("skips.NotClosed = %d, want 0 (labeled-open was counted as ProtectedLabel)", skips.NotClosed)
	}

	// The unset setting keeps the labeled row deletable.
	filtered, skips = FilterSweepCandidates(candidates, "", &cutoff, ProtectedLabels{})
	if len(filtered) != 2 || filtered[0].ID != "labeled-old" || filtered[1].ID != "plain-old" {
		t.Fatalf("filtered IDs (unset setting) = %v, want labeled-old and plain-old", sweepCandidateIDs(filtered))
	}
	if skips.ProtectedLabel != 0 || skips.NotClosed != 1 {
		t.Errorf("skips (unset setting) = protected %d, not_closed %d; want 0 and 1 (the open row counts as not closed again)", skips.ProtectedLabel, skips.NotClosed)
	}
}
