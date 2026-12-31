-- Curated views (events.md §9.1). Researchers query ONLY these -- never `otel_logs` or the 5
-- typed tables directly (enforced in 007_access.sql). Every view here is read-only SQL over the
-- typed tables; nothing here re-derives a value events.md §6.14 already says is NOT recorded.
--
-- events.md's derived-column formulas (§9.1, "Derived columns") are prose, not SQL. Where the
-- prose leaves a real choice, it's marked `-- TODO` below rather than guessed silently; everything
-- else follows the formula as literally as ClickHouse SQL allows.
--
-- Every view carries `DEFINER = CURRENT_USER SQL SECURITY DEFINER`: without it, ClickHouse checks
-- the QUERYING user's grants against the source tables, not just against the view -- so a
-- researcher (who 007_access.sql grants SELECT on the view only, never on the typed tables) gets
-- ACCESS_DENIED on every query. DEFINER makes the view run with the installing user's privileges
-- instead. `CREATE OR REPLACE`, not `CREATE ... IF NOT EXISTS`: a plain `IF NOT EXISTS` would skip
-- re-applying this file on a deployment where the views already exist (e.g. from before this
-- security fix), silently leaving old, unprotected views in place. 007_access.sql's GRANT
-- statements re-run in the same install pass, so a replace never leaves a view ungranted.

-- requests: one row per request, core columns + the view-only derived columns. `hash_key_id`
-- (§6.1, the key's OWN id, never the key itself) is deliberately excluded: 007_access.sql grants
-- every researcher SELECT on this view, and the key id has no research use here (see 007's header
-- comment for the fuller access-design rationale).
CREATE OR REPLACE VIEW requests DEFINER = CURRENT_USER SQL SECURITY DEFINER AS
SELECT
    r.* EXCEPT (hash_key_id),
    -- gap_* (§6.4): time since the previous event on the same thread. "Previous" here means the
    -- latest earlier `at` for the same session_hash+thread_id, which needs a window function
    -- rather than a join (a request can be preceded by a ping OR a request). `maxOrNull`, not
    -- `max`: ClickHouse's plain aggregates return the column's type default (1970-01-01) on an
    -- empty input, not NULL, which would silently report a multi-decade gap for a thread's first
    -- request instead of "no previous event" -- dateDiff propagates a NULL argument to a NULL
    -- result.
    dateDiff('millisecond',
        (SELECT maxOrNull(at) FROM request_events p WHERE p.session_hash = r.session_hash AND p.thread_id = r.thread_id AND p.at < r.at),
        r.at) AS gap_prev_start_ms,
    -- TODO: events.md names "gap_prev_end_ms" as time since the previous event's OWN end (start +
    -- time.total_ms), not since its start. Left as a correlated subquery on the same shape; a
    -- window function (`lagInFrame`) would be cheaper at scale once a researcher's query pattern
    -- is known.
    dateDiff('millisecond',
        (SELECT maxOrNull(p.at + INTERVAL p.time_total_ms MILLISECOND) FROM request_events p WHERE p.session_hash = r.session_hash AND p.thread_id = r.thread_id AND p.at < r.at),
        r.at) AS gap_prev_end_ms,
    dateDiff('millisecond',
        (SELECT maxOrNull(at) FROM ping_events pg WHERE pg.session_hash = r.session_hash AND pg.thread_id = r.thread_id AND pg.at < r.at),
        r.at) AS gap_last_ping_ms,
    -- reliable: no failed check on this request was fatal.
    arrayAll(x -> NOT x.fatal, r.acct_failed_checks) AS reliable,
    -- pipeline_share: booked_preset / (cost.amount + booked_preset). booked_preset is a
    -- context-guru extra (x_num['booked_preset']), §6.12.
    r.x_num['booked_preset'] / nullIf(coalesce(r.cost_amount, 0) + r.x_num['booked_preset'], 0) AS pipeline_share
FROM request_events r;

-- request_shape: body.in/out + tools.decl_known + limit.* + the three derived shape columns.
CREATE OR REPLACE VIEW request_shape DEFINER = CURRENT_USER SQL SECURITY DEFINER AS
SELECT
    r.event_id, r.at, r.session_hash, r.thread_id,
    r.tools_in_count, r.tools_in_bytes, r.tools_in_media_bytes, r.tools_in_tokens, r.tools_in_max_bytes,
    r.tools_out_count, r.tools_out_bytes, r.tools_out_media_bytes, r.tools_out_tokens, r.tools_out_max_bytes,
    r.system_in_count, r.system_in_bytes, r.system_in_media_bytes, r.system_in_tokens, r.system_in_max_bytes,
    r.system_out_count, r.system_out_bytes, r.system_out_media_bytes, r.system_out_tokens, r.system_out_max_bytes,
    r.messages_in_count, r.messages_in_bytes, r.messages_in_media_bytes, r.messages_in_tokens, r.messages_in_max_bytes,
    r.messages_out_count, r.messages_out_bytes, r.messages_out_media_bytes, r.messages_out_tokens, r.messages_out_max_bytes,
    r.tools_decl_known,
    r.limit_api_tokens_left_pct, r.limit_api_requests_left_pct,
    r.limit_sub_5h_util_pct, r.limit_sub_5h_reset_at, r.limit_sub_5h_status,
    r.limit_sub_7d_util_pct, r.limit_sub_7d_reset_at, r.limit_sub_7d_status,
    r.limit_budget_used_pct,
    -- search_tools_sent: declared tool entries with search=true and state in (sent, added). >1 is
    -- a breach per the spec text (a provider only tolerates one search tool).
    arrayCount(x -> x.search AND x.state IN ('sent', 'added'), r.tools_decl) AS search_tools_sent,
    -- TODO: defer_rebuild's exact state-machine ("none/proven/unproven based on tools.decl state
    -- change vs previous request + cache.phase") needs the PREVIOUS request's tools_decl, which
    -- this single-row view can't see without a self-join on thread_id ordered by at. Left as a
    -- window-function placeholder; wire it once there's a real previous-request join pattern
    -- agreed for this view (same gap as requests.gap_prev_start_ms's self-join, but across an
    -- array column rather than a scalar).
    CAST(NULL AS Nullable(String)) AS defer_rebuild,
    -- defer_turned_off: cg.defer.retries_400 > 0 and no deferred tool later in the thread. The
    -- "later in the thread" half needs the same cross-request lookahead as defer_rebuild above.
    -- TODO: same lookahead gap as defer_rebuild.
    CAST(NULL AS Nullable(Bool)) AS defer_turned_off
FROM request_events r;

-- cg_requests: every cg.* column, including cg.ka.*.
CREATE OR REPLACE VIEW cg_requests DEFINER = CURRENT_USER SQL SECURITY DEFINER AS
SELECT
    r.event_id, r.at, r.session_hash, r.thread_id,
    r.cg_mode, r.cg_applied, r.cg_fallback_reason, r.cg_cache_aware, r.cg_preset,
    r.cg_tokens_before, r.cg_tokens_after, r.cg_frozen_tokens, r.cg_prefix_rewritten,
    r.cg_saved_gross, r.cg_saved_unique, r.cg_attempted_tokens, r.cg_restored_tokens,
    r.cg_compaction_point, r.cg_compaction_point_source,
    r.cg_components,
    r.cg_sweep_applied_cold, r.cg_sweep_applied_warm, r.cg_sweep_referenced_later,
    r.cg_sweep_false_ref, r.cg_sweep_false_warm, r.cg_sweep_reapplied, r.cg_sweep_warm_gate,
    r.cg_sweep_warm_rewrite_tokens,
    r.cg_expand_calls, r.cg_expand_tokens, r.cg_expand_reverts, r.cg_expand_mismatches, r.cg_expand_by_origin,
    r.cg_defer_list_tokens, r.cg_defer_loads, r.cg_defer_wrong_guesses, r.cg_defer_searches,
    r.cg_defer_dropped_searches, r.cg_defer_direct_calls, r.cg_defer_retries_400,
    r.cg_defer_client_search_disabled, r.cg_defer_probe,
    r.cg_split_stable_tokens, r.cg_split_tail_hash,
    r.cg_summary_gate_basis, r.cg_summary_gate_tokens, r.cg_summary_reserve_written,
    r.cg_summary_reserve_used, r.cg_summary_reserve_age_s,
    -- cg_summary_refresh moved to the ping (context-guru #1910 follow-up; accountant#261): the
    -- decision belongs to one keep-alive ping, not the request that opened its window. This
    -- column stays here, unchanged, only so a row from before the move keeps its old value. A
    -- row written after the move never fills it; read `pings.cg_ping_summary_refresh` instead
    -- (ping_events's own new column, already included there via `p.* EXCEPT (hash_key_id)`).
    r.cg_summary_refresh,
    r.cg_ka_wait_cause, r.cg_ka_wait_timeout_ms, r.cg_ka_wake_due_ms, r.cg_ka_open_background,
    r.cg_ka_open_teammate, r.cg_ka_strategy, r.cg_ka_granted_ttl_s, r.cg_ka_planned_pings,
    r.cg_ka_planned_offsets_ms, r.cg_ka_held, r.cg_ka_skip_reason,
    r.cg_ka_cfg_min_prefix_tokens, r.cg_ka_cfg_max_pings, r.cg_ka_cfg_max_body_bytes
FROM request_events r;

-- List-entry views: one row per list entry, `at`/identity/thread_id joined in via ARRAY JOIN so a
-- researcher never has to write one themselves.

CREATE OR REPLACE VIEW ops DEFINER = CURRENT_USER SQL SECURITY DEFINER AS
SELECT r.event_id, r.at, r.session_hash, r.thread_id, o.*
FROM request_events r ARRAY JOIN acct_ops AS o;

CREATE OR REPLACE VIEW failed_checks DEFINER = CURRENT_USER SQL SECURITY DEFINER AS
SELECT r.event_id, r.at, r.session_hash, r.thread_id, f.*
FROM request_events r ARRAY JOIN acct_failed_checks AS f;

CREATE OR REPLACE VIEW cache_effects DEFINER = CURRENT_USER SQL SECURITY DEFINER AS
SELECT r.event_id, r.at, r.session_hash, r.thread_id, e.*
FROM request_events r ARRAY JOIN cache_effects AS e;

CREATE OR REPLACE VIEW components DEFINER = CURRENT_USER SQL SECURITY DEFINER AS
SELECT r.event_id, r.at, r.session_hash, r.thread_id, c.*
FROM request_events r ARRAY JOIN cg_components AS c;

CREATE OR REPLACE VIEW plugin_calls DEFINER = CURRENT_USER SQL SECURITY DEFINER AS
SELECT r.event_id, r.at, r.session_hash, r.thread_id, p.*
FROM request_events r ARRAY JOIN plugins AS p;

CREATE OR REPLACE VIEW tool_decls DEFINER = CURRENT_USER SQL SECURITY DEFINER AS
SELECT r.event_id, r.at, r.session_hash, r.thread_id, t.*
FROM request_events r ARRAY JOIN tools_decl AS t;

-- pings: one ping decision + idle_ms + the opening request's model/route.
--
-- TODO: "the request that opened its window" is identified by cg.ping.window (a request-side
-- change id), but request_events carries no cg_ping_window column -- a window is opened by an
-- ENGINE OPERATION (one of acct_ops/cg_components), not a top-level request field. The two
-- correlated subqueries below only find the NEAREST earlier request on the same thread, not
-- necessarily the exact opener -- a placeholder until a real op-level lookup is added; see
-- ping_windows below for the join that DOES work (keyed off cg.ping.window = the op's own
-- `change`).
CREATE OR REPLACE VIEW pings DEFINER = CURRENT_USER SQL SECURITY DEFINER AS
SELECT
    p.* EXCEPT (hash_key_id),
    -- idle_ms: time since the previous ping OR the window-opening request on the same thread,
    -- whichever is later -- same correlated-subquery shape as requests.gap_last_ping_ms.
    -- `maxOrNull`, not `max`: an empty match must not fall through as 1970-01-01 (see requests.gap_*
    -- above for why). The `coalesce(..., epoch)` fallback below is now reached only in the
    -- pathological case where a ping has NEITHER a previous ping NOR any earlier request at all on
    -- its thread -- which should never happen for a real keep-alive window (a window is always
    -- opened by a request) -- kept as a visible sentinel rather than NULL so that impossible case
    -- is obvious to a researcher instead of silently dropped.
    dateDiff('millisecond',
        greatest(
            coalesce((SELECT maxOrNull(at) FROM ping_events p2 WHERE p2.session_hash = p.session_hash AND p2.thread_id = p.thread_id AND p2.at < p.at), toDateTime64(0, 3)),
            coalesce((SELECT maxOrNull(at) FROM request_events r WHERE r.session_hash = p.session_hash AND r.thread_id = p.thread_id AND r.at < p.at), toDateTime64(0, 3))
        ),
        p.at) AS idle_ms,
    -- ClickHouse's correlated-subquery support rejects ORDER BY/LIMIT inside one (NOT_IMPLEMENTED,
    -- confirmed against 25.12); argMax is the aggregate-only equivalent of "latest earlier row".
    -- nullIf, not the bare argMax: an empty match set returns the column type's default ('', not
    -- NULL), the same class of bug maxOrNull/minOrNull fix for `idle_ms` above. A real model name
    -- or provider is never '', so this cannot mask a genuine value.
    nullIf((SELECT argMax(ra.model_sent, ra.at) FROM request_events ra WHERE ra.session_hash = p.session_hash AND ra.thread_id = p.thread_id AND ra.at < p.at), '') AS opening_model_sent,
    nullIf((SELECT argMax(rb.route_provider, rb.at) FROM request_events rb WHERE rb.session_hash = p.session_hash AND rb.thread_id = p.thread_id AND rb.at < p.at), '') AS opening_route_provider
FROM ping_events p;

-- ping_windows: one keep-alive window. Pings are grouped by cg_ping_window FIRST, in the `win`
-- CTE below, into exactly one row per window -- then that single row is joined to the opening
-- request and the rescuing request. Joining before aggregating (the earlier shape of this view)
-- double-counted `sent`/`refused`/`failed`/`total_cost`: the opening-request join matches every
-- request on the thread, not just the opener, so each ping row joined once per thread-request and
-- the per-window sums were multiplied by however many requests shared that thread.
CREATE OR REPLACE VIEW ping_windows DEFINER = CURRENT_USER SQL SECURITY DEFINER AS
WITH win AS (
    SELECT
        cg_ping_window AS window,
        session_hash, thread_id,
        countIf(cg_ping_outcome = 'sent') AS sent,
        countIf(cg_ping_outcome = 'refused') AS refused,
        countIf(cg_ping_outcome = 'failed') AS failed,
        sum(cg_ping_cost) AS total_cost,
        any(cg_ping_currency) AS currency,
        max(at) AS last_ping_at,
        maxIf(1, cg_ping_kind = 'manual') > 0 AS manual
    FROM ping_events
    GROUP BY cg_ping_window, session_hash, thread_id
)
SELECT
    win.window, win.session_hash, win.thread_id,
    any(win.sent) AS sent,
    any(win.refused) AS refused,
    any(win.failed) AS failed,
    any(win.total_cost) AS total_cost,
    any(win.currency) AS currency,
    any(win.last_ping_at) AS last_ping_at,
    any(win.manual) AS manual,
    -- held_bytes: the OPENING request's shape.
    anyIf(req_open.messages_out_bytes + req_open.tools_out_bytes + req_open.system_out_bytes, req_open.event_id != '') AS held_bytes,
    -- rescued / rescued tokens: a later request whose acct_ops.change references this window.
    -- `rescue.change != ''`, not `rescue.at IS NOT NULL`: ClickHouse's default
    -- `join_use_nulls = 0` fills an unmatched LEFT JOIN's right-side columns with the type
    -- default, not NULL, so a non-Nullable `DateTime64` column (`rescue.at`) reads as
    -- 1970-01-01 -- never NULL -- on a genuinely unmatched row, which made `rescued` true for
    -- every window. `change` is a non-empty id for every real op, so its empty-string default is
    -- an unambiguous "no match" sentinel.
    any(rescue.change) != '' AS rescued,
    if(any(rescue.change) != '', any(rescue.tokens_input), NULL) AS rescued_tokens_input
FROM win
LEFT JOIN request_events req_open
    ON req_open.session_hash = win.session_hash AND req_open.thread_id = win.thread_id
    -- TODO: "the request that opened its window" needs the op whose `change` == this window id;
    -- without a materialized `window_opened_by` column, this join cannot select exactly one row.
    -- Left as a placeholder join (matches on session/thread only, not window) -- a researcher must
    -- currently resolve this via a manual `ARRAY JOIN acct_ops` on request_events filtered to
    -- `change = window`.
LEFT JOIN (
    SELECT session_hash, thread_id, at, tokens_input, arrayJoin(acct_ops).change AS change
    FROM request_events
) rescue ON rescue.change = win.window AND rescue.session_hash = win.session_hash AND rescue.thread_id = win.thread_id
GROUP BY win.window, win.session_hash, win.thread_id;

-- threads: one row per (session_hash, thread_id): request count, time span, tokens by tier,
-- cache hit ratio, trigger counts, thread kind.
CREATE OR REPLACE VIEW threads DEFINER = CURRENT_USER SQL SECURITY DEFINER AS
SELECT
    session_hash, thread_id,
    -- thread_kind: main/agent/prefix, the x.thread_kind extra (context-guru#1916,
    -- docs/events/events.md §6.12). anyIf(..., != '') picks whichever row declared a kind, so an
    -- old row with no x.thread_kind key (x_str['thread_kind'] reads as '', the Map(String,String)
    -- default for a missing key, never NULL) cannot hide a kind a later row of the same thread did
    -- declare -- the restart edge case #1916's research comment names (a header-less subagent can
    -- take the primary thread's id after a restart, so an EXISTING thread_id can read "agent" on
    -- some rows and "main" on others across that boundary). nullIf(..., '') turns "no row of the
    -- thread declared the extra" (a host that predates #1916, or a run with WithExtra not yet
    -- deployed) into NULL, not the ambiguous ''.
    nullIf(anyIf(x_str['thread_kind'], x_str['thread_kind'] != ''), '') AS thread_kind,
    count() AS request_count,
    min(at) AS first_at,
    max(at) AS last_at,
    sum(tokens_input) AS tokens_input_total,
    sum(tokens_cache_read) AS tokens_cache_read_total,
    sum(tokens_cache_write_5m) AS tokens_cache_write_5m_total,
    sum(tokens_cache_write_1h) AS tokens_cache_write_1h_total,
    sum(tokens_output) AS tokens_output_total,
    sum(tokens_cache_read) / nullIf(sum(tokens_input) + sum(tokens_cache_read), 0) AS cache_hit_ratio,
    groupArray(trigger_kind) AS trigger_kinds,
    -- TODO: "trigger counts" is ambiguous between a map (kind -> count) and the raw array above;
    -- a kind -> count breakdown is more useful for a researcher, left as a separate computed
    -- column. `sumMap` returns a Tuple(Array, Array) (keys, values), not an actual Map -- wrapped
    -- with `mapFromArrays` so a researcher gets a real `{'kind': count}` map, not a tuple of
    -- parallel arrays.
    mapFromArrays(sumMap([trigger_kind], [toUInt64(1)]).1, sumMap([trigger_kind], [toUInt64(1)]).2) AS trigger_kind_counts
FROM request_events
GROUP BY session_hash, thread_id;

-- signals: one client signal + the session's next request, if any. A correlated subquery inside
-- a JOIN ON is not supported by ClickHouse (confirmed against 25.12, NOT_IMPLEMENTED) -- these are
-- scalar subqueries in the SELECT list instead, same argMin/argMax-aggregate shape as `pings`.
CREATE OR REPLACE VIEW signals DEFINER = CURRENT_USER SQL SECURITY DEFINER AS
SELECT
    s.* EXCEPT (hash_key_id),
    -- nullIf: argMin over an empty match set returns '' (the column default), not NULL.
    nullIf((SELECT argMin(r.event_id, r.at) FROM request_events r WHERE r.session_hash = s.session_hash AND r.at > s.at), '') AS next_request_event_id,
    -- `minOrNull`, not `min`: no next request must read as NULL, not as 1970-01-01 (see
    -- requests.gap_* above for the same ClickHouse empty-aggregate default behavior).
    (SELECT minOrNull(r.at) FROM request_events r WHERE r.session_hash = s.session_hash AND r.at > s.at) AS next_request_at
FROM signal_events s;

-- stats: one row per producer.stats record (events.md Sec6.11) -- a producer's own counters since
-- its run_id started, emitted every 60s and at shutdown. No session_hash/thread_id to exclude
-- here (unlike requests/pings/signals): a stats record isn't scoped to one session or thread.
CREATE OR REPLACE VIEW stats DEFINER = CURRENT_USER SQL SECURITY DEFINER AS
SELECT t.* EXCEPT (hash_key_id)
FROM stats_events t;

-- gaps: one row per gap in producer.seq, per producer run.
--
-- A run's first STORED row is never reported as a gap, even when its own producer_seq is far
-- from 1. That happens when retention has already deleted the run's earlier events, or the run
-- predates when this table started -- neither is evidence of lost data, so the first stored row
-- is always excluded from gap detection regardless of its producer_seq value.
--
-- This exclusion used to rely on `prev_seq IS NOT NULL`, trusting lagInFrame to return NULL for
-- a partition's first row. It doesn't: lagInFrame's default "no previous row" value is 0, not
-- NULL (ClickHouse only returns NULL there if NULL is passed explicitly as lagInFrame's third
-- argument, which this view never did) -- so `prev_seq IS NOT NULL` was always true and never
-- actually filtered anything. Found live on 2026-12-29: two real runs showed fake gaps of 2265
-- and 509 "missing" events purely because their first stored producer_seq wasn't 1. Fixed by an
-- explicit row_number() check instead, which excludes each partition's first row regardless of
-- lagInFrame's default-value behavior.
CREATE OR REPLACE VIEW gaps DEFINER = CURRENT_USER SQL SECURITY DEFINER AS
WITH ordered AS (
    SELECT producer_id, producer_run_id, producer_seq,
           lagInFrame(producer_seq) OVER (PARTITION BY producer_id, producer_run_id ORDER BY producer_seq) AS prev_seq,
           row_number() OVER (PARTITION BY producer_id, producer_run_id ORDER BY producer_seq) AS rn
    FROM (
        SELECT producer_id, producer_run_id, producer_seq FROM request_events
        -- A keep-alive call has a row in call_events AND in ping_events (ping_events_call_mv),
        -- with one producer.seq: count it once, from call_events.
        UNION ALL SELECT producer_id, producer_run_id, producer_seq FROM ping_events WHERE event_name = 'accountant.ping'
        UNION ALL SELECT producer_id, producer_run_id, producer_seq FROM call_events
        UNION ALL SELECT producer_id, producer_run_id, producer_seq FROM signal_events
        UNION ALL SELECT producer_id, producer_run_id, producer_seq FROM stats_events
    )
)
SELECT
    producer_id, producer_run_id,
    prev_seq + 1 AS first_missing_seq,
    producer_seq - prev_seq - 1 AS missing
FROM ordered
WHERE rn > 1 AND producer_seq - prev_seq > 1;

-- calls: one row for each host call (events.md §9.1, the double-count rule of §6.15.2). Each
-- host call is in one of three sources, and this view takes each call from one source only:
--   1. `call`: every call_events row. A host that sends accountant.call sends one for each host
--      call: inline, late and keep-alive.
--   2. `op`: an acct_ops spend entry that call_events does not hold. That is an entry with no
--      call_id (a host that sends no call events), or an entry whose call_id has no call_events row
--      in the same session (for example a call event that the old collector allowlist emptied and
--      the backfill left out, or a lost export). An entry with a call_id that call_events holds is
--      a view of that call, so it is left out. parent_request_hash is the request's request_hash.
--      Its cost is in the request's cost.currency (§6.9).
--   3. `ping`: a ping_events row from accountant.ping, as a call with reason `keepalive`. The
--      ping_events rows from accountant.call (ping_events_call_mv) are left out: call_events holds
--      them. One run sends each keep-alive under one event name only (§6.15.3).
-- A call that another record bills (a committed keep-alive substitute, a sweep question billed on
-- its ping) has a call_events row with no cost, so its cost is counted once, on the ping.
-- So a cost query sums `cost` and groups by `currency`.
CREATE OR REPLACE VIEW calls DEFINER = CURRENT_USER SQL SECURITY DEFINER AS
SELECT
    'call' AS source,
    c.event_id AS event_id, c.at AS at,
    c.producer_id AS producer_id, c.producer_run_id AS producer_run_id, c.producer_kind AS producer_kind,
    c.session_hash AS session_hash, c.thread_id AS thread_id,
    c.tenant_hash AS tenant_hash, c.project_hash AS project_hash,
    c.call_id AS call_id,
    c.call_parent_request_hash AS parent_request_hash,
    CAST(c.call_reason AS Nullable(String)) AS reason,
    CAST(c.call_component AS Nullable(String)) AS component,
    CAST(c.call_purpose AS Nullable(String)) AS purpose,
    CAST(c.call_outcome AS Nullable(String)) AS outcome,
    c.call_model AS model,
    CAST(c.call_detached AS Nullable(Bool)) AS detached,
    c.call_tokens_input AS tokens_input,
    c.call_tokens_cache_read AS tokens_cache_read,
    c.call_tokens_cache_write_5m AS tokens_cache_write_5m,
    c.call_tokens_cache_write_1h AS tokens_cache_write_1h,
    c.call_tokens_output AS tokens_output,
    c.call_status AS status,
    CAST(c.call_error_kind AS Nullable(String)) AS error_kind,
    c.call_latency_ms AS latency_ms,
    c.call_cost AS cost,
    CAST(c.call_currency AS Nullable(String)) AS currency,
    c.call_keepalive_window AS keepalive_window,
    CAST(c.call_keepalive_kind AS Nullable(String)) AS keepalive_kind,
    c.call_keepalive_index AS keepalive_index
FROM call_events c
UNION ALL
SELECT
    'op', r.event_id, r.at,
    r.producer_id, r.producer_run_id, r.producer_kind,
    r.session_hash, r.thread_id,
    r.tenant_hash, r.project_hash,
    o.call_id,
    CAST(r.request_hash AS Nullable(String)),
    CAST(o.call_reason AS Nullable(String)),
    CAST(o.call_component AS Nullable(String)),
    CAST(o.call_purpose AS Nullable(String)),
    CAST(NULL AS Nullable(String)),
    o.call_model,
    o.call_detached,
    o.call_input_tokens,
    o.call_cache_read_tokens,
    o.call_cache_write_5m_tokens,
    o.call_cache_write_1h_tokens,
    o.call_output_tokens,
    CAST(NULL AS Nullable(UInt32)),
    CAST(NULL AS Nullable(String)),
    o.call_latency_ms,
    o.call_cost,
    CAST(r.cost_currency AS Nullable(String)),
    CAST(NULL AS Nullable(String)),
    CAST(NULL AS Nullable(String)),
    CAST(NULL AS Nullable(UInt32))
FROM request_events r ARRAY JOIN r.acct_ops AS o
WHERE o.kind = 'spend'
  AND (o.call_id IS NULL
       OR (r.session_hash, assumeNotNull(o.call_id)) NOT IN
          (SELECT session_hash, assumeNotNull(call_id) FROM call_events WHERE call_id IS NOT NULL))
UNION ALL
SELECT
    'ping', p.event_id, p.at,
    p.producer_id, p.producer_run_id, p.producer_kind,
    p.session_hash, p.thread_id,
    CAST(NULL AS Nullable(String)), CAST(NULL AS Nullable(String)),
    CAST(NULL AS Nullable(String)),
    CAST(NULL AS Nullable(String)),
    CAST('keepalive' AS Nullable(String)),
    CAST(NULL AS Nullable(String)),
    -- A ping kind that is also a purpose value sets the purpose, as the module does for a
    -- converted ping (§6.15.3).
    CAST(if(p.cg_ping_kind IN ('summary', 'sweep_question'), p.cg_ping_kind, NULL) AS Nullable(String)),
    CAST(p.cg_ping_outcome AS Nullable(String)),
    CAST(NULL AS Nullable(String)),
    CAST(NULL AS Nullable(Bool)),
    p.cg_ping_tokens_input,
    p.cg_ping_tokens_cache_read,
    p.cg_ping_tokens_cache_write_5m,
    p.cg_ping_tokens_cache_write_1h,
    p.cg_ping_tokens_output,
    p.cg_ping_status,
    CAST(p.cg_ping_error_kind AS Nullable(String)),
    p.cg_ping_latency_ms,
    p.cg_ping_cost,
    CAST(p.cg_ping_currency AS Nullable(String)),
    CAST(p.cg_ping_window AS Nullable(String)),
    CAST(p.cg_ping_kind AS Nullable(String)),
    CAST(p.cg_ping_index AS Nullable(UInt32))
FROM ping_events p
WHERE p.event_name = 'accountant.ping';

-- savings: one row for each producer_id, day and currency (events.md §9.1):
--   total_saved = saving_preset + saving_keepalive + booked_manual + booked_defer, where
--   saving_preset    = booked_preset    - call_cost      (the host calls that are not keep-alives)
--   saving_keepalive = booked_keepalive - keepalive_cost (the sent keep-alives, not `manual`)
-- booked_manual is net, so a manual ping's cost is not taken off a second time. Both cost terms
-- come from the `calls` view, so each host call is counted once (§6.15.2): a spend entry that
-- has its own call event is not added again. A call's cost joins the request extras on its
-- currency = the request's cost.currency. A row with no currency counts as `usd`, as before this
-- change (the old view wrote 'USD'; the sender's enum is lowercase). `spend_call_cost` is the old name of `call_cost`; it
-- stays for an existing query.
CREATE OR REPLACE VIEW savings DEFINER = CURRENT_USER SQL SECURITY DEFINER AS
SELECT
    producer_id,
    day,
    currency,
    sum(b_preset) AS booked_preset,
    sum(b_keepalive) AS booked_keepalive,
    sum(c_call) AS call_cost,
    sum(c_call) AS spend_call_cost,
    sum(c_keepalive) AS keepalive_cost,
    sum(b_preset) - sum(c_call) AS saving_preset,
    sum(b_keepalive) - sum(c_keepalive) AS saving_keepalive,
    sum(b_manual) AS saving_manual,
    sum(b_defer) AS saving_defer,
    sum(b_preset) - sum(c_call) + sum(b_keepalive) - sum(c_keepalive) + sum(b_manual) + sum(b_defer) AS total_saved
FROM (
    SELECT
        producer_id,
        toDate(at) AS day,
        CAST(coalesce(cost_currency, 'usd') AS String) AS currency,
        x_num['booked_preset'] AS b_preset,
        x_num['booked_keepalive'] AS b_keepalive,
        x_num['booked_manual'] AS b_manual,
        x_num['booked_defer'] AS b_defer,
        0.0 AS c_call,
        0.0 AS c_keepalive
    FROM request_events
    UNION ALL
    SELECT
        producer_id,
        toDate(at),
        CAST(coalesce(currency, 'usd') AS String),
        0.0, 0.0, 0.0, 0.0,
        if(reason = 'keepalive', 0.0, assumeNotNull(cost)),
        if(reason = 'keepalive' AND coalesce(outcome, 'sent') = 'sent' AND coalesce(keepalive_kind, '') != 'manual',
           assumeNotNull(cost), 0.0)
    FROM calls
    WHERE cost IS NOT NULL
)
GROUP BY producer_id, day, currency;

-- machine_traffic_mix: per producer_id/day, the share saved and the traffic-shape variables that
-- plausibly explain a savings-rate difference between two machines, so a researcher does not have
-- to rebuild this join by hand each time (accountant#85, Grafana "traffic mix" dashboard). Built
-- on `requests`, not `request_events`, so `pipeline_share` and `reliable` are read from their one
-- real definition (that view) rather than recomputed here with a chance to drift from it.
CREATE OR REPLACE VIEW machine_traffic_mix DEFINER = CURRENT_USER SQL SECURITY DEFINER AS
SELECT
    producer_id,
    toDate(at) AS day,
    count() AS requests,
    -- The pipeline's savings share, averaged over the day. avg() skips NULL rows on its own, so a
    -- request with no `cost.amount` (no Pricer, or billing_mode != api) drops out rather than
    -- reading as a 0.
    avg(pipeline_share) AS avg_pipeline_share,
    -- tool_loop_share: share of requests whose trigger gives the engine removable tool-result
    -- bytes to sweep or defer (tool_result, mixed) -- a structural ceiling on savings%, not an
    -- engine-quality signal.
    countIf(trigger_kind IN ('tool_result', 'mixed')) / count() AS tool_loop_share,
    -- cache_hot_share: a cold-cache request has no warm prefix for the cache-aware savings paths
    -- to use.
    countIf(cache_phase = 'hot') / count() AS cache_hot_share,
    -- unreliable_rate: requests.reliable false means a fatal failed check, so this request's
    -- figures are excluded from a `reliable`-filtered saving study -- a high rate here means a
    -- machine's true savings may be under-counted, not that the engine saved less.
    countIf(NOT reliable) / count() AS unreliable_rate,
    -- fallback_rate: share of requests where the context-guru proxy did not accept the
    -- accountant's own measured figure and booked its own estimate instead (x.acc_fallback,
    -- §6.12) -- a high rate means avg_pipeline_share is not measuring the same thing across
    -- machines being compared.
    countIf(mapContains(x_str, 'acc_fallback')) / count() AS fallback_rate,
    -- tokens_saved_gross: the engine's own component-level saving, in engine tokens
    -- (cg_components[].saved_gross, events.md Sec6.9.2 -- TokensBefore - TokensAfter, not bytes),
    -- summed over the day. Unlike avg_pipeline_share, this does not depend on the context-guru
    -- proxy's x.* extras (§6.12) -- it comes straight from cg_components, which Cortex fills too
    -- when the context-guru engine runs through its plugin (events.md §12, open question 6). A
    -- real, non-zero signal on Cortex-sourced traffic, where avg_pipeline_share reads 0 (#1833).
    sum(arraySum(arrayMap(c -> coalesce(c.saved_gross, 0), cg_components))) AS tokens_saved_gross,
    avg(tools_in_bytes) AS avg_tool_bytes,
    avg(messages_in_bytes) AS avg_msg_bytes,
    avg(messages_in_tokens) AS avg_msg_tokens
FROM requests
GROUP BY producer_id, day;

-- component_mix: per producer_id/day/component/action, how often each cg_components entry fired
-- and what it saved, in engine tokens (events.md Sec6.9.2) -- machine_traffic_mix's aggregate
-- tokens_saved_gross hides which component did the work; this is the breakdown that found it
-- (accountant#85, Grafana "traffic mix" dashboard). Built on request_events directly, like the
-- `components` view, since that view drops producer_id.
CREATE OR REPLACE VIEW component_mix DEFINER = CURRENT_USER SQL SECURITY DEFINER AS
SELECT
    producer_id,
    toDate(at) AS day,
    c.name AS component,
    c.action AS action,
    count() AS n,
    sum(coalesce(c.saved_gross, 0)) AS saved_gross,
    sum(coalesce(c.saved_unique, 0)) AS saved_unique
FROM request_events r ARRAY JOIN cg_components AS c
GROUP BY producer_id, day, component, action;
