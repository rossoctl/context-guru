# Pi: an open window switches to context-guru after install

## Summary

Today, after a context-guru install, every open Pi window keeps its direct address. The user must
type `/model` or restart Pi. This change makes the plugin switch the window by itself.

## The problem

1. Pi reads `models.json` at start, on `/model`, and when a plugin asks.
2. The install writes the proxy address into `models.json`.
3. An open window still holds the old address, so its requests skip the proxy.
4. The #1341 fix covers only the other direction (uninstall, port move).

## Behavior after the change

| Case | Old | New |
|---|---|---|
| `/context-guru install` in this window | "Re-select the model with /model" | the window switches at once |
| Another open window with the plugin loaded | direct until `/model` | switches before its next message |
| A window that started before the plugin was added | direct until restart | the same; the installer says to type `/reload` |
| No open window | nothing | nothing |

The window shows: `context-guru is on. This Pi window now uses it.`

## Design

A new library function `joinRoute`, next to `recoverStaleRoute`, in `extensions/context-guru.ts`.

Before each message (`input`, `before_agent_start`), and right after a successful install:

1. Read the install record. No record with `base_urls`: stop.
2. The window's model is already on a context-guru address: stop.
3. This record, model and address were already checked: stop. This keeps one `models.json` read
   per change, not one per message.
4. Read `models.json` again (`modelRegistry.refresh`), and find the same provider and model id.
5. The fresh address is not a context-guru address (for example a provider we do not route): remember
   the check, stop.
6. The proxy does not answer `/healthz` within 1 s: stop, and do not remember. The next message tries
   again. A window never switches to a proxy that is down.
7. `setModel(fresh)`. It changes only this session; the saved default stays.

It switches to exactly what a restart of Pi would use, so it adds no new route.

## Failure modes

- Any error: the window stays as it is. `/model` and a restart still work (fail open).
- `setModel` returns false or throws: no notice; the next change of record or model tries again.

## Installer

At the end of an install, `install_pi.py` already lists open Pi windows. The text changes from
"Restart them" to "type `/reload` in each one, or restart it". With no open window it says nothing.

## Data dependence

Metadata only: the install record, model provider, id and address. No customer data. No change in
data dependence.

## Out of scope

- The message after `/context-guru uninstall` in the same window. The #1341 check already switches it
  on the next message.
- Windows that run plugin v0.1.9 or older. Nothing can change their code from outside.
