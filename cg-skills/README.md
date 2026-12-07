# cg-skills

Extra Claude Code skills from Context Guru.

- **Opt-in.** Install this plugin only when you want these skills. The `context-guru` plugin does not need it.
- **In the context only in `ultrahigh`.** With the proxy on, Context Guru removes the lines of these skills
  from the skills listing in every preset below `ultrahigh`. The model never sees them there.
  The `off` preset forwards every request untouched, so it removes nothing.
- **They cost tokens.** Each skill adds a line to the skills listing of every request. A skill the model
  loads adds its whole text to every later request. The proxy counts both for each request and writes the
  sizes to its log line.
- **Switch it.** The config key `cg_skills` (`auto`, `keep` or `remove`) overrides the preset rule.
  See [Presets](../docs/reference/presets.md#context-gurus-own-skills).

Claude Code lists the skills of this plugin as `cg-skills:<skill>`. Context Guru knows them by that name.

Skills in this plugin:

- `cg-skills:effort-offer`: offers to change the effort level without a cache break.

More skills arrive in later changes.
