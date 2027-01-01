package scripts_test

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The historical-upgrade corpus runs as //tests/migration's per-release
// targets. Their release list and their pinned inputs live in Bazel files;
// scripts/migration-test/lib/versions.sh stays the reviewed definition of the
// corpus. These checks keep the two equal, so a release added to the corpus
// gets a target and a pinned binary, and a target never runs a binary whose
// digest differs from the one the harness would have verified.

// bashArray returns the elements of `declare -ar NAME=( ... )` in versions.sh.
func bashArray(t *testing.T, src, name string) []string {
	t.Helper()
	m := regexp.MustCompile(`(?s)declare -ar ` + name + `=\((.*?)\)`).FindStringSubmatch(src)
	if m == nil {
		t.Fatalf("versions.sh has no array %s", name)
	}
	return regexp.MustCompile(`"([^"]+)"`).FindAllString(m[1], -1)
}

// bashScalar returns the value of `readonly NAME="..."` in versions.sh.
func bashScalar(t *testing.T, src, name string) string {
	t.Helper()
	m := regexp.MustCompile(`(?m)^readonly ` + name + `="([^"]*)"$`).FindStringSubmatch(src)
	if m == nil {
		t.Fatalf("versions.sh has no scalar %s", name)
	}
	return m[1]
}

// starlarkList returns the string elements of `NAME = [ ... ]` in a BUILD file.
func starlarkList(t *testing.T, src, name string) []string {
	t.Helper()
	m := regexp.MustCompile(`(?s)\n` + name + ` = \[(.*?)\]`).FindStringSubmatch(src)
	if m == nil {
		t.Fatalf("tests/migration/BUILD.bazel has no list %s", name)
	}
	var out []string
	for _, q := range regexp.MustCompile(`"([^"]+)"`).FindAllStringSubmatch(m[1], -1) {
		out = append(out, q[1])
	}
	return out
}

func unquote(items []string) []string {
	out := make([]string, len(items))
	for i, s := range items {
		out[i] = strings.Trim(s, `"`)
	}
	return out
}

func sortedSet(items ...[]string) []string {
	var out []string
	for _, list := range items {
		out = append(out, list...)
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func TestMigrationCorpusBazelTargetsMatchVersionsSh(t *testing.T) {
	root := sourceRepoRoot(t)
	versions := readPolicyFile(t, root, "scripts/migration-test/lib/versions.sh")
	build := readPolicyFile(t, root, "tests/migration/BUILD.bazel")

	sqlite := []string{
		bashScalar(t, versions, "SOURCE_TAG_SQLITE_VERSION"),
		bashScalar(t, versions, "PRE_CANONICAL_SQLITE_VERSION"),
		bashScalar(t, versions, "CLASSIC_SQLITE_VERSION"),
		bashScalar(t, versions, "CONFIGURED_SQLITE_VERSION"),
	}
	server := unquote(bashArray(t, versions, "HISTORICAL_DOLT_VERSIONS"))
	embedded := unquote(bashArray(t, versions, "EMBEDDED_DOLT_VERSIONS"))
	wisp := unquote(bashArray(t, versions, "WISP_PLANE_VERSIONS"))

	if got, want := sortedSet(starlarkList(t, build, "_CORPUS")), sortedSet(sqlite, server, embedded); !slices.Equal(got, want) {
		t.Errorf("tests/migration _CORPUS = %v, want versions.sh's corpus %v", got, want)
	}
	if got, want := sortedSet(starlarkList(t, build, "_DOLT_RUNTIME")), sortedSet(server, wisp); !slices.Equal(got, want) {
		t.Errorf("tests/migration _DOLT_RUNTIME = %v, want HISTORICAL_DOLT_VERSIONS + WISP_PLANE_VERSIONS %v", got, want)
	}
	if got, want := sortedSet(starlarkList(t, build, "_SERVER_DOLT")), sortedSet(server); !slices.Equal(got, want) {
		t.Errorf("tests/migration _SERVER_DOLT = %v, want HISTORICAL_DOLT_VERSIONS %v", got, want)
	}
	if m := regexp.MustCompile(`(?m)^_SOURCE_TAG = "([^"]+)"$`).FindStringSubmatch(build); m == nil || m[1] != sqlite[0] {
		t.Errorf("tests/migration _SOURCE_TAG = %v, want SOURCE_TAG_SQLITE_VERSION %s", m, sqlite[0])
	}
	if !strings.Contains(build, `"github.com/steveyegge/beads `+sqlite[0]+` `+bashScalar(t, versions, "SOURCE_TAG_SQLITE_GO_TOOLCHAIN")+`"`) {
		t.Errorf("tests/migration:bd_source_tag does not build %s@%s with %s",
			bashScalar(t, versions, "SOURCE_TAG_SQLITE_MODULE"), sqlite[0], bashScalar(t, versions, "SOURCE_TAG_SQLITE_GO_TOOLCHAIN"))
	}
}

var (
	stableReleaseRE = regexp.MustCompile(`^v(\d{1,9})\.(\d{1,9})\.(\d{1,9})$`)
	shellCommentRE  = regexp.MustCompile(`(?m)(^|\s)#.*$`)
)

// newestLinuxReleases returns the count highest stable versions in the release
// catalog that have a linux/amd64 asset, highest first. Versions compare as
// numbers, so v1.10.0 is newer than v1.9.0.
func newestLinuxReleases(catalogJSON string, count int) ([]string, error) {
	var catalog struct {
		Versions []struct {
			Version       string `json:"version"`
			GithubRelease *struct {
				Asset *struct{} `json:"linux_amd64_asset"`
			} `json:"github_release"`
		} `json:"versions"`
	}
	if err := json.Unmarshal([]byte(catalogJSON), &catalog); err != nil {
		return nil, err
	}
	var releases []string
	for _, v := range catalog.Versions {
		if stableReleaseRE.MatchString(v.Version) && v.GithubRelease != nil && v.GithubRelease.Asset != nil {
			releases = append(releases, v.Version)
		}
	}
	if len(releases) < count {
		return nil, fmt.Errorf("release catalog has %d stable releases with a linux/amd64 asset, want at least %d", len(releases), count)
	}
	numbers := func(version string) []int {
		var out []int
		for _, part := range stableReleaseRE.FindStringSubmatch(version)[1:] {
			n, _ := strconv.Atoi(part) // stableReleaseRE admits only short digit runs
			out = append(out, n)
		}
		return out
	}
	slices.SortFunc(releases, func(a, b string) int { return slices.Compare(numbers(b), numbers(a)) })
	return releases[:count], nil
}

// wispOracleCannotRead reports whether the wisp-plane lane's external Dolt
// cannot read a store the release's binary created: Dolt v2.1.8 cannot read
// one from bd v1.4.1 or v1.4.2 (GH#8965). The exception names that oracle and
// those two releases only, so a later release, or a new oracle pin, has to be
// in WISP_PLANE_VERSIONS again.
func wispOracleCannotRead(oracle, release string) bool {
	return oracle == "v2.1.8" && (release == "v1.4.1" || release == "v1.4.2")
}

// corpusReleaseGaps reports which of the two newest releases each in-place
// upgrade list in versions.sh lacks. Two, because the release stability gate
// upgrades from N-1 and N-2 (engdocs/RELEASE-STABILITY-GATE.md). The wisp-plane
// list may lack a release its oracle cannot read.
func corpusReleaseGaps(t *testing.T, catalogJSON, versions string) []string {
	t.Helper()
	newest, err := newestLinuxReleases(catalogJSON, 2)
	if err != nil {
		t.Fatal(err)
	}
	// bashArray reads every quoted string, and a commented-out release is not
	// in the list.
	versions = shellCommentRE.ReplaceAllString(versions, "")
	oracle := bashScalar(t, versions, "DOLT_TEST_RUNTIME_VERSION")
	var gaps []string
	for _, list := range []string{"EMBEDDED_DOLT_VERSIONS", "WISP_PLANE_VERSIONS"} {
		have := unquote(bashArray(t, versions, list))
		for _, release := range newest {
			if list == "WISP_PLANE_VERSIONS" && wispOracleCannotRead(oracle, release) {
				continue
			}
			if !slices.Contains(have, release) {
				gaps = append(gaps, list+" lacks "+release)
			}
		}
	}
	return gaps
}

// The other checks here only keep versions.sh and the Bazel lists equal, so a
// release missing from both passes them (GH#8396). This one cannot see a
// release the catalog does not record yet; adding it there is a step in
// RELEASING.md's release checklist.
func TestMigrationCorpusCoversNewestReleases(t *testing.T) {
	root := sourceRepoRoot(t)
	catalog := readPolicyFile(t, root, "scripts/migration-test/release-catalog.json")
	versions := readPolicyFile(t, root, "scripts/migration-test/lib/versions.sh")
	for _, gap := range corpusReleaseGaps(t, catalog, versions) {
		t.Errorf("versions.sh %s, one of the two newest linux/amd64 releases in release-catalog.json: add it to that list, pin its linux/amd64 asset and digest, and add it to the matching list in tests/migration/BUILD.bazel. The wisp-plane lane also needs an oracle that can read the release (GH#8965)", gap)
	}
}

// syntheticVersionsSh is the part of versions.sh that corpusReleaseGaps reads.
func syntheticVersionsSh(oracle, embedded, wisp string) string {
	return "readonly DOLT_TEST_RUNTIME_VERSION=\"" + oracle + "\"\n" +
		"declare -ar EMBEDDED_DOLT_VERSIONS=(" + embedded + ")\n" +
		"declare -ar WISP_PLANE_VERSIONS=(" + wisp + ")\n"
}

func TestMigrationCorpusNewestReleaseSelection(t *testing.T) {
	// In string order v1.9.0 sorts above v1.10.0. The last three entries must
	// not count: no asset, no GitHub release, not a stable version.
	const catalog = `{"versions": [
		{"version": "v1.2.0", "github_release": {"linux_amd64_asset": {}}},
		{"version": "v1.9.0", "github_release": {"linux_amd64_asset": {}}},
		{"version": "v1.10.0", "github_release": {"linux_amd64_asset": {}}},
		{"version": "v1.11.0", "github_release": {}},
		{"version": "v1.12.0"},
		{"version": "v1.13.0-rc.1", "github_release": {"linux_amd64_asset": {}}}
	]}`
	for _, tc := range []struct {
		name, embedded, wisp string
		want                 []string
	}{
		{name: "both newest in both lists", embedded: `"v1.9.0" "v1.10.0"`, wisp: `"v1.9.0" "v1.10.0"`},
		{
			name: "newest missing from both lists", embedded: `"v1.2.0" "v1.9.0"`, wisp: `"v1.2.0" "v1.9.0"`,
			want: []string{"EMBEDDED_DOLT_VERSIONS lacks v1.10.0", "WISP_PLANE_VERSIONS lacks v1.10.0"},
		},
		{
			name: "second newest missing from the embedded list", embedded: `"v1.10.0"`, wisp: `"v1.9.0" "v1.10.0"`,
			want: []string{"EMBEDDED_DOLT_VERSIONS lacks v1.9.0"},
		},
		{
			name: "newest missing from the wisp list", embedded: `"v1.9.0" "v1.10.0"`, wisp: `"v1.9.0"`,
			want: []string{"WISP_PLANE_VERSIONS lacks v1.10.0"},
		},
		{
			name: "commented-out entry", embedded: "\n\"v1.9.0\"\n# \"v1.10.0\" (flaky)\n", wisp: `"v1.9.0" "v1.10.0"`,
			want: []string{"EMBEDDED_DOLT_VERSIONS lacks v1.10.0"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			versions := syntheticVersionsSh("v2.1.8", tc.embedded, tc.wisp)
			if got := corpusReleaseGaps(t, catalog, versions); !slices.Equal(got, tc.want) {
				t.Errorf("gaps = %q, want %q", got, tc.want)
			}
		})
	}
	if got, err := newestLinuxReleases(`{"versions": [{"version": "v1.0.0", "github_release": {"linux_amd64_asset": {}}}]}`, 2); err == nil {
		t.Errorf("a catalog with one eligible release returned %q, want an error", got)
	}
}

func TestMigrationCorpusWispOracleException(t *testing.T) {
	const entry = `{"version": %q, "github_release": {"linux_amd64_asset": {}}}`
	for _, tc := range []struct {
		name, oracle, older, newer, embedded, wisp string
		want                                       []string
	}{
		{
			name: "unreadable releases may be absent from the wisp list", oracle: "v2.1.8",
			older: "v1.4.1", newer: "v1.4.2", embedded: `"v1.4.1" "v1.4.2"`, wisp: `"v1.3.4"`,
		},
		{
			name: "the embedded list still needs them", oracle: "v2.1.8",
			older: "v1.4.1", newer: "v1.4.2", embedded: `"v1.3.4"`, wisp: `"v1.3.4"`,
			want: []string{"EMBEDDED_DOLT_VERSIONS lacks v1.4.2", "EMBEDDED_DOLT_VERSIONS lacks v1.4.1"},
		},
		{
			name: "a new oracle pin ends the exception", oracle: "v2.6.0",
			older: "v1.4.1", newer: "v1.4.2", embedded: `"v1.4.1" "v1.4.2"`, wisp: `"v1.3.4"`,
			want: []string{"WISP_PLANE_VERSIONS lacks v1.4.2", "WISP_PLANE_VERSIONS lacks v1.4.1"},
		},
		{
			name: "a later patch release is not exempt", oracle: "v2.1.8",
			older: "v1.4.2", newer: "v1.4.3", embedded: `"v1.4.2" "v1.4.3"`, wisp: `"v1.3.4"`,
			want: []string{"WISP_PLANE_VERSIONS lacks v1.4.3"},
		},
		{
			name: "a later minor release is not exempt", oracle: "v2.1.8",
			older: "v1.4.2", newer: "v1.5.0", embedded: `"v1.4.2" "v1.5.0"`, wisp: `"v1.3.4"`,
			want: []string{"WISP_PLANE_VERSIONS lacks v1.5.0"},
		},
		{
			name: "earlier releases are not exempt", oracle: "v2.1.8",
			older: "v1.3.4", newer: "v1.4.0", embedded: `"v1.3.4" "v1.4.0"`, wisp: `"v1.3.3"`,
			want: []string{"WISP_PLANE_VERSIONS lacks v1.4.0", "WISP_PLANE_VERSIONS lacks v1.3.4"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			catalog := fmt.Sprintf(`{"versions": [`+entry+`, `+entry+`]}`, tc.older, tc.newer)
			versions := syntheticVersionsSh(tc.oracle, tc.embedded, tc.wisp)
			if got := corpusReleaseGaps(t, catalog, versions); !slices.Equal(got, tc.want) {
				t.Errorf("gaps = %q, want %q", got, tc.want)
			}
		})
	}
}

// Every pinned release a target runs is the archive lib/binary.sh would have
// downloaded and verified: the catalog's linux/amd64 digest (what
// @bd_releases checks) equals STRICT_RELEASE_SHA256.
func TestMigrationCorpusCatalogDigestsMatchStrictPins(t *testing.T) {
	root := sourceRepoRoot(t)
	versions := readPolicyFile(t, root, "scripts/migration-test/lib/versions.sh")
	var catalog struct {
		Versions []struct {
			Version       string `json:"version"`
			GithubRelease *struct {
				Asset *struct {
					Name   string `json:"name"`
					Digest string `json:"digest"`
				} `json:"linux_amd64_asset"`
			} `json:"github_release"`
			SourceZip struct {
				SHA256 string `json:"sha256"`
			} `json:"source_zip"`
		} `json:"versions"`
	}
	if err := json.Unmarshal([]byte(readPolicyFile(t, root, "scripts/migration-test/release-catalog.json")), &catalog); err != nil {
		t.Fatal(err)
	}
	digests, sourceZips := map[string]string{}, map[string]string{}
	for _, v := range catalog.Versions {
		sourceZips[v.Version] = v.SourceZip.SHA256
		if v.GithubRelease != nil && v.GithubRelease.Asset != nil {
			digests[v.Version] = strings.TrimPrefix(v.GithubRelease.Asset.Digest, "sha256:")
		}
	}
	pins := regexp.MustCompile(`\["(v[^|"]+)\|linux\|amd64"\]="([0-9a-f]{64})"`).FindAllStringSubmatch(versions, -1)
	if len(pins) == 0 {
		t.Fatal("versions.sh has no linux/amd64 STRICT_RELEASE_SHA256 pins")
	}
	for _, p := range pins {
		if got := digests[p[1]]; got != p[2] {
			t.Errorf("%s: catalog linux_amd64 digest %q, versions.sh STRICT_RELEASE_SHA256 %q", p[1], got, p[2])
		}
	}

	// The source-tag build's own module zip is the catalog's source_zip.
	var lock struct {
		Module  string `json:"module"`
		Version string `json:"version"`
		Modules []struct {
			Path      string `json:"path"`
			Version   string `json:"version"`
			ZipSHA256 string `json:"zip_sha256"`
		} `json:"modules"`
	}
	if err := json.Unmarshal([]byte(readPolicyFile(t, root, "tests/migration/source_tag_modules.json")), &lock); err != nil {
		t.Fatal(err)
	}
	if want := bashScalar(t, versions, "SOURCE_TAG_SQLITE_VERSION"); lock.Version != want || lock.Module != bashScalar(t, versions, "SOURCE_TAG_SQLITE_MODULE") {
		t.Errorf("source_tag_modules.json pins %s@%s, want %s@%s", lock.Module, lock.Version, bashScalar(t, versions, "SOURCE_TAG_SQLITE_MODULE"), want)
	}
	found := false
	for _, m := range lock.Modules {
		if m.Path == lock.Module && m.Version == lock.Version {
			found = true
			if m.ZipSHA256 != sourceZips[lock.Version] {
				t.Errorf("source_tag_modules.json %s zip %q, catalog source_zip %q", lock.Version, m.ZipSHA256, sourceZips[lock.Version])
			}
		}
	}
	if !found {
		t.Errorf("source_tag_modules.json does not pin %s@%s itself", lock.Module, lock.Version)
	}
}

// The external Dolt runtime the server-Dolt lanes run is the one versions.sh
// pins: same release, same archive digest. The pin is the server-Dolt corpus
// host's only. The wisp-plane lanes read a store with an oracle at least as
// new as the Dolt the source embeds, which that pin is not for 1.4.x
// (GH#8965), so tests/migration gives them the hermetic Dolt instead.
func TestMigrationDoltRuntimeMatchesVersionsSh(t *testing.T) {
	root := sourceRepoRoot(t)
	versions := readPolicyFile(t, root, "scripts/migration-test/lib/versions.sh")
	version := strings.TrimPrefix(bashScalar(t, versions, "DOLT_TEST_RUNTIME_VERSION"), "v")
	digest := bashScalar(t, versions, "DOLT_TEST_RUNTIME_SHA256")

	module := readPolicyFile(t, root, "MODULE.bazel")
	m := regexp.MustCompile(`(?s)name = "dolt_test_runtime_linux_amd64",\s*platform = "linux-amd64",\s*version = "([^"]+)",`).FindStringSubmatch(module)
	if m == nil || m[1] != version {
		t.Errorf("MODULE.bazel's dolt_test_runtime_linux_amd64 = %v, want version %q", m, version)
	}
	bzl := readPolicyFile(t, root, "tools/bazel/dolt.bzl")
	d := regexp.MustCompile(`(?s)"` + regexp.QuoteMeta(version) + `": \{\s*"linux-amd64": "([0-9a-f]{64})",`).FindStringSubmatch(bzl)
	if d == nil || d[1] != digest {
		t.Errorf("tools/bazel/dolt.bzl DOLT_SHA256[%q][linux-amd64] = %v, want %s", version, d, digest)
	}

	defs := readPolicyFile(t, root, "tests/migration/defs.bzl")
	for _, want := range []string{
		`_DOLT_RUNTIME_LABEL = "@dolt_test_runtime_linux_amd64//:dolt"`,
		`_DOLT_ORACLE_LABEL = "@dolt_linux_amd64//:dolt"`,
		"if v in server_dolt:\n            data.append(_DOLT_RUNTIME_LABEL)\n            env[\"DOLT_BIN\"]",
		"elif v in dolt_runtime:\n            data.append(_DOLT_ORACLE_LABEL)\n            env[\"DOLT_ORACLE_BIN\"]",
	} {
		if !strings.Contains(defs, want) {
			t.Errorf("tests/migration/defs.bzl does not give the server-Dolt lanes the pinned runtime and the wisp-plane lanes the hermetic oracle: missing %q", want)
		}
	}
}
