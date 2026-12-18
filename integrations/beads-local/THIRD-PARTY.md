# Third-party software

## Beads
Beads Local is a layer on top of **Beads**, an issue tracker for coding agents written by the Beads
contributors. All tracking, storage, claiming and history is Beads' work. This repository adds wrappers, a
multi-machine flow and a status page around the unmodified program, and credits Beads for everything underneath.

- Upstream: https://github.com/steveyegge/beads
- Version used and measured: v1.3.4, commit 7ef2fd05e
- Licence: MIT, "Copyright (c) 2025 Beads Contributors"; the full text, copied unchanged from that commit, is in
  `LICENSE-BEADS`.
- Not included here: no Beads source, no Beads program. `bin/fetch-beads.sh` points at the upstream release and can
  clone the source at that tag for `bin/build-local.ps1`.
- The name "Beads Local" only says "Beads, run locally with our layer"; it is not an upstream project or a fork
  published by the Beads authors. A fork with source changes is planned (docs/CHANGES.md) and does not exist here.

## Used at run time, not included
Git for Windows (Git Bash), Python 3, Node.js, OpenSSH, PowerShell; Playwright only for `pages/shot.cjs`.
`remote/start-job.ps1` starts the Claude Code command-line program if it is installed; replace that line for another
agent tool.
