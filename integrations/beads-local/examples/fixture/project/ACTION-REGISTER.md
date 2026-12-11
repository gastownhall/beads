# Action register (made-up sample project: a small notes app)

Every request of the owner, with its true status. "Done" means in a published build. Only the owner defers or drops.
Columns: No | Asked | Request | Status | Who | When | Notes

## Open and finished actions

| No | Asked | Request | Status | Who | When | Notes |
|---|---|---|---|---|---|---|
| A1 | 1 Dec | Search box that finds notes by any word | Done (build 102) | lead | build 102 | 3 Dec 16:40: published in build 102. |
| A2 | 1 Dec | Export a note to PDF | Done (build 103) | job pdf-export | build 103 | 5 Dec 14:10: published in build 103; proof green. |
| A3 | 2 Dec | Tags on notes, with a filter in the list | In progress | job tags-ui (PC 2) | build 104 | **5 Dec 10:20:** ruled: tags are free text, at most 8 per note (P2). 6 Dec 08:15: jobL7 building the filter. |
| A4 | 2 Dec | Dark theme | In check | astra-dark | build 104 | 6 Dec 11:30: built, branch in the land queue, waiting to merge. |
| A5 | 3 Dec | Undo for a deleted note | In progress | grok-undo | build 105 | 6 Dec 13:00: design note written; job started on the server. |
| A6 | 3 Dec | Import notes from plain text files | Not started | - | build 105 | Depends on the tag format of A3. |
| A7 | 3 Dec | A page that lists the keyboard shortcuts | Not started | - | not scheduled | Small; nobody has ranked it yet. |
| A8 | 4 Dec | Choose the default font | Waiting on owner | owner | waiting on the owner: default font | 6 Dec 09:00: question for the owner: serif or sans as the default? |
| A9 | 4 Dec | Sync notes between two PCs | Deferred by the owner | - | deferred | 4 Dec 18:00: the owner deferred it until import works. |
| A10 | 5 Dec | Keep 15% of the PC free while builds run | In progress (standing rule) | lead | standing | Checked by the load monitor every round. |
| A11 | 5 Dec | The app starts in under 2 seconds | In progress | job fast-start | build 104 | PARTIAL, published in build 103 (the list loads lazily). 6 Dec 15:45: the rest needs the cache from A3. |
| A12 | 6 Dec | Print a note | Not started | - | build 106 | Spec to write first. |

## Finished before the numbered list

| D1 | 28 Nov | First window with a list of notes | build 100 | screenshot in the build notes |
| D2 | 29 Nov | Save on every change | build 101 | counter test |

## Dropped by the owner

| A13 | 6 Dec | Animated splash screen | Dropped by the owner 6 Dec: "not needed" |
