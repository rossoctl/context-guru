---
name: **Context Guru's own skills by preset** (`cg-skills`)
kind: metadata
off: ✅ Works. Nothing is stored, and the Store is not used.
metadata_only: ✅ Works
everything: ✅ Works
order: 340
---

In every preset below `ultrahigh` except `off`, the proxy takes the lines of Context Guru's own skills out of the skills listing of each request. It decides from the skill names only: a listed name that starts with `cg-skills:`. It never reads a description or a skill text to decide. In every preset except `off` it also counts, for each request, the `cg-skills:` lines still in the listing and the skill texts the model loaded, and hands the counts and byte sizes, with the model id, to the host that prices the request. The proxy also writes them to its one log line for the request. For a loaded skill it reads which skill the call named (the name in the call, not the text) and the size of the text that came back. Nothing of the listing, the names or the texts is stored. The counts are numbers. The `off` preset reads nothing and edits nothing. Turn it off, or keep the skills in every preset, with `cg_skills: keep` in the configuration. Decided by: pending. The user asked for it on 2026-12-07, and the integrator records the formal yes.
