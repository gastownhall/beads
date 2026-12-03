#!/usr/bin/env bash
# setup-bazel: a short-lived rbe-west client certificate for fork and
# Dependabot pull_request runs, which get no secrets and no OIDC token
# (infra nativelink-cas/west README "rbe-fork"). Two steps around the CSR
# artifact upload (action.yml):
#
#   fork-credential.sh key    an EC P-256 key in BAZEL_CI_SECRET_DIR (outside the
#                             workspace; PKCS#8: Bazel's Netty TLS refuses a
#                             SEC1 "EC PRIVATE KEY"), and a CSR for the upload.
#                             Outputs: csr (path), artifact-name.
#   fork-credential.sh cert   asks rbe-fork-mint for a certificate naming the
#                             uploaded artifact (ARTIFACT_ID). Outputs: cert,
#                             key, endpoint, instance, tier.
#
# The mint signs only for an in-progress pull_request run of this repository
# whose artifact holds this CSR (only code running in the run can upload one),
# at the head of RBE_FORK_PR. It decides the tier from the PR's author and the
# run's triggering actor; RBE_FORK_TIER is what the rbe job's status probe
# said, and a different answer fails the job (re-run all jobs). The key never
# leaves the runner; the certificate is public. Nothing here is secret enough
# to mask, but the key file is 0600 like the CI key.
set -euo pipefail
MINT=${RBE_FORK_MINT:-https://rbe-mint.ops.gascity.com:8444}
ENDPOINT_RE=${RBE_FORK_ENDPOINT_RE:-'^grpcs://rbe-fork\.ops\.gascity\.com:8444$'}
dir=${BAZEL_CI_SECRET_DIR:?BAZEL_CI_SECRET_DIR is required}
out=${GITHUB_OUTPUT:-/dev/stdout}

case "${1:-}" in
key)
	# Only fork and Dependabot runs (bazel.yml modes fork-ro/fork-rw).
	[ "${BAZEL_FORK_REMOTE:-}" = true ] || exit 0
	install -d -m 0700 "$dir"
	csr_dir="${RUNNER_TEMP:?}/rbe-csr"
	rm -rf "$csr_dir" && install -d -m 0700 "$csr_dir"
	umask 077
	openssl genpkey -algorithm EC -pkeyopt ec_paramgen_curve:P-256 -out "$dir/fork.key" 2>/dev/null
	openssl req -new -key "$dir/fork.key" -subj "/CN=rbe-fork-request" -out "$csr_dir/csr.pem"
	job=${GITHUB_JOB:?}
	[[ $job =~ ^[a-z0-9][a-z0-9_-]{0,39}$ ]] || { echo "setup-bazel: job id '$job' does not fit the mint's job pattern" >&2; exit 1; }
	{
		echo "csr=$csr_dir/csr.pem"
		echo "artifact-name=rbe-csr-$job-${GITHUB_RUN_ATTEMPT:?}-$(openssl rand -hex 8)"
	} >>"$out"
	;;
cert)
	: "${ARTIFACT_ID:?}" "${RBE_FORK_PR:?}" "${RBE_FORK_TIER:?}" "${GITHUB_REPOSITORY:?}" "${GITHUB_RUN_ID:?}"
	body=$(jq -cn --arg repo "${GITHUB_REPOSITORY#*/}" --argjson run "$GITHUB_RUN_ID" \
		--argjson attempt "${GITHUB_RUN_ATTEMPT:?}" --argjson pr "$RBE_FORK_PR" --arg job "${GITHUB_JOB:?}" \
		--argjson artifact "$ARTIFACT_ID" \
		'{repo: $repo, run_id: $run, run_attempt: $attempt, pr: $pr, job: $job, artifact_id: $artifact}')
	reply="$dir/mint.json"
	# The mint reads the CSR artifact through GitHub's API and answers 403
	# "not found: /repos/<repo>/actions/artifacts/<id>" when GitHub has none
	# under that id, or the same words ending in "/<id>/zip" when the archive
	# download is what GitHub does not serve yet (2026-12-02: one lane of each
	# of #7366, #7399, #7548 and #7715 got the /zip form ~1 s after upload). The step before this one uploaded it, and GitHub does not
	# always serve an artifact the moment its upload returns (2026-11-22: 16
	# lanes of five PRs got that answer within seconds of the upload, and
	# every one of those artifacts was there when read afterwards). So a
	# not-found that names this request's artifact, or its archive, is a read
	# that came too early. Any other 403 is the mint's decision.
	artifact_not_served_yet() {
		jq -e --arg id "$ARTIFACT_ID" '(.error // "") | startswith("not found: /repos/") and (endswith("/actions/artifacts/" + $id) or endswith("/actions/artifacts/" + $id + "/zip"))' "$reply" >/dev/null 2>&1
	}
	code=000
	for attempt in 1 2 3 4; do
		# --connect-timeout: a closed gate drops the SYN; fail fast, not in 60 s.
		code=$(curl -sS -o "$reply" -w '%{http_code}' --connect-timeout 5 --max-time 60 \
			-H 'content-type: application/json' --data "$body" "$MINT/v1/cert") || code=000
		# Retry what may pass on its own: a rate or live-certificate limit (429;
		# the rates are per minute, the backoff sums to one), the mint could not
		# reach GitHub (502), the network (000), or GitHub not serving this
		# job's artifact yet (403, see above). Everything else is an answer.
		case "$code" in
		429 | 502 | 000) ;;
		403) artifact_not_served_yet || break ;;
		*) break ;;
		esac
		[ "$attempt" -eq 4 ] && break
		# Say so in the log: a lane that got its certificate on a later attempt
		# is otherwise told apart from one that got it at once only by timing.
		echo "setup-bazel: rbe-fork mint answered HTTP $code on attempt $attempt of 4; asking again in $((attempt * 10)) s" >&2
		sleep $((attempt * 10))
	done
	if [ "$code" != 200 ]; then
		echo "::error title=rbe-fork mint refused (HTTP $code)::$(jq -r '.error // empty' "$reply" 2>/dev/null || true)"
		exit 1
	fi
	endpoint=$(jq -r .endpoint "$reply")
	instance=$(jq -r .instance "$reply")
	tier=$(jq -r .tier "$reply")
	[[ $endpoint =~ $ENDPOINT_RE ]] || { echo "::error::rbe-fork mint returned endpoint '$endpoint'" >&2; exit 1; }
	case "$tier/$instance" in ro/oss-fork | rw/oss) ;; *) echo "::error::rbe-fork mint returned tier '$tier' instance '$instance'" >&2; exit 1 ;; esac
	if [ "$tier" != "$RBE_FORK_TIER" ]; then
		echo "::error title=rbe-fork tier changed::the mint says '$tier', this run's mode says '$RBE_FORK_TIER' (allowlist changed?); re-run all jobs"
		exit 1
	fi
	umask 077
	jq -r .cert_pem "$reply" >"$dir/fork.crt"
	openssl x509 -in "$dir/fork.crt" -noout -subject -enddate
	{
		echo "cert=$dir/fork.crt"
		echo "key=$dir/fork.key"
		echo "endpoint=$endpoint"
		echo "instance=$instance"
		echo "tier=$tier"
	} >>"$out"
	;;
*)
	echo "usage: $0 key|cert" >&2
	exit 2
	;;
esac
