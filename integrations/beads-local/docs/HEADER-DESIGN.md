# Header bar design

Scope: `<header class="top">` in `pages/tabs.py` (`PAGE`, `CSS`) and the `nowline` built in `pages/actions-map.py`.
Reader: a busy lead who glances for 3 seconds. The header answers four questions, in this order:
1. Is a build coming, and when?  2. Is anything waiting on me or broken?  3. Who is working on what?  4. Is this data fresh?

## Problems today
- Row 1 is one `nowrap` sentence. With 5+ agents it runs off the right edge, and `body{overflow-x:hidden}` hides the rest:
  the next-publish time and the **Questions for you** button (the "waiting on me" signal) are cut off.
- Everything has the same weight; labels are as loud as values; the only state colour is on the age text.
- Two numbers mean "waiting on the owner" (the count in row 2 and the button). Nothing shows a failed cut or an idle line.

## Layout: three fixed rows, never wrapping at desktop width

```
+-----------------------------------------------------------------------------------------------+
| {project} tracker | BUILD block                         | NEEDS YOU block   | Data 00:22 1 min |
|                   | [Cutting 169] ====----  15 of ~35 min | [6 questions]     |                  |
|                   | Published 168 · next publish ~00:41 | [25 problems]     |                  |
+-----------------------------------------------------------------------------------------------+
| Working now (9 jobs): [A55 server] [A58 this PC] [A142 second PC] [+2 more]   324 ready to start |
+-----------------------------------------------------------------------------------------------+
| Actions 128 | Builds 41 | Machines 3 | Jobs 9 | History 47 | Health 25                        |
+-----------------------------------------------------------------------------------------------+
```

Row 1 is a 4-column grid: `auto minmax(0,1fr) auto auto`. Only the build block may shrink; the right two columns
never shrink, so the questions button and the data age can never be pushed out. Row 2 is one line with a capped
chip list. Row 3 is the existing tab list. Header height stays constant (it feeds `--hh`); nothing in it expands in place.

## Elements

| Element | Shows | Click goes to |
|---|---|---|
| Title | `{project} tracker`, 15px, grey. Lowest weight in the bar. | `#actions` |
| Build state pill | One word plus build number (see states). The largest text in the bar (17px, bold). | `#builds` |
| Cut meter | Existing `.track`: elapsed over typical cut, text `15 of ~35 min`. Only while cutting. | `#builds` |
| Build sub-line | `Published 168 · next publish ~00:41`. `~` marks an estimate; `title` holds the existing tip. | `#builds` |
| Questions button | `6 questions for you` (existing `#qbtn`, count `nq`). Red filled when > 0, plain outline `No questions` at 0. | `#questions` |
| Problems pill | `25 tracker problems`, red outline when > 0, hidden at 0. | `#health` |
| Data age | `Data 10 Dec 00:22` over `1 min ago` (existing `#age`). | none (text) |
| Working-now chips | Per live action: `A55 server` = action id bold + worker in grey. First 3 by oldest start, then `+N more`. | chip: `#A<n>`; `+N more` and the label: `#jobs` |
| Ready count | `324 ready to start`, grey, right end of row 2. | `#actions` |
| Tabs | Unchanged. Counts stay in the grey `.n` pill. | existing routes |

Removed from the header: "128 open, 47 done" (already the Actions and History tab counts) and "N waiting on the owner"
(one number only: the questions button, `nq`). "9 jobs running" moves into the row-2 label and the Jobs tab count.

## States

Build pill maps to the generator's timeline states. Each state has a word, never colour alone.

| State (generator) | Pill | Colour | Sub-line |
|---|---|---|---|
| `being cut` | `Cutting 169` + meter | teal `#0e7c86` | `Published 168 · next publish ~00:41` |
| `being cut`, elapsed > 1.5x typical | `Cutting 169 · running long` | teal pill, red text for "running long"; meter full with the red `.track u` mark at typical | same |
| `cut finished` / `line ready` | `Build 169 cut, proving` | teal outline | same |
| `cut failed` | `Cut of 169 failed` | red `#a4281c` filled, white text | `Published 168 · no publish estimate` |
| none running (idle) | `No build in progress` | grey `#5b6573` outline | `Published 168 · next publish ~HH:MM` or `no estimate` |
| just published (< 30 min) | `Published 168` | green `#1b6b3a` | `at 23:50 · next publish ~HH:MM` |

Other states:
- **Waiting on owner**: red filled button with the count; the Actions tab gets a small red dot beside its count. At 0 both are quiet.
- **Stale data** (client side, in the existing `age()`, because a dead generator cannot rewrite the page): over 10 min the age
  turns red and reads `11 min ago · stale`; over 30 min add class `stale` to the header: a red 3px top border, the build block
  at 55% opacity, and the pill text prefixed `Last known:`. Times and estimates are not to be trusted then, and it must look so.
- **Nothing being worked on**: row 2 reads `Working now: no action (only builds and proofs running)` in grey.
- **Agent stalled** (job running with no log movement, if the generator knows): chip gets a red border and the word `stalled`.

## Overflow for many agents
- The generator caps the list: 3 chips, then `+N more` (a link to `#jobs`, `title` = the remaining ids and workers).
  No client-side measuring, no in-place expansion (the page reloads every 3 minutes and header height must not change).
- Each chip is `nowrap`, worker name `max-width:14ch` with ellipsis and the full name in `title`. Row 2 has `overflow:hidden`
  as a last guard. Worker names are shortened by the generator to the machine word (`server`, `this PC`, `second PC`); the model
  name moves to the `title`.

## Colours (existing palette only)
Accent `#1f5fa8` (selected tab, links) · teal `#0e7c86` (in progress) · green `#1b6b3a` (published) · red `#a4281c`
(failed, waiting on owner, stale) · text `#1d2530` · muted `#5b6573` · lines `#d5d9e0` · chip fill `#eef1f5`. No new hues.
Labels are muted 12.5px; values are `#1d2530` 600 weight. Numbers use `font-variant-numeric:tabular-nums`.

## Accessibility
- `header` keeps the tab list as `role="tablist"`; the status part is `role="status" aria-live="off"` (reloads would chatter).
- Every pill and chip is a real `<a>` or `<button>` with a text name (`aria-label="Build 169 is being cut, 15 of about 35 minutes"`).
- Meter: `role="progressbar" aria-valuemin=0 aria-valuemax=35 aria-valuenow=15`. State is always a word as well as a colour.
- Contrast: all text colours above pass 4.5:1 on white; white on red and on teal pass 4.5:1. Focus ring: existing 2px accent outline.
- Tab order: build pill, questions, problems, chips, tabs. Click targets at least 28px high (36px on coarse pointers).

## Narrow windows
- Under 1200px: drop the title's word "tracker" and the ready count; chips cap at 2.
- Under 860px (extend the existing rule): row 1 becomes two lines: build pill + questions button on the first (the two things
  that matter), sub-line + data age on the second. Row 2 becomes a single link `Working now: 5 actions, 9 jobs` to `#jobs`.
  The tab list scrolls sideways as it does now. The meter is hidden; its text stays.

## Mockup

```html
<header class="top"><div class="h1row" role="status">
  <a class="ttl" href="#actions">{project} tracker</a>
  <a class="build" href="#builds" aria-label="Build 169 is being cut, 15 of about 35 minutes">
    <span class="pill cut">Cutting 169</span>
    <span class="track" role="progressbar" aria-valuemin="0" aria-valuemax="35" aria-valuenow="15"><i style="width:43%"></i></span>
    <span class="v">15 of ~35 min</span>
    <span class="sub">Published <b>168</b> · next publish <b>~00:41</b></span></a>
  <span class="needs"><button id="qbtn" class="qbtn red">6 questions for you</button>
    <a class="pill bad" href="#health">25 tracker problems</a></span>
  <span class="fresh">Data 10 Dec 00:22<br><span id="age" data-t="0">1 min ago</span></span></div>
 <div class="h2row"><a class="lbl" href="#jobs">Working now (9 jobs)</a>
  <a class="chip" href="#A55"><b>A55</b> <i>server</i></a><a class="chip" href="#A58"><b>A58</b> <i>this PC</i></a>
  <a class="chip" href="#A142"><b>A142</b> <i>second PC</i></a><a class="chip more" href="#jobs" title="A147, A149">+2 more</a>
  <a class="ready" href="#actions">324 ready to start</a></div>
 <div class="tabs" role="tablist" aria-label="Sections"><!-- unchanged --></div></header>
```

```css
.h1row{display:grid;grid-template-columns:auto minmax(0,1fr) auto auto;gap:4px 20px;align-items:center;max-width:1880px;margin:0 auto}
.ttl{font-size:15px;color:#5b6573;text-decoration:none;white-space:nowrap}
.build{display:grid;grid-template-columns:auto 140px auto 1fr;gap:2px 10px;align-items:center;min-width:0;color:#1d2530;text-decoration:none;white-space:nowrap}
.build .sub{grid-column:1/-1;font-size:13px;color:#5b6573;overflow:hidden;text-overflow:ellipsis}.build .v{font-size:13px;font-variant-numeric:tabular-nums}
.pill{display:inline-block;border:1px solid #5b6573;border-radius:11px;padding:1px 10px;font-weight:600;white-space:nowrap;text-decoration:none;color:#5b6573}
.build .pill{font-size:17px}.pill.cut{background:#0e7c86;border-color:#0e7c86;color:#fff}.pill.ok{background:#1b6b3a;border-color:#1b6b3a;color:#fff}
.pill.fail{background:#a4281c;border-color:#a4281c;color:#fff}.pill.bad{border-color:#a4281c;color:#a4281c;font-size:13px}
.build .track i{background:#0e7c86}.needs{display:flex;gap:8px;align-items:center;white-space:nowrap}
.fresh{font-size:12.5px;color:#5b6573;text-align:right;white-space:nowrap;line-height:1.25}.fresh .bad{color:#a4281c;font-weight:600}
.h2row{display:flex;gap:6px;align-items:center;max-width:1880px;margin:4px auto 0;font-size:13px;white-space:nowrap;overflow:hidden}
.h2row .lbl{color:#5b6573;text-decoration:none;margin-right:4px}.h2row .ready{margin-left:auto;color:#5b6573;text-decoration:none}
.chip{background:#eef1f5;border:1px solid #d5d9e0;border-radius:11px;padding:1px 9px;color:#1d2530;text-decoration:none;flex:none}
.chip i{font-style:normal;color:#5b6573;display:inline-block;max-width:14ch;overflow:hidden;text-overflow:ellipsis;vertical-align:bottom}
.chip.more{background:none;color:#1f5fa8;font-weight:600}.chip.stalled{border-color:#a4281c}
.h1row a:focus-visible,.h2row a:focus-visible{outline:2px solid #1f5fa8;outline-offset:1px}
header.top.stale{border-top:3px solid #a4281c}header.top.stale .build{opacity:.55}
@media(max-width:860px){.h1row{grid-template-columns:minmax(0,1fr) auto}.ttl,.build .track,.h2row .chip,.h2row .ready{display:none}.fresh{grid-column:1/-1;text-align:left}.fresh br{display:none}}
```

## Build notes
- `actions-map.py`: replace `nowline` with two fields, `build_html` (pill, meter, sub-line, chosen from the timeline state,
  including `cut failed` and idle, which show nothing today) and `work_html` (capped chips). Keep the `title` tips.
- `tabs.py`: new `PAGE` header markup and CSS above; `age()` also toggles `stale` on `header.top` at 30 min; `hh()` unchanged.
- Check after building: 1920, 1366 and 800px widths at 100% and 150% zoom, with 0, 3 and 12 live actions, in each build state.
