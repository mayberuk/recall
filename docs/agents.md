# recall, for agents

Written for a coding agent calling `recall`: the exit codes, the machine-readable output forms,
and the coverage contract that makes an answer trustworthy. If you are an agent working *on*
recall's own source, you want [AGENTS.md](../AGENTS.md) instead.

- Run `recall guide` once at the start of a session that might need it, or call `recall_guide`,
  which returns the same page. One screen, no query cost, maps each question shape to its
  command.
- Exit codes: `0` hits, `1` the search ran and matched nothing, `2` bad usage (a wrong flag
  prints the valid ones), `3` the archive could not be read, `4` the answer was refused for
  being over `--max-bytes`, `5` the archive write failed, `6` a required external tool was
  missing, `7` anything else. Every non-zero exit also prints `ERROR_CODE=<slug>` on stderr.
- `recall recap [session]` answers "where did that session leave off" with facts read from the
  store and the checkout, then a narrative a small model wrote. It runs `claude -p --model haiku`
  (or `--model-cmd` / `$RECALL_RECAP_CMD`), so it spends tokens; it is not an MCP tool. Take state
  (branch, git status, turn counts, times) from the facts, never from the narrative, and read the
  footer for which turns the model saw. If the model command is missing or fails, the facts still
  print and the exit is `6` or `7`.
- `recall stats <session>` answers "how did this session behave" in at most 15 lines: times,
  models, tool calls and failures, the three largest tool outputs, tokens, compactions and
  subagents. It reads the transcript itself, so a deleted one exits `3` with `source_vanished`.
  A figure the transcript does not hold is "not recorded", and null or absent under `--json`; do
  not read it as zero.
- `--format jsonl` emits one JSON object per match plus a trailing coverage record, for a caller
  that wants to parse rather than read. `--json` emits a single object with the same information
  plus fields the text form only summarizes.
- Every searching command declares what it did **not** search (tier, scope, exclusions) in a
  `──` footer. If the footer doesn't mention a narrowing, that narrowing didn't happen. Treat
  the footer as the coverage contract, not decoration.
- A term no returned turn carries may be corrected to a one-edit neighbor the corpus actually
  has, and the footer names the substitution (`── no turn carries … instead …`); a neighbor two
  edits away is only ever suggested, never substituted. A small shipped synonym table
  (`auth`/`authentication`, `db`/`database`, and a few dozen more) also searches the other
  spelling of some terms, matched only as a whole word, and the footer names the table and its
  version when it fires (`── also searched … shipped synonyms, vN`). The table is curated and
  shipped, never learned or derived from a corpus, so the same query answers the same way on any
  machine. `--exact` turns off both.
- The footer's `── scanned …` line is what the search cost: bytes, turns, and wall clock.
  `--words` adds the words scanned and the lines carrying them. It is opt-in because counting
  them is a second pass over bytes already read; without it the line says nothing about words
  rather than reporting a zero you could mistake for an empty corpus.
- `RECALL_NO_STATS`, set to any non-empty value, leaves that line off the footer entirely and
  the `stats` object out of `--json` and `--format jsonl`. That is for a caller diffing two
  runs against each other, where a wall-clock figure can never be byte-identical.
- MCP searching tools apply a default token budget (4000) when a caller names none, so an
  answer never lands unshaped in a session's context; the CLI's own default is 0, which refuses
  above `--max-bytes` instead of shaping. An explicit budget, including one larger than the
  default, always wins, and the footer names `--budget` when it shaped the answer.

## Choosing whose transcripts to read

Two agents are registered: **Claude Code** (`~/.claude/projects`) and **Codex CLI**
(`~/.codex/sessions`, or `$CODEX_HOME/sessions`). A Codex archive lives separately, under
`agents/codex/` inside the archive directory, so an existing Claude Code archive never needs to
rebuild to pick up the second agent.

By default every registered agent that has sessions on this machine is searched, whichever one
is asking: the answer may be in another one's session. An agent counts if its session store exists,
or if recall already holds an archive of it.

`--provider` narrows the run: an agent name (`claude-code`, `codex`) pins one, `all` reads every
agent, and `auto` (the default) is every agent unless `RECALL_AGENT` names one. `RECALL_AGENT` is
the same choice as an environment variable, for a caller that can't pass a flag, and the flag wins
if both are set. `--provider` is a different flag from `--agent`: `--agent` narrows results to a
subagent nickname *within* whichever corpus was already chosen, it does not choose the corpus.

When more than one agent was searched, every result names its own: in the header line, and as
`provider` in `--json` and `--format jsonl`. When a run was narrowed, the footer says which agents
were not searched. Naming an agent this build has no reader for is refused: `--provider gemini`
exits 2 with `ERROR_CODE=arg_error` rather than answering out of another agent's corpus under
Gemini's name.

An agent whose sessions or archive cannot be read does not stop a search of the others: stderr and
the footer name it and say why. The command fails, with that agent's error and exit 3, when it was
the only one asked for or the only one there is, or when nothing was found in the rest.

The calling session is left out of its own searches, found through `CLAUDE_CODE_SESSION_ID`,
`CODEX_THREAD_ID` and `CODEX_SESSION_ID`.

## Who sent a message

`--author` takes `human`, `assistant`, `agent`, `system` or `unknown`. `agent` is a subagent's
turn, or a message another agent sent the session.

A transcript says nothing about who sent a message RuCode delivered, so recall reads the words
RuCode puts before or after it: another agent's is `agent`, and a RuCode notice or a scheduled
prompt is `system`. For the rest it asks RuCode's database
(`$T3CODE_HOME/userdata/statev2.sqlite`, by default under `~/.t3`) which messages were typed into
RuCode's web or mobile app, and those are `human`. A transcript and the database share no message
id, so a message is matched by its session, its words and the hour after it was sent.

A turn that would read as the user's is taken off them in two cases. A slash command reads as typed
whoever sent it, so it is `agent` when the database records that an agent or a schedule sent it. An
entry an older recall archived as the user's, opening with RuCode's sender line, takes the sender
the line names.

What nothing proves stays `unknown`. It is often the user's, and it ranks like a typed message:

- a message RuCode's server or Resume button sends, a guest's, or one sent through a tool
- a queued message someone edited, and everything typed in that chat for a day after an edit,
  because any agent can edit the queue and a later delivery can hide which message it changed
- one RuCode put other words in front of, such as coordinator instructions, a restart note or the
  history it hands to a session that takes a thread over
- one whose words someone other than the user also sent in that session (for a slash command,
  within the same hour)
- one that is only a quote or an attachment, or that waited more than an hour to be delivered
- one from a session this database does not list, such as another machine's or login's

Some messages can still read as the user's when someone else sent them:

- what an agent types into RuCode's web app in a browser, which the database records as the user
- a slash command an agent or a schedule sent, when this database holds no record of it
- one with no sender line that an older recall archived as the user's
- what an app embedded in a chat sends once you approve it, or a plugin card when you click it
- a queued message an agent edited that RuCode fed into a running turn more than a day later
- a slash command an agent edited into your queued message

What you quote or attach is searched as part of your message, whoever first wrote it. A message you
end by quoting RuCode's sender line is read as that sender's.

The lookup runs `sqlite3`, opens the database read-only and stores nothing in recall, so it covers
messages already archived. While RuCode is not running, opening its database can leave SQLite's
`-wal` and `-shm` files beside it. `--mine` returns only what was typed, and the footer counts the
messages of unknown sender it left out, and says how many are in sessions the database does not
list. Without a database, answers are as before. With one that cannot be read (locked, slower than
10 seconds, another layout, no `sqlite3`), the footer says why.
