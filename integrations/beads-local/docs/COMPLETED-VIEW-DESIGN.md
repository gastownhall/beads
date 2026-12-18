# Completed view, History search, and three fixes

Scope: the Actions and History tabs (`pages/tabs.py` `build()`, `CSS`; `pages/actions-map.py` `render()`, `bar()`, `JS`)
and the land-queue parser (`scripts/stagerule.py`). Palette and tone as in `HEADER-DESIGN.md`: green `#1b6b3a`
published, teal `#0e7c86` in progress, amber `#a15c00` not confirmed, red `#a4281c` only for trouble. No new hues.
Causes below come from reading the code and the data files; the page was not run. History keeps its full archive.

## 1. "Completed" button (Actions tab)

Bar: `[Filter actions] [Waiting on the owner 6] [Building 9] [Not scheduled 14]  |  [Open 128 | Completed 47]`

- **Where:** right end of `.fbar` (`tabs.py:600`), after a thin divider. It is a two-part switch `Open | Completed`
  (`role="group"`, two `button.fmode[aria-pressed]`, selected one filled with the accent), not a fourth chip. A chip
  narrows the list; this replaces the list, so it must look different. The counts are in the labels.
- **With the chips:** the three chips select open work only. In Completed mode they are replaced by two chips for this
  mode: `Verdict pending` (see 4) and `Partly delivered`. Switching mode clears the pressed chip and the clicked card,
  and keeps the typed text: a search for "undo" carries over, which is the common case ("is it done yet?").
- **With the filter box:** same box, same rule (card AND chip AND text). The line reads `Showing 3 of 47 completed: "undo"`.
  Chip counts and the "of N" use the rows of the current mode (`JS` line 835 and `applyF` use `rows`; make it `rows()`).
- **Left list:** group headers `Build 169 · published 10 Dec 01:12 (3)`, newest build first, then `Build not stated`.
  Rows keep the open-row shape so the eye needs no new pattern: line 1 id and title; line 2 the bar with five green
  segments and `Done in build 169`, then `asked 5 Dec · took 4 days` in muted text where `who` and the size pill were.
  A partly delivered open action appears under each build that holds a part, with a `partly` tick, and stays in Open.
- **Right cards:** one green-bordered card per published build that has rows, newest first: `Build 169  published  3
  actions`, sub-line from `timeline()` (publish time, cut duration). No planned builds and no Waiting / Standing / Not
  scheduled cards. Curves, hover and click-to-jump work as now. Show the newest 10 builds, then `Show all N builds`.
- **Build:** `render()` emits a second block (`F["left_done"]`, `F["right_done"]`) from `dn` and `by`, with `pubs` being
  every published build, not the last two (line 640). `tabs.py` puts both in the band with `hidden` on one; the `JS`
  swaps them and calls `draw()`. Mode goes in the hash (`#actions/completed`) so a link and a reload keep it.

## 2. History search

- A search box above the table, same look as `#af`: `Search finished actions (number, words, build, date)`.
- **Matches:** id, asked date, the full request, status, build number, notes and job names. The cells show
  `cut(request, 110)`, so text is matched against a new `data-q` attribute on each `tr.arow-h` (lower-cased full text),
  not `textContent`. Several words are ANDed. `A3` matches the id exactly, not A30-A39, when the query is one id.
- **Reach:** a search looks in all rows, including those behind `Show all N` (`hshow()`, `JS` line 875), and also in
  the answered questions, D rows and dropped rows; the `<details>` opens itself when it has a hit. Empty groups hide.
  Result line: `12 of 47 finished actions match "print"`; none: `Nothing matches "print". It may still be open:` plus a
  link `search open actions` that switches tab and carries the text over.
- **Shared code:** yes. One helper `match(row, words)` reading `data-q` and one `hideEmptyGroups(container, headSel)`;
  `applyF` (Actions, both modes) and the History search call both. Open rows get `data-q` too (it replaces
  `textContent + data-jobs`), so the two boxes can never disagree about what a word finds.

## 3. Fix: unreadable state pills on the build cards

- **Cause:** not the header. `tabs.py:253` (agents table) has an unscoped `.st{background:#a4281c;color:#fff;
  border-radius:9px;...}` for the `Overdue` pill (`tabs.py:312`). The cards' state word is also `span.st`
  (`actions-map.py:683`, `.bcard .st` at `tabs.py:540`); their rules set only the text colour, so the red fill stays
  and the green or grey text sits on it.
- **Fix:** scope the rule to `.ag .st` at `tabs.py:253` (and in `AGENTS-TABLE-DESIGN.md:125`). Better, rename the
  card's class to `.bst`, so a two-letter class is never shared again. Cards go back to coloured text, no fill.

## 4. Fix: published build shows "0 actions"

- **Cause, three parts.** (a) The card counts only register rows that are Done with that build, or "partly"
  (`actions-map.py:644`). The three rows still read "Built, waiting to merge" or "In build 169, not published", target
  the next build. (b) When a build publishes, `scripts/roll-plan.py` step 2 moves its unfinished actions to the next
  build and `render()` line 660 does the same, so the group empties. (c) `load_all()` keeps `inbuild` only for builds
  above the published number, and the land-queue lines were never moved to the done file with `merged in build 169`,
  so nothing on file says what went in. Two of the three actions cannot be tied to that build from any file today.
- **Design:** a build's content is "branches merged in its line", not "rows marked Done". A planned action with no
  branch merged in it is carried over: it stays in Open under the next build with `was build 169`. Otherwise:

| State | Rule | Row text | Colour |
|---|---|---|---|
| Confirmed | register row Done in build N | `Done in build 169` | green |
| Verdict pending | merged in build N (`D["inb"][N]`) or status names "in build N", row not Done | `In build 169, window verdict pending` | amber |

- **Card:** `Build 169  published  3 actions · 3 verdicts pending`; hint: "published, but nobody has confirmed these
  in the window yet". With nothing on file: `contents not recorded` in amber, never `0 actions`.
- **List:** pending rows show in Completed under their build (four green segments, the fifth amber and hollow) and
  remain in Open under a top group `Published in build 169: confirm in the window (3)`, so they are not lost.
- **Code:** `load_all()`: compute `inbuild` for published builds too; line 644 counts confirmed and pending apart;
  line 660 leaves a pending action out of the next build's group. Publish step: move the build's land-queue lines to
  the done file with `merged in build N`; widen the regex at `stagerule.py:131` to also read `in main by build N`.
  Health tab: new problem "published build N has no merged lines".

## 5. Fix: "built, waiting for the train" shown as "stopped unfinished"

- **Cause:** the land-queue line for that branch names its actions as `A62/A3/A121/A123`. `land_lines()`
  (`stagerule.py:130`) refuses any id that touches a slash, so the line names nobody; `stage_of()` then finds an ended
  job and no line, gives `stage-worked-on`, and `derive()` (line 149) and `bar()` (lines 383-388) print the warning.
  Another waiting line (`A141/A142`) has the same fault. The register status already says "Built, waiting to merge".
- **Fix at the source:** accept a slash-joined list of ids when it is the first field of a line or is followed by a
  space; keep refusing ids inside a branch path. Add both line shapes to `scripts/test_stage.py`.
- **Safety net in `derive()`/`bar()`:** before calling a job unfinished, check (1) a waiting line holds the last job's
  branch, (2) the register status starts "Built". Either one means stage 4. If they disagree with the tracker label,
  show stage 4 and report the mismatch on the Health tab, not on the row.
- **Wording, so the two cannot be confused:**

| Case | Bar | First words of the row | Tone |
|---|---|---|---|
| Built, in the queue | 4 segments, blue | `Built and tested (medium green): waits for the next train, build 171` | calm, no warning |
| Job ended, no branch | 3 segments | `Stopped unfinished: the last job (name on machine) left no branch; needs a new job` | amber `.warn` |

  "Nobody is on it now" is dropped from the built case (it reads as neglect); `who` shows `train: build 171`.
