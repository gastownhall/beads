# How an answer becomes markdown

> **Parked, 2026-12-10.** This stays an experiment on this branch. `text` stays the default.
> It is not in `bdp-cli.md` and not in 0.2.3. A rule is added only when someone using the
> mode meets a real answer that reads badly, not from discussion. It is looked at again after
> a few weeks of use.

An experiment. `bd --output-mode markdown` prints a BDP answer as markdown. The idea is Chris
Sells's. This file is the rule set as built, so it can be argued with. Nothing here is in
`bdp-cli.md`, and nothing here touches the wire.

Each pair of files under `testdata/` is one input and its exact output.

## What it is

- **A function of the value alone.** It needs no schema, so it works for an open type, an
  ad-hoc type, and a service that serves no type definitions. A schema may later improve the
  result (order, labels, summary columns, which strings are markdown). It is never needed.
- **For reading.** JSON is the form to parse. Markdown leaves things out (rule 2, rule 9) and
  is not meant to be read back.
- **The same bytes every time.** The same value and the same options give the same output.
- **The markdown is the output.** A pipe, a file and an agent get it as it is. On a
  terminal, bd shows a person a rendering of it, made by the renderer native `bd show`
  already uses for a description. The rules below are about the markdown.

The only things it knows besides the value: the URL of the scope the answer came from, whether
the value is a page, and whether the page is one resource's history.

## The rules

1. **A value appears as it is.** A string is not escaped and not cut short. A number prints
   as it was written. The one exception is `|` in a table cell, which prints as `\|`.
2. **Nothing to show, nothing printed.** `null`, `""`, `[]`, `{}`, and an object or list
   holding only those, are left out.
3. **A reference is its id.** An object with an `id`, and at most a `scope` and a `rev`
   beside it, prints as the id in a code span: `` `bd-42` ``, or `` `bd-42@r7` `` when
   pinned. A reference into another scope prints as a link to that resource, or with the
   scope named after it when the scope is not an address.
4. **What fits on a line is a bullet.** A boolean, a number, a one-line string, a reference,
   or a list of those: `- **key:** value`. A list is joined with commas. If an item holds a
   comma itself, the list is nested bullets instead.
5. **A small object nests under its key.** An object with no text of several lines and no
   list of objects, at any depth, prints as bullets nested under `- **key:**`.
6. **Everything else gets a section.** The member's key is the heading, one level below the
   section it is in. Inside one object the bullets come first and the sections after, each
   group in the order the answer gave.
7. **Text of several lines is markdown.** It prints as it is under its heading. Its own
   headings move down so they sit below that heading. A code fence it leaves open is closed,
   so it cannot swallow what follows.
8. **A list of objects is a table** when every member of every item fits in a cell (rule 4).
   The columns are the keys in the order they first appear. Columns are padded to one width,
   counted in code points, so the table also reads as plain text. A table that would be
   wider than 120 columns prints as numbered items instead (rule 10), each member labeled.
   A table with one column prints as bullets.
9. **A list of resources is the summary table:** `id`, `type`, then the title (or name),
   status and priority, with a column for each that some row fills. The other members are
   not shown. This is `bdp-cli.md` §5.1's table, with `type` added so a mixed list reads.
   Wider than 120 columns, it stays a table and loses its padding, so each row is one line.
10. **Any other list is numbered items,** each item's value nested in it by rules 4 and 5.
    This is the form a mixed list takes.
11. **A resource is a document.** Its title (or name, or id) is the top heading. The next
    line is its id, type and revision. Then its body, by rules 4 to 10. Four envelope
    members say how the resource is kept, not what it is, and are left out: `authority`,
    `provenance`, `createdAt`, `storageClass`. Anything else in the envelope (`metadata`,
    `retired`, a member this client does not know) goes below a rule at the end.
12. **A page is its items** as a list (rules 8 to 10), then a line: how many are shown, and
    the cursor when more remain. One resource's history leads each row with the revision and
    when it was committed.
13. **Headings stop at six.** Below that a heading is a bold line.

`bd show` adds one section of its own after the resource's, `RELATIONSHIPS`: a summary table
(rule 9) of the related resources, each row led by how it is related (`depends on`, `blocks`,
`parent`, ...), in the order native `bd show` prints its groups. Under the table it says what
is cut, unreadable or not shown. The heading is in capitals. A member's heading is spelled as
the member is, so the two cannot be confused.

## What is not settled

- **A mixed list of resources.** Rule 9 gives every list of resources the summary table.
  When the items share nothing, that is `id` and `type` and no more. Proposed, not built: the
  table only when every item has a title or a name; otherwise each item prints as a labeled
  entry (its id and type, then the members that fit on a line). No column is inferred.
- **`status` and `priority` are issue-shaped names.** Without a schema the summary cannot do
  better. A type that names its own summary members is what removes the guess.

- **Rule 1, no escaping.** A `*` or `_` in a title can change how it renders. The other
  choice is to escape every string, which is exact when rendered and noisy when read raw.
- **Rule 7, long text is markdown.** True for a bead's description and notes. Wrong for a
  log or a stack trace, whose line breaks a renderer will join. The other choice is to fence
  all long text until a schema says it is markdown.
- **Rule 9 hides members.** A page of issues shows five columns. Is that the right default,
  and should a type be able to name its own summary?
- **Rule 3 drops the scope** of a reference into the same scope. A foreign one is a link,
  which is long when read raw.
- **Padding.** Counting code points misaligns wide characters. It is still a valid table.
- **The width, 120.** It is a fixed number, not the terminal's width, so the output does
  not depend on where it is read.
- **One mode or two.** If markdown is liked, it should become what `text` means. Two human
  modes would mean two specs.
- **Which envelope members are quiet** (rule 11). The four are named in the transform, and
  only the JSON modes show them. Should a flag bring them back?
- **The terminal rendering** is bd's existing one, unchanged. Its look for tables and nested
  bullets has not been tuned for this.
- **`bd pull`** prints one line for each event in markdown mode, as in text. A stream has no
  document to lay out.
