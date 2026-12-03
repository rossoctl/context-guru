---
name: **Client compaction setting** (Claude Code #948; Bob and Codex #963)
kind: metadata
off: ✅ Works. Nothing is kept: the proxy holds the setting in memory.
metadata_only: 🟡 Works, metadata
everything: 🟡 Works, metadata
order: 60
---

The user can move the point where Claude Code compacts its own transcript. The savings figures and the summarize trigger must use that point, or they are wrong for that user. The local proxy reads a few short setting values from its env and from `settings.json`, `.claude.json` and the managed settings files (Claude Code), and reads them again when the last read is 5 minutes old or older (#1629), `~/.bob/settings.json` (Bob) and `config.toml` (Codex), and holds them in memory. It reads no project or local settings file, because no request carries the client's working folder. For Bob it also uses the client's own default threshold. For Bob, the local proxy also reads the model list that passes through it (`/inference/v1/model/info`). It keeps one window number for each model id, in memory only, at most 512 entries, replaced on each fetch, and never written anywhere. It writes the resulting C (a number) and its source (`configured` or `client_default`) on each request row (`compaction_point`, `compaction_point_source`). It also passes the model window (only when it is exact) and C (only when it is below the window, or the window is unknown) to the savings accountant, as two numbers on each request, so the saving stops where the client would compact. An absolute C also passes with a guessed or unknown window; with an exact window, a C at or above it is dropped. A point derived from a fraction passes only with an exact window. A client with auto-compact off, or with C at the window, passes the window only. No transcript text, no paths, no other settings. A hosted proxy reads and captures nothing. Decided by: David Amid, #948, #963.
