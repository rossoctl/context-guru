---
name: Bypass list (folders that Pi and OpenCode keep away from context-guru)
kind: none
off: 🟡 Works, no data
metadata_only: 🟡 Works, no data
everything: 🟡 Works, no data
order: 340
---

It stores folder paths, on this machine only, in `bypass.json` in the user's state folder (readable by its owner only). It never sends them to the proxy or anywhere else. The level changes nothing, because the list decides whether anything is stored at all: a request from a listed folder goes straight to the provider. If the list cannot be read, every folder counts as listed.
