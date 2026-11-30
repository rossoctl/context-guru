---
name: 1-hour route proof
kind: metadata
off: 🟡 Works, metadata
metadata_only: 🟡 Works, metadata
everything: 🟡 Works, metadata
order: 175
---

It must remember that a route gave the 1-hour cache tier, so a restart does not send long waits back to a test that takes hours. It saves a route name (provider, endpoint, route, model) and the time of the proof. It holds no request text. The proof lasts 7 days and ends when the route fails later. With storage off, nothing is saved and the proof lives in memory only, as before. A hosted proxy keeps it in memory only too: the hosted table refuses keys with no session id. Decided by: David Amid, #1557 (confirmation pending).
