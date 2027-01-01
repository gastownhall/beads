# "Agents working now" table design

Scope: `jobs_tab` in `pages/tabs.py` (the table in `<div id="runtab">`, search box `#rf`, counter `#rn`) and the `#rf`
script in `pages/actions-map.py`. Palette and wording follow `docs/HEADER-DESIGN.md`.
Reader: a busy lead. One look answers: who is working, on what, on which machine, for how long, when it finishes,
and whether anything is overdue or stalled.

## Agent families and colours
A family is **the model that does the work**, not the builder key and not the machine (today a Neon run on the second PC
is named "Opus", and only the first of the two row loops checks for Neon). One function,
`family(kind, model)`, is used by both row loops:
1. model text contains `neon` -> Antigravity (whatever the builder key; this fixes the second-PC rows);
2. else by builder key: `grok` -> Grok; `astra`, `codex` -> Astra; `opus`, `claude`, the second-PC builder key -> Claude;
   `agy`, `agys` -> Antigravity; overridable with an optional `BL_AGENT_FAMILIES` (`key=family,...`);
3. `cut:`, `heavy:`, `prove:` jobs -> Pipeline; any other key, or a job not started by job.sh -> Other.

| Family | Tag | Colour | Tint (chip fill) | Colour on white / on tint | Chip text examples |
|---|---|---|---|---|---|
| Claude | CL | `#1f5fa8` blue | `#e8f0fa` | 6.4 / 5.6 | `Opus with Fable`, `Opus` |
| Antigravity | AG | `#a3247a` magenta | `#fbe9f4` | 6.8 / 5.8 | `Antigravity Neon` |
| Grok | GK | `#6d3fc4` violet | `#f1ebfb` | 6.7 / 5.7 | `Grok` |
| Astra | AS | `#96520a` amber-brown | `#fbf0df` | 6.0 / 5.3 | `Astra` |
| Pipeline, Other | PL / ? | `#5b6573` grey | `#eef1f5` | 5.9 / 5.2 | `Build`, `Proof`, `Unknown starter` |

All ratios are computed (WCAG); every pair passes 4.5:1 for text and 3:1 for the stripe. Red `#a4281c`, teal and green
stay reserved for state, so no family uses them. The chip text is the name from `BL_AGENT_NAMES` with the place
removed ("on the server", "(this PC)" go to the Machine column); the family name and builder key go in `title`.

## How a row shows its colour
- A 4px left stripe on the row's first cell in the family colour (`box-shadow: inset 4px 0`), so a column of stripes reads as bands.
- The agent chip: tint fill, family-colour border and bold text, with the two-letter tag in a filled square
  (white on the family colour, same ratios). Name + tag carry the meaning without colour.
- Row background stays white. Row tint is used only for overdue or stalled (below). No coloured text elsewhere in the row.

## Grouping and sort order
One table, two `<tbody>` groups, each with a full-width group heading row:
1. **Agents (N)**: sorted by attention first (stalled, then overdue, longest overrun first), then by family in the
   fixed order Claude, Antigravity, Grok, Astra, Other, then oldest start first. Families therefore form colour bands.
2. **Build pipeline and proofs (N)**: `cut:`, `heavy:`, `prove:` rows, oldest first. Hidden when empty.
The `<h2>` counts agents only: `Agents working now (8)` and, muted beside it, `+ 2 pipeline runs`.

## Columns
| Column | Content |
|---|---|
| Agent | Chip (tag + name). Pipeline rows: `Build` or `Proof`. |
| Working on | Action id as a bold link (`A58`), then the job name in muted monospace, ellipsis at 34ch, full name in `title`. No action: job name only. Pipeline: the step in words (`build 169 window checks`), prefix `cut:`/`heavy:` dropped. |
| Machine | `this PC`, `server` or `second PC` (never the raw host word; that goes in `title`). |
| Started | Clock time (formats below). |
| Running | Elapsed, right-aligned, tabular numbers. |
| Finish | Estimate and time left, or the overdue text. Existing `how` tooltip kept. |
`Kind` is removed (the chip and its `title` carry it). Six columns instead of eight.

## Time formats
- Started: `00:21` today; `9 Dec 23:40` on another day. A start known only roughly: `~00:06` (never `c 00:06`).
- Running: `6 min`, `1 h 05 min`, `2 days` (the existing `mins()`). Unknown: `-` with `title="start time not recorded"`.
- Finish, on time: `~02:59` in bold + muted `in 2 h 38 min`. `~` marks an estimate, as in the header.
- Finish, no estimate (pipeline, unknown size): muted `no estimate`.
- Finish, past the estimate: `12 min over` + muted `(est. 00:15)`.
Requires `ETA.finish` to return the pieces (time, minutes left or over) so the page words them; one wording everywhere.

## Overdue and stalled
| State | Rule | Row |
|---|---|---|
| On time | now <= estimate | plain |
| Running long | past the estimate, under 1.5x the estimated duration | Finish cell in bold dark text `12 min over`; no tint |
| Overdue | 1.5x the estimated duration or more | row tint `#fdf1ef`, red pill `Overdue` before `45 min over`, sorted to the top |
| Stalled | no log movement (when the generator knows) | same tint, red pill `Stalled`, `title` = minutes since last output |
The family stripe and chip stay as they are on a tinted row (red never replaces the family colour). Red on the tint is 6.6:1.
When the running list itself is stale (the existing "Last seen running" state): the whole table at 60% opacity, Finish
cells read `unknown`, and no row is marked overdue, because nothing there can be trusted.

## Legend with counts (filters, works with `#rf`)
A row of toggle buttons above the table, left of the search box:
`All 10 | [CL] Claude 3 | [AG] Antigravity 3 | [GK] Grok 2 | [AS] Astra 0 | [PL] Pipeline 2 | Overdue 1`
- Each is a `<button aria-pressed>` styled as that family's chip; pressed = filled with the family colour, white text.
  A family with 0 rows is shown muted and disabled, so the legend never changes shape between reloads.
- Several families may be pressed (OR among them). `Overdue` (overdue + stalled) is a separate toggle, ANDed.
  `All` clears every toggle. The result is ANDed with the `#rf` text: row shown = family ok AND overdue ok AND text match.
- Counts are totals, not filtered counts. `#rn` reads `Showing 3 of 10` whenever any filter is active, with a `Clear` link.
- A group heading hides when all its rows are hidden; if nothing matches: `No running job matches. Clear filters`.
- Pressed toggles and the `#rf` text are kept in `sessionStorage` and reapplied on load (the page reloads every 3 minutes).
- Rows carry `data-fam` and `data-state`; the one existing `go()` function in `actions-map.py` is extended, not duplicated.

## Narrow windows
- Under 1200px: hide Started (it moves to the Running cell's `title`); job name ellipsis at 22ch; legend wraps to two lines.
- Under 860px: each row becomes a two-line card. Line 1: chip, action, machine. Line 2: job name, `6 min`, finish text.
  The stripe stays on the card's left edge; the header row is hidden (cells get `data-l` labels for screen readers via `aria-label`).
  Legend buttons show tag + count only (`CL 3`), full name in `aria-label`. No sideways scrolling at any width.

## Mockup
```html
<div class="lg" role="group" aria-label="Filter by agent">
 <button class="lb on" aria-pressed="true">All <b>10</b></button>
 <button class="lb f-cl" aria-pressed="false"><i>CL</i>Claude <b>3</b></button>
 <button class="lb f-ag" aria-pressed="false"><i>AG</i>Antigravity <b>3</b></button>
 <button class="lb f-gk" aria-pressed="false"><i>GK</i>Grok <b>2</b></button>
 <button class="lb f-as" aria-pressed="false" disabled><i>AS</i>Astra <b>0</b></button>
 <button class="lb f-pl" aria-pressed="false"><i>PL</i>Pipeline <b>2</b></button>
 <button class="lb od" aria-pressed="false">Overdue <b>1</b></button>
 <input class="fb" id="rf" type="search" placeholder="Search agent, job, machine, action"> <span id="rn" class="muted"></span></div>
<div id="runtab"><table class="ag">
 <tr><th scope="col">Agent</th><th scope="col">Working on</th><th scope="col">Machine</th><th scope="col">Started</th><th scope="col" class="n">Running</th><th scope="col">Finish</th></tr>
 <tbody><tr class="gh"><th colspan="6" scope="rowgroup">Agents (8)</th></tr>
  <tr class="f-cl over" data-fam="cl" data-state="overdue"><td><span class="ac" title="Claude family, builder opus"><i>CL</i>Opus with Fable</span></td>
   <td><a class="jl" href="#A142">A142</a> <code title="opus-a62-undo-finish">opus-a62-undo-finish</code></td><td>server</td><td>9 Dec 22:40</td>
   <td class="n">1 h 47 min</td><td><span class="st">Overdue</span> <b>45 min over</b> <span class="muted">(est. 23:42)</span></td></tr>
  <tr class="f-ag" data-fam="ag"><td><span class="ac"><i>AG</i>Antigravity Neon</span></td>
   <td><a class="jl" href="#A58">A58</a> <code>agy-neon-a58</code></td><td>this PC</td><td>00:21</td><td class="n">6 min</td><td><b>~02:59</b> <span class="muted">in 2 h 32 min</span></td></tr>
  <tr class="f-ag" data-fam="ag"><td><span class="ac" title="Antigravity family, second-PC builder"><i>AG</i>Antigravity Neon</span></td>
   <td><a class="jl" href="#A142">A142</a> <code>jobts-a62-window-tests</code></td><td>second PC</td><td>00:02</td><td class="n">25 min</td><td><b>~00:40</b> <span class="muted">in 13 min</span></td></tr>
  <tr class="f-gk" data-fam="gk"><td><span class="ac"><i>GK</i>Grok</span></td>
   <td><a class="jl" href="#A142">A142</a> <code>grok-rv-agys-neon-a149</code></td><td>server</td><td>00:10</td><td class="n">17 min</td><td><b>12 min over</b> <span class="muted">(est. 00:15)</span></td></tr></tbody>
 <tbody><tr class="gh"><th colspan="6" scope="rowgroup">Build pipeline and proofs (2)</th></tr>
  <tr class="f-pl" data-fam="pl"><td><span class="ac"><i>PL</i>Build</span></td><td>build 169 window checks</td><td>second PC</td><td>~00:06</td><td class="n">21 min</td><td class="muted">no estimate</td></tr></tbody>
</table></div>
```
```css
.f-cl{--f:#1f5fa8;--t:#e8f0fa}.f-ag{--f:#a3247a;--t:#fbe9f4}.f-gk{--f:#6d3fc4;--t:#f1ebfb}.f-as{--f:#96520a;--t:#fbf0df}.f-pl,.f-ot{--f:#5b6573;--t:#eef1f5}
.ag{border-collapse:collapse;width:100%;font-variant-numeric:tabular-nums}.ag td,.ag th{padding:5px 10px;border-bottom:1px solid #d5d9e0;text-align:left;white-space:nowrap}
.ag td.n,.ag th.n{text-align:right}.ag tr[data-fam]>td:first-child{box-shadow:inset 4px 0 var(--f)}
.ag .gh th{background:#f6f7f9;color:#5b6573;font-size:12.5px;font-weight:600;padding-top:9px}
.ac,.lb{display:inline-flex;align-items:center;gap:6px;background:var(--t,#fff);border:1px solid var(--f,#5b6573);border-radius:11px;padding:1px 9px 1px 2px;color:var(--f,#1d2530);font-weight:600;font-size:13px}
.ac i,.lb i{font-style:normal;font-size:11px;background:var(--f);color:#fff;border-radius:9px;padding:1px 5px}
.ag code{color:#5b6573;font-size:12.5px;display:inline-block;max-width:34ch;overflow:hidden;text-overflow:ellipsis;vertical-align:bottom}
.ag tr.over>td,.ag tr.stall>td{background:#fdf1ef}.ag .st{background:#a4281c;color:#fff;border-radius:9px;padding:0 7px;font-size:12px;font-weight:600}
.lg{display:flex;flex-wrap:wrap;gap:6px;align-items:center;margin:6px 0}.lb{cursor:pointer;min-height:28px;padding-left:9px}.lb i+*{margin:0}
.lb[aria-pressed=true]{background:var(--f,#1d2530);color:#fff}.lb[aria-pressed=true] i{background:#fff;color:var(--f)}
.lb:disabled{opacity:.5;cursor:default}.lb.od{--f:#a4281c;--t:#fff}.lb:focus-visible{outline:2px solid #1f5fa8;outline-offset:1px}
@media(max-width:1200px){.ag th:nth-child(4),.ag td:nth-child(4){display:none}.ag code{max-width:22ch}}
@media(max-width:860px){.ag tr:first-child{display:none}.ag tr[data-fam]{display:grid;grid-template-columns:auto 1fr auto;gap:2px 8px;padding:6px 0 6px 10px;border-bottom:1px solid #d5d9e0;box-shadow:inset 4px 0 var(--f)}
 .ag tr[data-fam]>td{border:0;padding:0;box-shadow:none!important;white-space:normal}.ag td:nth-child(6){grid-column:2/-1}}
```

## Build notes
- `dash.table` cannot set row classes or `data-` attributes: give this table its own small renderer in `jobs_tab`.
- Both row loops call `family()` and one row-building function (today the second loop skips the Neon check).
- Check at 1920, 1366 and 800px, at 100% and 150% zoom, with 0, 3 and 12 rows, one overdue, one stalled, and the stale list state.
- Accessibility: real `<table>` with `<th scope="col">`, group headings `<th colspan="6" scope="rowgroup">`; buttons at least 28px high
  (36px on coarse pointers); the existing 2px accent focus ring; family and state are always words as well as colour.
