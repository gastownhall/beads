#!/usr/bin/env bash
# overlap.sh <base> <branch>...: lists files that two or more of the branches change against <base> (parallel jobs once
# folded in each other's work). Run before assembling a trial build; an overlap means one version is chosen on purpose.
# JOB_HOST: ssh host of the job server; JOB_REPO: bare repository path there; OVERLAP_PATHS: only these paths (space separated).
base=$1; shift
ssh "${JOB_HOST:?set JOB_HOST}" "cd ${JOB_REPO:-jobs/repo.git} && for b in $*; do git diff --name-only $base...\$b ${OVERLAP_PATHS:+-- $OVERLAP_PATHS} | sed \"s|\$| \$b|\"; done" \
 | awk '{f[$1]=f[$1]" "$2; n[$1]++} END{for(k in n) if(n[k]>1) print k":"f[k]}' | sort
