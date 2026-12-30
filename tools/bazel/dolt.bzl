"""Hermetic Dolt CLI for Bazel tests.

The release pinned here must equal scripts/ci/install-dolt.sh (the CLI that
`go test` jobs put on PATH) and the dolt-sql-server image in
internal/testutil/testdoltcommon.go; scripts/ci_workflow_test.go enforces it.
Raise all three together, and only after the measurement described in
install-dolt.sh.

MODULE.bazel declares one repository per platform (dolt_<os>_<arch>); only the
one selected by //tools/bazel:dolt for the execution platform is fetched.
"""

DOLT_VERSION = "2.9.0"

# sha256 of the upstream release tarballs dolt-<os>-<arch>.tar.gz, keyed by
# version so that bumping DOLT_VERSION without adding its digests fails instead
# of reusing the previous release from the repository cache (which is keyed by
# sha256 alone). They match the asset digests GitHub reports for the release
# (`gh api repos/dolthub/dolt/releases/tags/v<version>`).
DOLT_SHA256 = {
    "2.9.0": {
        "darwin-amd64": "43a22835e0805a93d1d2bb5bdc15255c9142049ae804e1dcda011de6142e5d04",
        "darwin-arm64": "110e1cd8f79c2a33da33f8e11326f00e72b83f62a4bab4dfab8d5468d9d48c3b",
        "linux-amd64": "1d0fe270b6f923f8fdee6b6f1bea3ab1da1bfed0c924e1ea04f30b86b53d96c5",
        "linux-arm64": "a2d01a2768721c6a83e6c49d484e8427efb09b24a9f0432883157c270a3e1a4b",
    },
    "2.6.0": {
        "darwin-amd64": "f20ed1ec96d06d627f601176e80cf630140a063ede0ebf125c28cf0ed4e789a2",
        "darwin-arm64": "018d14904b5a644b3fa88ca2c6b5b940756cace592c69b05a8587a94587e17dd",
        "linux-amd64": "a8d4c2e2e94b85fd3592cb80748044f846ccfd03d25a536ed1f754baf7da6401",
        "linux-arm64": "6ca5cba6af38e6b52acd66fa23471e392f054f6bd15c0004498c491b9ba6ecde",
    },
    # The migration corpus's external Dolt runtime (DOLT_TEST_RUNTIME_VERSION
    # and _SHA256 in scripts/migration-test/lib/versions.sh), linux/amd64
    # only: @dolt_test_runtime_linux_amd64 in MODULE.bazel.
    "2.1.8": {
        "linux-amd64": "f66318f08ed66e409fc39363ae0fff8ce6fbf6dba9f5bac632b91527b9632a74",
    },
    "2.2.0": {
        "darwin-amd64": "d40b57933e2a2c025a5a3c269eb87594b1aa71ead16c9902213d521529a19b02",
        "darwin-arm64": "c6737dc2c5806e2eeef4839ad76c28167c861f878af3071df1242a6589d81267",
        "linux-amd64": "1f7ad8c2622995789420a3fb0f2d16b4aa7430000a825dd91d5938f36480cbf6",
        "linux-arm64": "a49a566d7c1ee9fdff553644855737f9d87047557c1ce1951aa7e7053277f4af",
    },
}

_BUILD = """\
package(default_visibility = ["//visibility:public"])

exports_files(["dolt"])
"""

def _dolt_release_impl(rctx):
    platform = rctx.attr.platform
    version = rctx.attr.version or DOLT_VERSION
    digests = DOLT_SHA256.get(version)
    if digests == None:
        fail("DOLT_SHA256 has no digests for dolt {}".format(version))
    if platform not in digests:
        fail("no pinned dolt {} release for platform {}".format(version, platform))
    url = "https://github.com/dolthub/dolt/releases/download/v{v}/dolt-{p}.tar.gz".format(
        v = version,
        p = platform,
    )
    rctx.download_and_extract(
        url = url,
        sha256 = digests[platform],
        # Ties the repository-cache entry to this URL (and so this version).
        canonical_id = url,
        stripPrefix = "dolt-{}/bin".format(platform),
    )
    rctx.file("BUILD.bazel", _BUILD)

dolt_release = repository_rule(
    implementation = _dolt_release_impl,
    attrs = {
        "platform": attr.string(
            mandatory = True,
            doc = "Release platform suffix, for example linux-amd64.",
        ),
        "version": attr.string(
            doc = "Dolt release to fetch (a DOLT_SHA256 key); empty means DOLT_VERSION.",
        ),
    },
    doc = "Downloads a pinned Dolt CLI release for one platform and exports its `dolt` binary.",
)

def _hermetic_bin_impl(ctx):
    symlinks = {}
    for target, name in ctx.attr.tools.items():
        files = target[DefaultInfo].files.to_list()
        if len(files) != 1:
            fail("{} must provide exactly one file, got {}".format(target.label, len(files)))
        symlinks["{}/{}/{}".format(ctx.label.package, ctx.label.name, name)] = files[0]
    return [DefaultInfo(runfiles = ctx.runfiles(symlinks = symlinks))]

hermetic_bin = rule(
    implementation = _hermetic_bin_impl,
    attrs = {
        "tools": attr.label_keyed_string_dict(
            allow_files = True,
            mandatory = True,
            doc = "Executable file -> command name it is exposed under.",
        ),
    },
    doc = """Exposes tools as <package>/<name>/<command> in the runfiles of the
main repository: one stable directory a test wrapper can put first on PATH,
whatever canonical repository name the tool came from.""",
)
