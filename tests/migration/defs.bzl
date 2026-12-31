"""One Bazel test per historical-upgrade corpus release (see BUILD.bazel)."""

load("@rules_shell//shell:sh_test.bzl", "sh_test")
load("//tools/bazel:bd_releases.bzl", "LINUX_AMD64")
load("//tools/bazel:dolt.bzl", "hermetic_bin")

# The server-Dolt corpus host: lib/versions.sh's DOLT_TEST_RUNTIME_VERSION,
# deliberately older than DOLT_VERSION.
_DOLT_RUNTIME_LABEL = "@dolt_test_runtime_linux_amd64//:dolt"

# The wisp-plane lanes' read-only oracle: the hermetic Dolt
# (tools/bazel/dolt.bzl's DOLT_VERSION), new enough to read the store every
# wisp-plane source writes. The server host's 2.1.8 cannot read a store a
# 1.4.x binary created (GH#8965).
_DOLT_ORACLE_LABEL = "@dolt_linux_amd64//:dolt"

def historical_upgrade_tests(corpus, dolt_runtime, server_dolt, helpers, source_tag, source_tag_bin, tags):
    """Declares historical_upgrade_<release>_test and its release directory per corpus release.

    Args:
      corpus: every release the corpus upgrades from.
      dolt_runtime: the releases whose lanes need an external Dolt.
      server_dolt: those of them whose lane hosts a server-Dolt fixture, and so
        gets the pinned runtime as DOLT_BIN. Every other one runs a wisp-plane
        lane and gets the hermetic Dolt as DOLT_ORACLE_BIN.
      helpers: releases every lane may run besides its own (bridges).
      source_tag: the release built from source (no @bd_releases entry).
      source_tag_bin: the label of that source build.
      tags: the tests' tags.
    """
    for v in corpus:
        suffix = v.replace(".", "_")
        releases = {r: None for r in [v] + helpers if r != source_tag}
        hermetic_bin(
            name = "releases_" + suffix,
            target_compatible_with = LINUX_AMD64,
            tools = {"@bd_releases//:" + r: r for r in sorted(releases.keys())},
        )
        data = [
            ":releases_" + suffix,
            "//cmd/bd:bd_for_tests",
            "//scripts:migration_harness",
        ]
        env = {
            "CANDIDATE_BIN": "$(rootpath //cmd/bd:bd_for_tests)",
            "HISTORICAL_RELEASE_DIR": "{}/releases_{}".format(native.package_name(), suffix),
        }
        if v in server_dolt:
            data.append(_DOLT_RUNTIME_LABEL)
            env["DOLT_BIN"] = "$(rootpath {})".format(_DOLT_RUNTIME_LABEL)
        elif v in dolt_runtime:
            data.append(_DOLT_ORACLE_LABEL)
            env["DOLT_ORACLE_BIN"] = "$(rootpath {})".format(_DOLT_ORACLE_LABEL)
        if v == source_tag:
            data.append(source_tag_bin)
            env["SOURCE_TAG_SQLITE_BIN"] = "$(rootpath {})".format(source_tag_bin)
        sh_test(
            name = "historical_upgrade_{}_test".format(suffix),
            size = "large",
            srcs = ["historical_upgrade_test.sh"],
            args = [v],
            data = data,
            env = env,
            tags = tags,
            target_compatible_with = LINUX_AMD64,
        )
