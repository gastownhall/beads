# Self-check

Every sync-loop round runs `scripts/selfcheck.py`. Each check compares two things that must agree, so the tracker finds a mismatch before a person does. It writes `$BL_DATA/selfcheck.txt`: one finding per line, or `OK`. `wait-ended.sh` wakes the lead on any finding that is new since the last round.

| Check | What must agree |
|---|---|
| loops | Exactly one sync loop is running. Two racing loops mark live jobs lost and resume them twice. |
| jobs | A job marked missing, lost, ended, stopped or failed is not still listed as running on its machine. |
| published | No open action targets a build that is already published. |
| plan | Every open action is in `build-plan.txt` exactly once: in a build, the future pool or tooling. The plan names no unknown or finished action, and the register target matches the plan. |
| inflight | The plan holds no build that is already published. |
| questions | Every open question is on the page, and no answered question is still shown there. |
| answers | An answer recorded from the page is applied within about two rounds. |
| page | The actions page was redrawn in the last 10 minutes. |
| replan | A re-plan asked for when a build was published is done within 2 hours. |

**Settings:**
- `BL_REGISTER`
- `BL_QUESTIONS_FILE`
- `BL_PAGE`
- `BL_PLAN`
- `BL_PUBLISHED_FILE`
- `BL_PUBLISHED_RE`

The self-check only reads files and changes nothing; a person or the lead fixes what it finds.

## What the machines report themselves (seen.ps1, seen-server.sh)
The machine cards should not rely only on jobs an agent registered. Every usage round runs `scripts/seen.ps1` on each Windows
machine and `scripts/seen-server.sh` on each Linux server, in the same connection as the CPU sample. Each prints one line per kind
of work found in the machine's own process list: `SEEN|kind|processes|oldest minutes|cores in use now` (tests, check runs, agents,
the app's windows). usage.sh writes them to seen.tsv and the page shows them on each machine card, with work older than a day
flagged as left over. Add your app's process names to the filter in seen.ps1.
