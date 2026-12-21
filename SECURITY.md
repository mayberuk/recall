# Security

## Threat model

`recall` reads local session transcripts under `~/.claude/projects/` and writes a stripped,
compressed archive under `~/.local/share/recall/`. Three facts bound what can go wrong:

- **It reads local transcripts, nothing else.** The only input is what Claude Code already wrote
  to disk on this machine during ordinary use.
- **It makes no network calls, with one exception you trigger.** Searching, showing and every other
  verb read local files only. `recall recap` pipes excerpts of one session (its first request and
  its newest turns, up to `--input-budget`) to a model command, by default `claude -p --model haiku`,
  and that command sends them to its provider. recall itself opens no connection. Do not run
  `recap`, or point `--model-cmd` or `RECALL_RECAP_CMD` at a model on your machine, and no
  transcript content leaves.
- **It never writes to the session store.** `~/.claude/projects/` is read-only from `recall`'s
  point of view: it is the sole copy of the corpus, and a bug that corrupted it would be
  unrecoverable. All writes go to `recall`'s own archive directory.

Because both the input and the output stay on the machine, the realistic risk is local: a
transcript may contain secrets a session pasted in (tokens, credentials) which `recall`'s archive
would then also contain in stripped form. Treat the archive with the same care as the transcripts
it's derived from.

## Reporting a vulnerability

Open a private security advisory on this repository (`Security` tab → `Report a vulnerability`)
rather than a public issue. Include the version (`recall --version`) and, if the report involves
a specific transcript, a redacted or synthetic reproduction rather than the real content.
