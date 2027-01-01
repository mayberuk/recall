# Documentation

recall searches every past coding-agent session on your machine. Claude Code and Codex CLI, from
any checkout of a repo, in about 30 milliseconds, with no index and nothing running in the
background.

This page is the whole reference. It is also served as
[plain markdown](/docs.md) if you would rather read it that way, or point an agent at it.

## Install

```
curl -fsSL https://raw.githubusercontent.com/mayberuk/recall/main/install.sh | sh
```

macOS, Linux and Windows. The script resolves the latest release, verifies its sha256 against the
published `checksums.txt`, and puts the binary in `~/.local/bin`. Set `RECALL_INSTALL_DIR` to put
it somewhere else, or `RECALL_VERSION` to pin a release.

It registers recall with nothing. Reaching your agent is a separate, deliberate step, described
under [Model Context Protocol](#model-context-protocol) below.

From a checkout instead:

```
go install github.com/mayberuk/recall/cmd/recall@latest
```

The first search builds an archive under `$XDG_DATA_HOME/recall`, or `~/.local/share/recall`. Set
`RECALL_HOME` to move it. It is a data directory rather than a cache: it outlives the raw session
store, which is the entire point, because agents delete old transcripts and the conclusions in
them are what you came back for.

## Which command answers which question

| You want to know | Command |
|---|---|
| which session was that | `recall find <query>` |
| what did we conclude | `recall turns <query>` |
| what did I type, in one session or one morning | `recall turns --session <id> --mine` |
| what was said around it | `recall show <session> [query]` |
| when did this come up | `recall when <query>` |
| where did that session leave off | `recall recap [session]` |
| how did that session behave | `recall stats <session>` |
| reopen that session in its own agent | `recall resume <session>` |
| have I hit this before, anywhere | `recall find <query> --all` |
| is the archive sound | `recall doctor` |
| am I on the latest release | `recall update --check` |

`recall guide` prints this same map at the terminal, plus how a query is read. It is one screen and
costs no search, which is why it is the one thing worth running before your first query.

## The commands

### `recall find`

Which sessions talked about something, and how much. Ranked by concentration, meaning hits per
conversation turn, so a session that was mostly about your topic beats one that mentioned it once
in passing.

```
recall find idempotency
recall find "build number" --since 2w
recall find bitrise --results --author assistant
recall find wallet --brief --all
recall find wallet --ids | head -1 | xargs recall show
```

### `recall turns`

The passages themselves, ranked across every session at once rather than session by session. Use
it when you want the answer, not the session that holds it. A turn's own worth leads the ranking;
the session's concentration breaks ties.

To find a command you once ran, add `--tools`. A tool call whose every match sits inside a search
(`rg`, `grep`, `ag`, `ack`, `ast-grep`, `git grep`, `git log -S/-G/--grep`, `find -name`, `recall`,
or an agent's own search tools) ranks below a call that ran the command. Nothing is hidden and no
count changes. Each segment of a chained command is judged alone, so `gh pr create | grep url` still
counts as running `gh pr create`.

```
recall turns "why did we pick bitrise"
recall turns agvtool --all --limit 3
recall turns codepush --author human --since 1m
```

With no query, `turns` lists the matching turns in time order, oldest first. Give it at least one of
`--session`, `--since` or `--until`; `--mine`, `--author`, `--branch`, `--agent`, `--tools`,
`--results`, `--limit` and `--chars` apply as usual. When more turns remain, the footer prints the
command for the next page (`--skip N`). Over MCP, leave `query` out of `recall_turns` and pass
`skip`. Each page is read from the archive as it is at that moment, so turns archived in between can
shift the next page.

```
recall turns --session 5fd86b00 --mine
recall turns --mine --since 2026-08-01T09:00 --until 2026-08-01T12:00
```

### `recall show`

One session, with the turns around a match, so a conclusion arrives with the reasoning that led to
it. Session ids match on any unique prefix.

```
recall show 5fd86b00
recall show 5fd86b00 "build number"
recall show 5fd86b00 --turn a1db2039
recall show 5fd86b00 bitrise --results --around 5
```

### `recall when`

Places a topic in time: first said, last said, and a per-month histogram of the months between.
Chronological rather than ranked, for answering "when did we first hit this" rather than "who said
it best".

```
recall when flipper
recall when "retry budget" --all
```

### `recall recap`

Where a session stands, without asking the session. Run from any terminal, it prints two parts. The
first is read directly and never written by a model: the agent, the checkout and branch the session
recorded, when it started and last did anything, how many turns it has, and the checkout's current
`git status --short --branch` if the directory still exists. The second is a short narrative from a
small model: what the session is about, what was decided, what is still open or waiting on you, and
the last request and last reply in a line each.

```
recall recap                  # the newest session in this repo, other than the one you are in
recall recap 5fd86b00
recall recap --all            # the newest session on the machine
recall recap 5fd86b00 --input-budget 12000
recall recap 5fd86b00 --model-cmd "claude -p --model sonnet"
```

The model never states status. Its prompt forbids saying that work is done, merged, deployed or
passing, and the model is not shown the checkout's state; the only state in the output is the facts
part, and if the narrative uses a status word anyway (merged, released, passed) the footer lists it as repeated, unchecked talk. It is shown the session's first request and the newest turns that fit `--input-budget`
(default 6000 tokens, counted at four bytes each), and the footer says how many turns in between were skipped. The first request and the user's newest request are always sent, cut to fit the budget when they are long.

The narrative is the one part of recall that sends session text off the machine. The model command
receives the excerpts, and the default, `claude`, sends them to Anthropic. Run it only on sessions
you are willing to send there, or name a local model with `--model-cmd`.

The narrative costs model tokens, a few tenths of a cent a call by default. recall runs the model
as a command and sends the prompt on stdin: `claude -p --model haiku --effort medium` unless
`--model-cmd` or `RECALL_RECAP_CMD` names another, which is split on spaces and quotes and run
without a shell. A command that prints plain text works; one that prints Claude Code's JSON result
also reports its cost and tokens, which the footer states. If the command is missing, fails or
times out (`--timeout`), the facts still print with a line saying why, and the exit is `6` for a
missing command and `7` for a failure. The reason is the exit code or the fact that the model
reported an error, never the command's own output, which can quote the transcript; and the footer
names an override command by its program and the number of arguments it hides, because arguments
can carry a key. `recap` is not offered over MCP, because it spends tokens
the caller did not budget.

### `recall stats`

How one session behaved, in at most fifteen lines, for Claude Code and Codex: when it ran and on
which models, its tool calls and how many failed, its three largest tool outputs, its tokens and the
largest context one request carried, its compactions, and its subagents. `--json` carries the same
facts, with every tool and every compaction.

```
recall stats 5fd86b00
recall stats 5fd86b00 --json
recall stats 019b2389-e4b6 --provider codex
```

It reads the session's own transcript, because the archive holds none of this, so a session whose
transcript has been deleted exits `3` with `source_vanished`. A figure the transcript does not hold
prints as "not recorded" and is null or absent in JSON, never zero.

- A usage record is counted once per message id and a tool call once per call id, so records
  repeated by streaming, resuming or forking do not add up twice.
- A call failed only if its record marks it as an error. The text of a result is never judged.
- Everything but the subagent lines is the session's own thread. Subagent tokens are never added to
  the total.
- `input` leaves out what was read from or written to the cache, for both agents.
- Codex records whether a command, file change or MCP call failed, but not whether the model's own
  call around it did, so those are counted on their own line. Its token total is the last running
  total it wrote, which leaves out the requests that compacted the context.
- A large output is named by the turn `recall show --turn` opens, or by its call id where recall
  archives no turn for it.

### `recall resume`

Prints the shell command that reopens a session in the agent it ran under — its own CLI's resume
flag or subcommand, with the session id, and a `cd` into the directory it started in when one was
recorded. It prints the command rather than running it, so pipe it into `eval`:

```
recall resume 5fd86b00
eval "$(recall resume 5fd86b00)"
```

A Claude Code session resumes as `claude --resume <id>`, a Codex session as `codex resume <id>`.
If the recorded directory no longer exists, or none was ever recorded, `resume` still prints the
command — a missing directory is not a reason to withhold a session id the caller can still use —
and says which of the two happened on stderr, since the one-line stdout form has no room for
prose and must stay eval-safe. `--json` and `--format jsonl` carry the same note in the `notes`
field of the response body instead.

### `recall doctor`

Archive integrity, coverage boundaries, and format drift. Reports what the archive holds, how
current it is, and any record types this build has never seen. Run it when an answer looks wrong.

### `recall ingest`

Takes every session file into the archive now and prints, for each folder, how many are archived of
how many are on disk: chats, their subagents' transcripts and moved tool output. It exits non-zero
if one disappeared or could not be read. A search does the same taking in; this is for running on a
timer, so that nothing is deleted before it was read.

### `recall update`

Replaces this binary with the latest published release, verifying its sha256 against the release's
own `checksums.txt` first. `--check` reports what is available and installs nothing.

```
recall update
recall update --check
```

A binary built from a checkout reports `dev` rather than a version, and `recall update` declines to
replace it: it was compiled on purpose, and overwriting it would throw away whatever was being
tested.

### `recall guide`

The map above, plus query semantics, printed to the terminal. Written for an agent that will not
open a documentation page but will run one command whose output then sits in its context for the
rest of the session.

```
recall guide
recall guide --brief
```

`--brief` prints the compact page instead: how a query is read, what is searched, and the
footer contract, without the command map or the recipes. It is the same page an MCP client's
first searching tool call already carries inline, so a client that reads it that way never needs
to call `recall_guide` at all; `recall guide` alone still prints the full page.

## How a query is read

Terms are **ANDed**. When no turn carries them all you get the turns carrying the most, and a line
saying which terms were dropped. A query that misses does not come back silently empty.

Matching is case-insensitive and matches inside words: `build` finds `iosBuild`, and a camelCase
or acronym boundary ranks that match as a whole word, not a lesser inside match.

- `"quoted words"` match as a phrase.
- `--all-terms` requires every term, returning nothing rather than the best partial match.
- `--not <term>` skips turns carrying that term. Repeatable.
- `--exact` matches literally: no stem expansion, no near-neighbor correction, no synonym table.

A term no turn carries may be corrected to a one-edit neighbor the corpus actually has, and the
footer names the substitution; a neighbor two edits away is only ever suggested, never
substituted. A small shipped synonym table also searches the other spelling of some terms
(`auth`/`authentication`, `db`/`database`, and a few dozen more curated pairs), matched only as a
whole word, and the footer names the table and its version when it fires. The table is curated
and shipped, never learned or derived from a corpus, so the same query answers the same way on
any machine.

Session ids match on **any unique prefix**, so `recall show 5fd86b00` is enough.

Wherever a session is named (`show`, `recap`, `resume`, `--session` and the MCP equivalents), a
RuCode thread id works too: a full UUID, or one starting `thread:`, `mcp:`, `import:`, `codex-run:`
or `workflow:`, written as RuCode wrote it (`%3A` stays). So does a
`t3-thread://v2/<environment>/<thread>` link, alone or as `[title](link)`. recall tries it as a
session first; if nothing matches, it asks `t3 thread show` for the thread's sessions. `--session`
matches all of them, while `show`, `recap` and `resume` use the newest one in the archive and name
the others. This needs `t3` (on `PATH` or under `~/.t3/runtime/versions`) and a RuCode release
that reports a thread's `sessionIds`. A thread t3 does not know may be on another machine, where
RuCode's `t3_thread_read` can read it.

## What is searched, and what is not

Claude Code moves long tool output into `tool-results` files beside the transcript and keeps only
its start. recall reads those files whole, as tool output (`--results`). Images are not read.

By default recall reads **conversation only**: what you and your agent said to each other. That is
about 3% of what Claude Code writes to disk, and almost always the part you want. The rest is tool
output stored twice and thinking-block signatures.

| Flag | Adds |
|---|---|
| `--results` | tool output |
| `--tools` | tool invocation lines; a call that only searched for your words ranks below the one that ran them |
| `--all` | every repo on the machine, not just this one |
| `--include-self` | the session asking the question |
| `--include-recall` | recall's own recorded commands and output |

Scope is **the current repo, across all its checkouts**. recall resolves a repo by its git remote
rather than its path, so one query reaches every clone and worktree. This is the reason the tool
exists: coding agents key transcripts by checkout path, so one logical repository sprawls across
directories and a path-scoped search silently misses.

## The coverage contract

Every searching command ends in a `──` footer naming what it left out: tier, scope, exclusions, how
current the archive is, and what the answer cost to produce.

```
── 3 sessions · 3 searched · conversation only — tool output NOT searched (--results)
── live to 2026-05-12 · archived before that · refreshed just now
── scanned 3.0 KB · 14 turns · 7 ms
── 1.0 KB · ~264 tokens
```

**If the footer does not mention a narrowing, that narrowing did not happen.** That is a contract,
not a courtesy. It is the reason you can trust a zero-result answer: a miss means the thing is not
there, not that recall quietly declined to look.

The last line prices the answer in tokens, because checking an old decision should be cheaper than
redoing it. `--budget` shapes the output to roughly a token count instead of refusing;
`--max-bytes` refuses outright above a byte ceiling.

## Filtering

These apply to `find`, `turns` and `when`.

| Flag | Effect |
|---|---|
| `--since`, `--until` | `2w`, `3d`, `12h` or a date |
| `--author` | `human`, `assistant`, `agent`, `system` or `unknown` |
| `--mine` | only turns you typed; the same as `--author human`. In RuCode, those its database records as typed |
| `--agent` | only turns from a subagent whose name contains this |
| `--branch` | only turns recorded on this git branch |
| `--repo` | search this repo identity instead of the current one |
| `--session` | one session, by id or unique prefix |
| `--sort recent` | override the verb's own order |

## Shaping the output

| Flag | Effect |
|---|---|
| `--limit` | most sessions, or passages for `turns` |
| `--hits` | most matched turns per session |
| `--brief` | one line per session, no snippets |
| `--chars` | most characters quoted per turn; `0` for the whole turn |
| `--around` | turns of context each side of a match, for `show` |
| `--full` | the whole session, for `show` |
| `--budget` | shape output to roughly this many tokens rather than refusing |
| `--max-bytes` | refuse to emit more than this many bytes; default 65536 |
| `--color` | `auto`, `always` or `never`; auto colours a terminal and nothing else |

Colour may add to an answer but never subtract from it. Stripping the escapes reproduces the plain
bytes exactly, which is why every size recall reports stays honest with colour on. It is also
structurally unable to reach `--json`, `--format jsonl`, `--ids` or the fzf record stream.

`recall guide --brief` is the one place `--brief` means something else: not one line per session,
but the compact guide page in place of the full one. See [`recall guide`](#recall-guide) above.

## For calling agents

### Exit codes

| Code | Meaning |
|---|---|
| `0` | hits |
| `1` | nothing matched |
| `2` | bad usage; the message names the valid flags |
| `3` | archive problem |
| `4` | output refused, because it breached `--max-bytes` |
| `6` | a required external tool was missing (`recap`'s model command) |
| `7` | anything else, including a model command that failed |

Exit `1` is a real answer, not an error. Branch on it rather than treating it as a failure.

### Machine-readable output

`--json` emits one object. `--format jsonl` emits one record per line, which is what you want when
piping into something that reads a stream. `--ids` prints session ids only, one per line, for
`find`, and `session:uuid` citations for `turns`.

```
recall find wallet --ids | head -1 | xargs recall show
recall turns "retry budget" --format jsonl
```

Every machine format carries the same coverage block the text footer states. It is a field, not a
comment, so a caller can assert on it.

### Choosing a provider

`--provider` picks whose transcripts are read at all: `auto`, an agent name, or `all`. Every verb
resolves through it. `--agent` is a different thing: it filters by subagent name *within* whatever
the provider selected.

| Agent | Session store | Status |
|---|---|---|
| Claude Code | `~/.claude/projects` | read |
| Codex CLI | `~/.codex/sessions`, or `$CODEX_HOME` | read |
| Gemini CLI, Cursor | not read | detected, falls back to Claude Code and says so |

## Model Context Protocol

Your agent can search its own history without you shelling out.

```
recall mcp install <client>
```

Supported clients: `claude-code`, `codex`, `gemini`, `copilot`, `cursor`, `opencode`, `windsurf`.

`recall mcp config <client>` prints the same entry and **writes nothing**, if you would rather
paste it yourself. `--dry-run` prints every path an install would create or modify and writes none
of them. Any file recall merges into is copied to `<path>.recall-backup` first.

An install stops rather than overwrite a `recall` entry that already exists and differs from the
one it would write, because that entry may be pointing at a build you chose. `--force` replaces it.

### The five tools

| Tool | Answers |
|---|---|
| `recall_guide` | how a query is read, and which tool answers which question |
| `recall_find` | which sessions talked about something, and how much |
| `recall_turns` | the passages themselves, ranked across every session at once |
| `recall_show` | what was concluded, with the turns around it |
| `recall_when` | first said, last said, and the months between |

All five are **read-only**, and each runs the CLI verb it is named after, so a tool call and a
command line can never disagree about what the corpus holds. Every tool result carries the same
coverage block, so an agent can read what was skipped rather than assume nothing was.

Search defaults to the current repo. Pass `all: true` to reach every repo on the machine.

A searching tool call that names no `budget` still gets one: 4000 tokens by default, so an answer
never lands unshaped in a session's context. The CLI's own default is `0`, which refuses outright
above `--max-bytes` instead. A human typing `--budget` always means it, but an agent that says
nothing has no such intent to preserve. An explicit `budget`, including one larger than the
default, always wins, and the coverage footer names `--budget` when it shaped the answer.

The first `recall_find`, `recall_turns`, `recall_show` or `recall_when` call of a server process
also carries a compact guide ahead of its own answer, the same page `recall guide --brief`
prints, so a client reaches for recall correctly from its first call without a round trip to
`recall_guide` first. That happens once per process, not once per call.

## Staying current

recall makes **no network request of any kind** except from two verbs you type for that purpose:

| Verb | What it does |
|---|---|
| `recall update` | resolves the latest release, verifies its sha256, replaces the binary |
| `recall update --check` | resolves the latest release and stops |
| `recall doctor` | refreshes the cached version number, silently, at most once a day |

Nothing in recall itself opens a socket. The one verb that sends session text anywhere is `recall
recap`: it pipes excerpts of one session to a model command, which sends them to its provider (see
[`recall recap`](#recall-recap)). A search reads a small file next to the archive and never asks
anybody, which is why a search still costs what the benchmarks say it costs, and why there is still
no daemon and no background process.

When that cached file records a newer release, commands print one line about it **on stderr**, only
when stderr is a terminal, and at most once a day. It never touches stdout, so it cannot land in a
piped answer, a `--json` document, or an agent's context.

What a check sends is an ordinary HTTPS GET to `api.github.com`, which reveals your IP address and
the request's user agent, the same as visiting the releases page in a browser. It sends nothing
about your machine, your repos, or anything recall has read. Set `RECALL_NO_UPDATE_CHECK` to any
non-empty value and neither the check nor the notice happens at all.

Package managers work too: re-running `install.sh` replaces the binary the same way.

## Interactive, with fzf

```
source shell/recall.zsh
recall-fzf idempotency
```

Type and the list re-searches. `ctrl-o` opens the whole session in your pager; `enter` prints its
id and exits, so it composes with everything above. fzf's own matching and sorting are turned off,
because recall did both already and letting fzf re-sort would discard concentration ranking.

## Environment

| Variable | Effect |
|---|---|
| `RECALL_HOME` | where the archive lives; defaults to `$XDG_DATA_HOME/recall` or `~/.local/share/recall` |
| `RECALL_INSTALL_DIR` | where `install.sh` puts the binary; defaults to `~/.local/bin` |
| `RECALL_VERSION` | pin `install.sh` to a release instead of the latest |
| `RECALL_AGENT` | default provider, overridden by `--provider` |
| `RECALL_CLAUDE_EXTRA_DIRS` | more Claude Code `projects` folders to read besides the main one: a `PATH`-style list, globs allowed; links to one folder count once |
| `NO_COLOR` | set and non-empty disables colour, as does `TERM=dumb` |
| `RECALL_NO_UPDATE_CHECK` | set and non-empty disables the version check and its notice |

## Questions

### What is recall?

recall is a Go command line tool that searches every past coding-agent session transcript stored on
your machine, from Claude Code and Codex CLI, and returns the sessions or the passages that talked
about a topic. It is also a Model Context Protocol server, so a coding agent can search that
history itself, mid-task, without you pasting anything.

### How fast is recall?

A typical search takes about 30 milliseconds against a store of 143 real conversations totalling
1.52 GB, measured start to exit. Including tool output takes about 93 ms, and a search that matches
nothing takes about 113 ms, because every byte has to be read before it can be ruled out. The
reproducible figures, against a corpus generated from a fixed seed, are on the
[benchmarks page](https://recall.mayberuk.com/bench/).

### Does recall need an index?

No. There is no index to build, rebuild or keep current. recall reads the whole store on every
query, which is why a conversation from ten minutes ago is findable immediately, why there is
nothing to go stale, and why nothing runs in the background.

### Does recall send my conversations anywhere?

Searching does not. Every search runs on your machine against your own files. There is no account,
no upload, no telemetry and no background process. The one network call in recall itself is
`recall update`, which asks the GitHub releases API which version is current, and only when you
type it. Setting `RECALL_NO_UPDATE_CHECK` to any non-empty value turns that off too, after which
recall opens no socket at all.

The exception is `recall recap`, which you run on purpose. It pipes excerpts of one session (its
first request and its newest turns, up to `--input-budget`) to a model command, by default
`claude -p --model haiku`, and that command sends them to its provider. To keep everything on your
machine, don't run `recap`, or point `--model-cmd` or `RECALL_RECAP_CMD` at a model that runs
locally.

### Which coding agents does recall work with?

It registers itself as an MCP server with Claude Code, Codex CLI, Gemini CLI, GitHub Copilot CLI,
Cursor, OpenCode and Windsurf, using `recall mcp install <client>`. The transcripts it reads are
written by Claude Code and Codex CLI; other clients call it as a server rather than being read from.

### What does recall search by default?

Conversation turns only, meaning what you and your agent said to each other. Tool output is most of
a session store and is searched only with `--results`; tool command lines only with `--tools`.
Every answer ends with a footer stating exactly which of those narrowings were applied, so a
narrowing you did not ask for cannot happen quietly.

### Does recall work from any checkout of a repository?

Yes, and it is the reason the tool exists. Coding agents file transcripts by checkout path, so one
repository sprawls across clones and worktrees and a path-scoped search silently misses. recall
resolves a repository by its git remote instead, so every checkout of it is one history, including
branches you have since deleted.

### Where does Claude Code store its session history?

In `~/.claude/projects`, as one JSONL file per session, in a directory named after the checkout the
session ran in. That last part is the problem recall exists to solve: the same repository cloned to
two paths produces two directories, and anything that searches by path sees only one of them.

### Where does Codex CLI store its sessions?

In `~/.codex/sessions`, or under `$CODEX_HOME` if you have set it. recall reads both stores and
`--provider` picks which, so one query can cover whichever agent you were using at the time.

### How do I search my Claude Code chat history?

`recall find <words>` from anywhere inside the repository. There is nothing to set up per project
and no index to build first, and the words do not have to be the ones you used: `build` finds
`iosBuild`, and a query that matches nothing comes back with the closest words that are in your
history.

### Can I get back a conversation Claude Code has deleted?

If recall saw it, yes. Claude Code removes transcripts after 90 days. recall's archive is a data
directory rather than a cache, so it keeps what it has already read after the raw file is gone.
`recall doctor` prints both boundaries: `live` is how far back the raw transcripts still reach,
`content` is how far back the archive does.

### Why can't I find a conversation I know I had?

Almost always because it happened in a different checkout, or a different repository. recall keys a
repository on its git remote, so every clone and worktree of the one you are standing in is already
covered; `--all` widens it to every repository on the machine. If a term is genuinely absent the
footer says so, and the miss path names the nearest words that are present.

### Is this just grep for my AI coding sessions?

Grep is where most people start, and it falls down on three things: the transcripts are JSONL with
tool output stored twice, so a raw match is mostly noise; they are scattered across a directory per
checkout, so one repository is many places; and grep cannot rank, so a session that was about your
topic does not come out above one that mentioned it once. recall strips, scopes and ranks, then
tells you what it left out.

### What does recall cost?

Nothing. It is free and open source under the MIT licence, with no paid tier and nothing to sign
up for.

## Reading further

- [Worked examples](https://github.com/mayberuk/recall/blob/main/docs/examples.md), real output for
  all six commands, reproducible with `scripts/demo.sh`
- [MCP integration](https://github.com/mayberuk/recall/blob/main/docs/mcp.md), every client's config
  path and exactly what `install` writes
- [For calling agents](https://github.com/mayberuk/recall/blob/main/docs/agents.md), the contract in
  full
- [Benchmarks](https://github.com/mayberuk/recall/blob/main/bench/RESULTS.md), 32 micro benchmarks
  and 48 end-to-end scenarios against a corpus you can regenerate
- [Changelog](https://github.com/mayberuk/recall/blob/main/CHANGELOG.md), worth reading before an
  upgrade
