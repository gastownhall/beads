# 0002. Help readers learn Beads by doing

Status: Active for broader reader trials. The onboarding work is complete
on [PR #8811](https://github.com/gastownhall/beads/pull/8811).
Commit `0a0dbf1e4` added the tour and `6877013e8`
updated the [authoring guidance](../../.claude/skills/beads-docs/SKILL.md).
The 2027 work below is proposed.

## What the reader should accomplish

Start with a decision a new user can explain. Two issues are open, but
only **Draft the README** can start. Closing it makes **Review the README**
ready. No service, external database or actual draft is needed. This
replaces the earlier database and API scenario. A coding agent can then
claim the review, leave a note and resume in another session.

[A Tour of Beads](../../docs/getting-started/tour.md) starts with that review
or a fresh demo. The reader directs one review, then lets two agents choose
their own writing tasks under an epic. Each writes a separate file. The
reader verifies the suggestions and assembles a real README. Claude Code
is the example. Any agent with shell access can participate, and a reader
can play both roles in the terminal. The agents use one local database.
[Sync Setup](../../docs/getting-started/sync-setup.md) covers the separate
case of teammates exchanging history across clones.

## What the trials showed

Fresh coding agents tried the [original](https://github.com/gastownhall/beads/blob/4c21ddec8/docs/getting-started/quickstart.md)
and revised instructions independently. Both used disposable Linux
workspaces with Beads 1.4.0 installed.

| Trial | First useful queue | Observation |
| --- | --- | --- |
| Original | Command 12 after intervention | Command 8 used literal IDs. Substituting the generated IDs let the agent reach the second queue at command 16. The guide also assumed familiarity with type and priority flags and claims. |
| Earlier scripted revision | Command 9 including `bd version` | Only the draft appeared. The agent completed the review and terminal tour unaided. We then explained the remote warning, lease and heartbeat and clarified when to exit the chat. |

Timing covered different intervals. The original took 14 seconds from
opening the guide to the first queue. The revision took 3.35 seconds of
command execution. Neither measures a new user's time from installation.

**Interactive walkthrough.** The current examples show the two `bd init`
prompts and the output of `bd create`. In fresh Linux repositories with
1.4.0, accepting both defaults and substituting the printed IDs worked
for the Quick Start, both ways into the terminal tour and the separate
handoff. The order of the two blockers varied. The agent trial above
predates the interactive revision.

**Why the original failed.** In two more fresh repositories, with and
without Git origin, plain `bd init` exited 0 and created a writable embedded
Dolt database. The local-only run warned about the missing sync destination.
Both runs rejected `bd dep add bd-2 bd-1` because `bd-2` didn't exist.
Using the IDs printed by `bd create` fixed both runs in place.
The [Quick Start](../../docs/getting-started/quickstart.md#initialize)
now shows how to verify local initialization. Changing the CLI warning
to an informational message in new local projects is a separate suggestion.

**Pasting the README into Zsh.** In an earlier draft, interactive Zsh passed an inline comment
to `bd dep add` as extra arguments. Both tasks then appeared ready.
Moving the comments into prose restored the expected draft and review
sequence in Bash and interactive Zsh. A successful `bd ready` exit code
alone would have missed the failure. The README now covers installation
and plain `bd init`. The dependency exercise lives in the Quick Start.

**Agent handoff.** Two independent agents received the same prompt and
claimed different tasks as blue and green. Assembly had two blockers,
then one, then became ready. The completed guide answered both review
questions, the epic showed 3/3 and the queue was empty. The standalone
terminal path passed too. Interactive Claude Code remains untested.

## Where the original Quick Start went

Compare [the original at 4c21ddec8](https://github.com/gastownhall/beads/blob/4c21ddec8/docs/getting-started/quickstart.md)
with the current [Quick Start](../../docs/getting-started/quickstart.md).

| Original section | Current home and remaining work |
| --- | --- |
| Why Beads? | [Introduction](../../docs/index.md) and the two-task opening |
| Installation | [Installation](../../docs/getting-started/installation.md). Measure the detour from the tutorial. |
| Initialize and Role configuration | Quick Start and [bd init](../../docs/cli-reference/init.md) |
| Your first issues | Quick Start shows how to reuse the IDs printed by `bd create` |
| Hierarchical issues (epics) | [Issues](../../docs/core-concepts/issues.md#hierarchical-issues). The tour groups three tasks. |
| Add dependencies and Find ready work | Quick Start and [dependencies](../../docs/core-concepts/dependencies.md) |
| Work the queue | Finish the draft, then continue in the agent handoff |
| Track progress | [Blocked work](../../docs/cli-reference/blocked.md) and [status](../../docs/cli-reference/status.md). The tour checks blockers and epic progress. |
| Team sync | [Sync setup](../../docs/getting-started/sync-setup.md). The guide shows two clones. |
| Optional: Notion sync | [Notion](../../docs/integrations/notion.md) |
| Database location | Quick Start and [Dolt](../../docs/architecture/dolt.md) |
| Migrating databases | [Upgrading](../../docs/getting-started/upgrading.md) |
| Database maintenance | [FAQ](../../docs/reference/faq.md#what-if-my-database-gets-too-large) and [gc](../../docs/cli-reference/gc.md). |
| Next steps | Quick Start links to the tour, handoff, sync and core concepts. |

## Follow-up trials

Have a new reader and a fresh coding agent try the five
[original Getting Started pages](https://github.com/gastownhall/beads/tree/4c21ddec8/docs/getting-started)
and their revisions with only a task and the docs. Test the new tour and
handoff separately. Include installation on a clean machine, interactive
Claude Code setup, team sync and an upgrade from a disposable 1.3.4 copy.
Use the same timing boundaries for each attempt. Record the first
hesitation, undefined terms, commands, any intervention and outcome.
Check whether new readers can finish the dependency exercise unaided
in five minutes and identify the backup point and sole migrator before
changing either clone. See [the release plan](0001-beads-1-4-docs.md)
for existing coverage.

## Proposed 2027 sequence

1. Group navigation by reader goals. Preserve old links and test whether
   readers can find setup, handoff, sync and recovery tasks.
2. Publish a glossary and reconcile terminology with Gas City.
3. Teach [formulas](../../docs/workflows/formulas.md),
   [molecules](../../docs/workflows/molecules.md) and [gates](../../docs/workflows/gates.md)
   with one repeatable example. The [agent guide](../../docs/getting-started/agents.md)
   already demonstrates resuming work. Add a worked example of recovering
   from a failed claim.

Check [ROADMAP.md](../../ROADMAP.md) and the release status of
[version history](https://github.com/gastownhall/beads/issues/6132),
[Graph Preview 2](https://github.com/gastownhall/beads/issues/7170) and
[contributor onboarding](https://github.com/gastownhall/beads/issues/7228)
before promising workflows.
