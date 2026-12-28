---
name: Host input classification (`hostcheck`)
kind: none
off: 🟡 Works, no data
metadata_only: 🟡 Works, no data
everything: 🟡 Works, no data
order: 350
---

`hostcheck` reports which host-wired fields of `apply.Opts`, `keepalive.Options`/`Record`/`TouchInput`/`SweepAtPingInput` and
`lifecycle.Pre`/`Fin`/`ModeInput` a host left unset, by reflecting over the struct the host itself built — the
hooks, stores and trackers it passed in. It reads no transcript text, no tool output, no request
or response body, and no stored customer data of any kind. Its one output is a `log/slog` WARN
naming a missing field and its documented effect; nothing it does depends on the storage level.
