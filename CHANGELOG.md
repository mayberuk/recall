# Changelog

All notable changes to this project are documented in this file.

The format is based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/).

## [Unreleased]

## [1.8.0] - 2027-01-01

In RuCode, other agents' messages reach a session looking like yours; this release tells them apart.

### Added

- **`--mine` works in RuCode.** recall asks RuCode's database who sent each message, read-only,
  and counts as yours only what was typed into RuCode's web or mobile app. It needs the `sqlite3`
  program; without it, or without a database it can read, answers are as before and the footer says
  what could not be looked up. Messages already archived are covered, with no rebuild.

### Fixed

- A message whose sender line RuCode puts after the text, as it does when the text starts like a
  command, is the agent's or a scheduled prompt's, not of unknown sender.
- A scheduled prompt is `system`.
- A slash command an agent or a schedule sent through RuCode is `agent`, not yours, where RuCode's
  database records it.
- A message an older recall archived as yours, opening with RuCode's sender line, is the sender's.

## [1.7.0] - 2026-12-30

Claude Code deletes a session's files after `cleanupPeriodDays`; this release is about the archive
holding all of them first.

### Added

- **`recall ingest`** takes every session into the archive now and prints, for each session folder,
  how many chats, subagent transcripts and tool outputs are archived of those on disk. It exits
  non-zero when a file could not be read or vanished first.
- **More Claude Code folders.** `RECALL_CLAUDE_EXTRA_DIRS` lists session folders read besides
  `~/.claude/projects`: a path list whose entries may be globs. Each real folder is read once, and a
  session found in two is stored once.
- **Long tool output is archived whole.** Claude Code moves it out of the transcript into files
  under the session's `tool-results` folder, which recall did not read. `--results` now searches
  them.

### Fixed

- A run removes the temp files that a killed run left in the archive folder, once they are a day
  old, on Linux and macOS.

## [1.6.0] - 2026-12-24

### Added

- **`recall turns` with no query lists turns in time order**, oldest first, filtered by `--session`,
  `--since`, `--until`, `--mine` and the other narrowing flags, with `--skip` for the next page.
  `--mine` leaves out messages sent through RuCode, whose sender is not recorded. MCP
  `recall_turns` no longer requires `query`.
- **A RuCode thread id or `t3-thread://` link works wherever a session id does**: `show`, `recap`,
  `resume`, `stats`, `--session` and the MCP equivalents. Ids starting `thread:`, `mcp:`, `import:`,
  `codex-run:` or `workflow:` and `[title](t3-thread://…)` links count too. `--session` matches all the thread's sessions; the
  others use the newest archived one and name the rest. It asks `t3 thread show`, and needs a RuCode
  release that reports `sessionIds`.
- **The command you ran ranks above searches for it.** With `--tools`, a tool call whose every
  match sits inside a search (`rg`, `grep`, `git log -S`, `find -name`, `recall`, the Grep and Glob
  tools and the like) ranks lower. Nothing is hidden and no count changes.
- **`--since` and `--until` take a time of day** (`2026-08-01T09:30`, UTC) and ages in minutes
  (`45min`).
- **`recall mcp serve --tools find,turns,show`** offers only the tools it names.
- **Messages sent while an agent is working are kept.** Claude Code records them apart from the
  rest of the conversation, and recall skipped them.
- **A new author, `unknown`, shown as "unknown sender".** RuCode records no sender for what it
  delivers, so your messages there were counted as the harness's and ranked at a quarter weight;
  they now rank like a typed message. `--mine` still returns only what you typed, and the footer
  says how many messages of unknown sender it left out. `--author unknown` returns them.
- **RuCode's own words say who else wrote.** A message another agent sent is filed `agent`, from
  the line RuCode puts first on it, and RuCode's notices (wake digests, pull request updates,
  delegated task results, restart notes) are filed `system`. The same goes for the Codex sessions
  RuCode started, where all of these counted as yours. `recap` reads another agent's messages to a
  session, which it skipped as subagent traffic, and counts them apart. `find`'s "from subagents"
  still counts only subagents.
- **Codex `exec` calls and their output are archived**, under `--tools` and `--results`. Only
  `function_call` records were read before, which left out most of Codex's tool output.
- **`recall stats <session>`** says how a Claude Code or Codex session behaved, in at most fifteen
  lines or as `--json`: its times and models, tool calls and failures, the three largest tool
  outputs, tokens and the largest context of one request, compactions, and subagents. It reads the
  session's own transcript, counts each request and each tool call once, and prints "not recorded"
  for a figure the transcript does not hold.

### Changed

- **The footer prints the date of a `--since` or `--until` age in UTC**, no longer in local time.
- **Every agent is searched by default.** With no `--provider` and no `RECALL_AGENT`, or either set
  to `auto`, a command reads every agent that has sessions on the machine, not only the one asking.
  When it read more than one, each result names its agent (`provider` in JSON), and a narrowed
  search says in the footer which agents it left out. A Codex session's own id is now left out of
  its searches, as a Claude Code one is. An agent that cannot be read is named on stderr and in the
  footer, and the others are searched; if they hold nothing, the command fails rather than report
  no hits.
- **The first command after upgrading takes longer, once.** It reads the transcripts still on disk
  again, so that past sessions get the changes above, and says so on stderr. A turn whose
  transcript is gone is left exactly as it was. A transcript that cannot be read then, or a
  session folder that is not there, is read once it can be.
- **Codex's injected instructions are no longer yours.** `AGENTS.md`, the environment block and
  skill bodies are filed as `system`. Rollouts from Codex 0.72 carry nothing to tell them apart
  and are unchanged.
- **Searches are faster.** End to end on a 6.15 GB session store, 1.5.0 against this: 105 → 47 ms
  over the conversation, 211 → 75 ms with tool output, 253 → 86 ms for a search that finds nothing.
- **Memory grows far more slowly than the archive.** Every command used to read whole tier files into
  memory; now a pass reads 256 KB blocks into buffers it reuses, keeps 80 bytes for each matching
  turn, and reads back the text of only the turns it prints. Answers are unchanged, byte for byte,
  but for the count corrected below and, in a search over several agents, hits that tie: those now
  come agent by agent. A turn longer than a block makes that block longer, so those over 1 MB are
  read one at a time into one set of buffers, not one for each core: a search of sessions with an
  8 MB message in one of every four peaks at 31 MB.
  Peak memory, 1.5.0 against this:

  | | 1.4 GB archive | 5.3 GB archive |
  |---|---:|---:|
  | `find memory --all` | 743 → 51 MB | 2.8 GB → 58 MB |
  | `find auth --all --results` with two `--not` terms | 1.3 GB → 56 MB | 5.1 GB → 58 MB |
  | `find a --all --results --tools`, which matches nearly every turn | 1.6 GB → 78 MB | 6.2 GB → 189 MB |
  | `show <session> --results` | 1.1 GB → 35 MB | |
  | `recall mcp serve`, 20 s after six calls | 2.0 GB → 21 MB | |

- **A first build works in bounded memory too.** Transcripts are read in parallel with at most 64 MB
  of text waiting to be archived, and what is new is sorted in 64 MB runs on disk, beside the
  archive, and merged. A 5.2 GB session store peaks at about 400 MB where it took 3.0 GB. `recall doctor`
  streams its checks and its rebuild the same way.
- **The MCP server gives memory back.** One second after the last call it returns what the answer
  used to the system. A client keeps a server running for every open session, so this was paid many
  times over.
- **Text a transcript already holds is not archived a second time.** Claude Code writes
  `api-request-blob` records that repeat earlier messages and tool results. A block of text the
  same file held within the previous 1 MB is now left out of them, so it no longer turns up as a
  second hit, and a 5.2 GB session store archives to 1.02 GB instead of 1.39 GB. Text those
  records alone carry, such as system reminders, is still archived, and nothing already archived
  is removed.
- **A repair keeps every turn that can still be read.** A tier file that had lost its end, or whose
  block table was damaged, was rebuilt from nothing, dropping every turn whose transcript was gone,
  and one damaged spot could leave made-up turns behind it. `recall doctor` now goes by the turns
  themselves: it keeps each one the damage did not touch. An ordinary update that meets damage in a
  tier it has to rewrite stops and says so, where it used to drop the turns past it.
  A turn that only looks like one, in the bytes damage left behind, is told apart by its author and
  time as well as its ids, and a long damaged stretch no longer makes the repair slow: 0.7 s for a
  510 MB file with one.
- **An archive written by 1.0.0 keeps its turns.** Its files hold the same turns without a block
  table. They are now read and rewritten in the current format, where they were taken for damage and
  rebuilt from the transcripts still on disk.

### Fixed

- **A suggested command survives the shell.** A query or flag value holding `;`, `&`, `|`,
  parentheses, a glob or a newline is now quoted.
- **A build of a store with one very long transcript no longer holds every other one in memory
  while it waits.**
- **Skipped turns are counted once.** A search that found nothing, or not everything, reads the
  archive again for words close to the query, and the footer added up the turns of your own session
  and of recall's own output on every pass: "6 turns were skipped" could mean two.
- **A disk error while reading the archive is reported as one.** It passed for damage, and the update
  that followed could archive the turns it had failed to read a second time.
- **A server's first search sees turns another process has just archived.** It could miss them until
  its second.
- **Suggestions for a misspelt word do not depend on the number of cores.** They could, when more than
  4,096 different words came close to it.

## [1.5.0] - 2026-12-20

### Added

- **`recall recap [session]`: where a session stands, without asking the session.** The first part
  is read directly: agent, checkout and branch, first and last activity, turn counts, and the
  checkout's current `git status --short --branch` when the directory still exists. The second is a
  narrative a small model writes from the session's first request and its newest turns that fit
  `--input-budget`: what it is about, what was decided, what is open, the last request and the last
  reply. The prompt forbids status claims and the model is not shown the checkout's state, so the
  facts are the only state in the output; if the narrative uses a status word anyway, the footer lists it. The footer names how many turns the model saw and how many
  it skipped, the command used, and the cost and tokens the command reported. With no session it
  takes the newest in the repo other than the caller's own (`--all`, `--repo`, `--include-self`).
  The model is an external command, `claude -p --model haiku --effort medium` by default, with the
  prompt on stdin; `--model-cmd` or `RECALL_RECAP_CMD` replaces it. If the command is missing or
  fails the facts still print with the reason, and the exit is `6` or `7` (new error code
  `model_failed`). It is the one verb that sends session text off the machine: the excerpts go to the
  model command, and the default sends them to its provider. Don't run it, or point `--model-cmd`
  at a local model, to keep them here. A failure's reason is the exit code, never the command's
  own output, and an override command is named without its arguments. No new dependency, no cache,
  and not an MCP tool.

## [1.4.0] - 2026-12-12

### Changed

- **A ranked search carries one hit per matched turn, not one per match.** `find`, `turns` and
  `when` only ever print a turn's best match and how many it holds, yet a broad query carried
  every match through deduplication, grouping and collapse: 8.1M hits for 203k turns. Each hit now
  stands for its turn's matches and every count is weighed by them, so the rankings, counts and
  printed turns are unchanged. `find e --all --results` went from 315 s and 43 GB to 3.6 s and
  5.0 GB, and `find x --all --results --tools` from 50 s and 8.2 GB to 3.4 s and 6.1 GB. `show`
  still sees every match.
- **A repo-scoped search decodes only the blocks that can hold its repo.** Each base tier file
  gets a small `.repos` summary beside it, naming the repos in each of its 256 KB blocks and bound
  to the exact file it describes, by inode, size, mtime and a hash of the block table. `find`,
  `turns` and `when` in a repo decode the blocks it names plus the tail, and filter as before. A
  summary that is missing, damaged, stale or names an unknown tier means that tier is read whole.
  A miss or a partial match still reads the whole archive for the elsewhere probes, from the same
  files. On a 1.9M-turn archive `find archive --results` went from 0.98 s and 4.5 GB resident to
  0.04 s and 55 MB cold, and from 0.37 s to 0.01 s warm. Only single-store reads on Linux and macOS
  skip blocks. `recall doctor` still verifies every block. A damaged block the search skipped is
  reported when a wider probe reads it, or by `recall doctor`.
- **An undated turn is not parsed as a time.** Ranking and the `when` timeline called
  `time.Parse` on every empty stamp, and the error it returns is an allocation: a third of a broad
  query's allocation.

### Fixed

- **The skipped-turn counts in the coverage footer no longer lose increments.** The parallel scan
  workers incremented them without synchronisation.

## [1.3.0] - 2026-12-12

### Changed

- **An update writes what arrived, not the archive.** Every call used to read all three tier files
  into memory, re-sort them and write 5 GB back, and the garbage collector let the heap reach twice
  that: a broad query peaked at 21 GB and took a minute, a narrow one with a refresh at 16 GB. New
  turns now go to a per-tier `.tail` file, deduplicated against a `keys` index of the base files,
  so an ordinary call writes kilobytes. Tails fold into the base once they pass 32 MB, by a
  streaming merge that copies base frames by byte range and writes exactly what a cold build would.
  On a 1.9M-turn archive a narrow search with a refresh went from 16.4 GB and 33 s to 2.0 GB and
  0.2 s, and a broad one from 21.1 GB and 63 s to 3.9 GB and 4 s.
- **Tier files are memory-mapped** on Linux and macOS, so the text a search scans is page cache
  the kernel can drop rather than heap it cannot. `recall mcp serve` keeps heap reads, because it
  outlives the files a fold replaces.
- **A hit points at its turn** instead of copying ten strings into itself (48 bytes, from 184),
  which is most of a broad query's memory: `find x --all` collects eight million of them.
- **A 2 GiB soft memory limit** is set unless `GOMEMLIMIT` already is.
- Archive metadata is format 3. Format 2 is read as it stands and gets its key index from one scan
  on the first update; nothing is rebuilt from the session store.

### Fixed

- **An update killed between two file renames no longer loses turns.** One record yields turns in
  several tier files, each replaced by its own rename, and the archive now holds each record per
  file. Concurrent updates are serialised by a lock on the archive directory; readers take none.

## [1.2.0] - 2026-08-27

### Added

- **`recall resume`.** Maps a session to the argv that reopens it, in its own agent and in the
  directory it ran in, as one shell-ready line — `eval "$(recall resume <id>)"` composes from
  anywhere. It prints the line and never executes it. stdout is exactly one line, because a caller
  evals it and a second line there is a second command, so the two things worth saying (a recorded
  directory that has since gone; a session that recorded none) go to stderr, where the tool already
  puts that kind of remark.
- **A typo finds what you meant.** A term nothing in the corpus carries is corrected to a
  one-edit neighbour the corpus does carry, and the footer says what was typed, what was searched
  instead, how far apart they are, and the flag that turns it off. Two edits away is only
  *suggested*, never substituted — at that distance a neighbour is usually a different word, and
  silently answering a different question is the failure this tool exists to invert. The expansion
  fires **only on a miss**, so a search that finds what it was asked for reads the corpus once and
  allocates exactly what it did before.
- **A shipped synonym table, 27 pairs, matched only as a whole word.** Typing `config` already
  finds `configuration`, so that direction needs no table; typing `database` and reaching turns
  that only ever said `db` does. The table is curated and versioned (`SynonymsVersion = 1`), never
  learned — a table derived from one machine's corpus would give that machine an answer no other
  machine could reproduce, and deriving it needs a counting pass over the corpus, which is an index
  by another name. A term **you** typed still matches anywhere, because you typed it; a spelling
  recall substitutes on your behalf must stand as its own word or be discarded, so expanding
  `identifier` to `id` cannot drag in `video`, `provide` and `consider`.
- **`recall guide --brief`**, and the same page inline on an agent's first search. Every session was
  paying a `recall_guide` round trip before its first query. The first searching tool call of an
  MCP server process now carries a 1,521-byte page stating what a caller cannot guess — how a query
  is read, what is not searched, that the footer names every narrowing, and the exit codes — and no
  later call in that process repeats it. `recall guide` still prints the full page on demand.
- **`ctrl-r` in the fzf finder reopens a session** in the directory it ran in. `enter` still prints
  the bare session id, because the finder's own header documents `recall show "$(recall-fzf …)"` and
  rebinding `enter` would break that composition for anyone relying on it; `--resume` flips `enter`
  for callers who prefer it.
- **A default budget on MCP tool calls.** An agent rarely passes `--budget`, so one tool call could
  spend an unbounded amount of a session's context. Calls now carry a default of 4,000 bytes; an
  explicit caller value still wins, and a budget that shaped an answer says so in the footer.
- **`recall update`.** Replaces the running binary with the latest published release, verifying its
  sha256 against the release's own `checksums.txt` first and refusing on a mismatch, exactly as
  `install.sh` has always done. `--check` reports what is available and installs nothing. A binary
  built from a checkout reports `dev` and is left alone rather than overwritten. Works on Windows,
  where a running image cannot be renamed over, by moving the outgoing binary aside and sweeping it
  on the next run.
- **A version notice.** When a newer release is known, commands print one line about it. It goes to
  **stderr**, only when stderr is a terminal, and at most once a day. It never touches stdout, so
  it cannot reach a piped answer, a `--json` document, an fzf record stream, or the byte-identical
  baseline the differential suite compares against.

### Changed

- **An identifier ranks like a word.** `classify` decided word/prefix/inside from the folded
  buffer, where case has already been destroyed, so the second half of `rateLimiter` counted as an
  interior match and was discounted in ranking. Searching `rate limiter` already *found*
  `rateLimiter` — it just lost to weaker prose. A camelCase or acronym boundary now counts as a
  word edge; a plain substring inside one segment still ranks lower. Since `fold` preserves byte
  positions, the same offsets index the original text, so this costs no extra pass over the corpus
  and no extra allocation.
- **One truncation footer names every cause.** A run cut by both `--limit` and `--budget` used to
  emit one line per flag, so a reader raising only the flag named first would not get more results.
  Both causes now share one line.
- **recall can now make a network request, from two verbs and no others.** `recall update` and
  `recall doctor` reach `api.github.com`; `doctor` does so silently, at most once a day, and only
  when its stderr is a terminal. Every other verb reads the cached answer from a file beside the
  archive and never opens a socket. There is still no daemon and no background process, and a
  search still costs what the benchmarks say it costs. `RECALL_NO_UPDATE_CHECK`, set to any
  non-empty value, disables the check and the notice together.
- **Every shipped text describes this build.** The guide had promised that `"build"` finds
  `"iosBuild"` *ranked below* a whole-word match, which the ranking change above made false; it
  described neither the near-neighbour correction nor the synonym table. The bundled skill still
  told agents to call `recall_guide` first, which is exactly the round trip that is now gone. Two
  quoted blocks in the README and `docs/` had drifted from what the binary prints. Each claim was
  re-checked against the code that implements it, and every quoted block re-run through
  `scripts/demo.sh` rather than read.

### Fixed

- **`recall resume` interpolated a session id into a shell line without quoting it.** The line it
  prints is documented to be run through `eval`, and a session id is whatever a store file's
  `sessionId` field says — nothing validates it — so a metacharacter in one reached the shell as
  syntax. The working directory beside it was already quoted; the argv was not. Quoting is
  conditional, so an ordinary id still renders bare and every shipped example and caller parsing
  that line is unchanged. A line break is refused outright rather than quoted: single-quoting keeps
  a newline a newline, which would split the single line the command promises and hand a
  line-oriented caller half a command. `--json` escapes control bytes natively and is unaffected.
- **The byte-identical differential gate could never fail in CI.** `tests/differential` pins output
  against the `perf-baseline` tag and is the safety net for optimizations, where any moved byte
  means something broke silently. Its CI step ran `if ! go test … | tee …`, and without
  `set -o pipefail` the `if` reads **tee's** exit status, which is always 0 — so the job printed
  `--- FAIL` and reported success. It reports honestly now, and the deliberate output changes above
  are declared in the harness's `expectedDeltas` register as literal before-and-after text, which
  leaves each line still failing on any *other* change to it.

## [1.1.0] - 2026-08-23

### Added

- **`install.sh` now installs a released binary rather than building from a checkout.**
  `curl -fsSL https://raw.githubusercontent.com/mayberuk/recall/main/install.sh | sh` detects the
  platform, downloads the matching release asset, **verifies it against the release's published
  sha256** and refuses to install on a mismatch, then puts it in `~/.local/bin`. `RECALL_VERSION`
  pins a version and `RECALL_INSTALL_DIR` moves the destination. Until now there was no way to
  install recall without a Go toolchain, despite the release workflow already publishing six
  cross-compiled binaries and their checksums. The build-from-a-checkout script it replaces is
  still here, as `scripts/install-from-source.sh`.
- **`AGENTS.md`, `llms.txt` and `ai.txt`.** `AGENTS.md` is the build, test and style contract for
  an agent working on recall's own source, in the format Claude Code, Codex, Cursor, Copilot,
  Gemini CLI and Windsurf all read natively. `llms.txt` is the curated map of the documentation.
  `ai.txt` was proposed as an AI-training opt-out; recall is a tool for AI agents to call, under a
  licence that already grants what a refusal would withhold, so its copy grants those uses
  explicitly and spends the rest of the file pointing an agent at what it needs.
- **`scripts/demo.sh` and the fixed corpus behind it.** Builds recall, writes five plausible
  sessions across three repos (one of them checked out twice) and runs every command the docs
  quote. Each example in the README and in `docs/examples.md` is now output a reader can
  reproduce, rather than output pasted from a store nobody else can see.
- `recall` now serves an agent over the Model Context Protocol, so the questions it answers no
  longer have to be typed at a shell to be asked. `recall mcp serve` speaks MCP revision
  `2026-07-28` over stdio and exposes five read-only tools: `recall_find`, `recall_guide`,
  `recall_show`, `recall_turns` and `recall_when`. Each one runs the CLI verb it is named after,
  so a tool call and a command line cannot disagree about what the corpus holds or about what
  the coverage footer declares. `recall doctor` is deliberately not among them. Registering it
  is two steps and both are yours to take: `recall mcp config <client>` prints the entry and the
  file it belongs in, and writes nothing; `recall mcp install <client>` is the opt-in, which
  runs the client's own `mcp add` where there is one, and otherwise inserts recall's single key
  into the config file after copying the original to `<file>.recall-backup`. Claude Code, Codex
  CLI, Gemini CLI, GitHub Copilot CLI, Cursor, OpenCode and Windsurf are known; Windsurf is
  print-only, because its documented config path and its third-party ones disagree. An install
  also puts recall's skill where that client reads skills from, which is what gets the tools
  reached for rather than merely listed, and `recall mcp export <dir>` writes the skill, the
  editor rules and the plugin manifests out for a client's own plugin command to consume.
  `install.sh` now points at both commands and still registers recall with nothing itself.
  **This drops Go 1.24**: the MCP SDK declares `go 1.25.0`, so the module's floor is now 1.25.
- `recall` now reads more than one coding agent's session store. Codex CLI is registered
  alongside Claude Code: rollouts under `~/.codex/sessions` (or `$CODEX_HOME/sessions`) archive
  to their own `agents/codex/` tree, built separately the first time anything asks for it. An
  existing Claude Code archive is untouched and **requires no rebuild** to pick this up.
  `--provider` (or `RECALL_AGENT`) chooses which agent's transcripts a run reads: `auto` detects
  from the environment, an agent name pins one, `all` reads every registered agent whose session
  store exists. `find`, `turns`, `when`, `show` and `doctor` all read whichever agent that
  selection resolves to; naming one with no registered provider is refused outright rather than
  answered from the corpus that does exist. See the README for detection order and the rest of the detail.

### Changed

- **The README is a front door rather than a manual.** The reference material it carried moved out
  intact, to `docs/mcp.md` (the five tools, every client's config path, what `install` writes),
  `docs/examples.md` (worked examples for all six commands) and `docs/agents.md` (exit codes,
  machine output forms, the coverage contract, choosing a provider).
- **`archive.Options.Strip` is gone.** It predated the `Provider` interface and its own comment set
  the condition for removing it: it goes once the searching verbs read through a provider, which
  they now all do. It had no caller in the shipped binary. The benchmark harness and the
  integration gate that still passed it now name `strip.ClaudeCode()` outright. `Options.Root`
  stays, as the session-store override those harnesses actually wanted; it no longer decides
  whose store it is.
- Searching is several times faster, with no change to what any command returns. Against 1.0.0 on
  the machine the work started on: a conversation-tier `find` 88 → 30 ms, an all-tier `find`
  460 → 93 ms, and a miss over every tier 549 → 113 ms. The corpus is still scanned in full and
  there is still no index; `bench/RESULTS.md` carries the reproducible figures behind that, taken
  against a seeded corpus rather than anyone's session store.
- The archive format is now `recall-turns-3`, which adds per-tier block offsets so a decode can
  run on every core. **The first run after upgrading rebuilds the archive**, as it does for any
  format change. Until it has, `--no-update` refuses with exit 3 and points at `recall doctor`
  rather than reading the old format wrongly. Downgrading rebuilds in the same way.

  **Back the archive up before that first run.** There is no reader for the old format, so the
  bump rebuilds rather than migrates, and a rebuild can only re-derive turns from raw transcripts
  that still exist. Claude Code deletes raw sessions after 90 days. Anything the archive held
  whose raw session is already gone does not survive the upgrade, silently, and with nothing to
  recover it from, which is the opposite of the guarantee an archive exists to give. Copy
  `$RECALL_HOME`, or `~/.local/share/recall` if that is unset, first. Keeping a v2 reader so the
  bump migrates, or refusing a rebuild that would shrink the archive, is unresolved.

## [1.0.0] - 2026-08-15

First release.

- `recall find`: locate the sessions that talked about something, ranked by concentration.
- `recall turns`: the matching passages themselves, ranked across every session.
- `recall show`: recover a conclusion with the turns around it, or a whole session's tail.
- `recall when`: place a topic in time, chronologically.
- `recall doctor`: archive integrity, coverage boundaries, format drift.
- `recall guide`: which command answers which question, read first.
- Machine-wide by default within a repo (every checkout, clone, and worktree that shares a git
  remote); `--all` reaches every repo on the machine.
- No index: the stripped conversation tier is small enough that a full linear scan is fast
  enough, so there is no staleness or corruption class to guard against.
- Every searching command reports what it did not search, in a `──` coverage footer.
