# Pi commands match the OpenCode commands

## Problem

After an uninstall, Pi still offered and ran all 6 `/context-guru` subcommands. `update` still offered to
download a proxy, and `uninstall` ran again. OpenCode had the same bug, fixed in #1291: after an uninstall
it shows only `/context-guru-install`.

## Decisions (owner, 2026-11-30)

1. **Each harness keeps its own command form.** OpenCode has one command per action (`/context-guru-install`).
   Pi has one command with a subcommand (`/context-guru install`). Pi lists subcommands as you type, and
   OpenCode cannot, so each form suits its harness.
2. **The names are the same.** Pi's subcommands become OpenCode's names: `install`, `status`, `preset`,
   `strategy`, `update`, `uninstall`. The old `setup` and `cache-strategy` are removed, with no aliases.
3. **The descriptions are the same.** Each Pi subcommand shows the OpenCode command's description in the list.
4. **Not installed means only `install`.** With no port in the install record, Pi lists only `install`. Any
   other subcommand prints "context-guru is not installed for Pi. Run /context-guru install." and runs
   nothing. The command description says "Run /context-guru install to turn context-guru on for Pi".

## Where Pi differs from OpenCode, and why

| Case | OpenCode | Pi | Why |
|---|---|---|---|
| Never installed | No such state: the plugin installs itself when it loads | Only `install` | Pi routing needs a yes, given in `install`. Without it, a new user cannot turn context-guru on |
| Uninstalled, same window | The other commands stay until a restart and print `enabled=no` | The list shows only `install` at once; the other subcommands say "not installed" | Pi reads the install record each time it builds the list |
| Uninstalled, after a restart | Only `/context-guru-install` | Only `install` | Same |
| Uninstall could not restore `models.json` | — | `install` and `uninstall` | The routing record stays, so a second uninstall can finish the restore |
| The text next to `/context-guru` | — | Fixed until the next start, `/new` or `/resume` | Pi copies the command description at load. The subcommand list is correct at once |

## Out of scope

- The internal `pi_plugin.py setup` script command keeps its name. Users do not type it.
- The OpenCode plugin does not change.

## Data dependence

No change. The extension reads the local install record (a port and URLs), which is metadata only.

## Tests

- `pi-package/tests/commands.test.ts`: the list, the descriptions, and the "not installed" stop for each
  subcommand, before install, after install, and after an uninstall in the same window.
- Every user-facing text and doc now uses the new names.
