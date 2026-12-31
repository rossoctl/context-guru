-- Typed table + materialized view for `accountant.request` (events.md §6.2-§6.9.4), the largest
-- of the four event kinds. Every `otel_logs.LogAttributes` map value is a STRING (the exporter's
-- fixed schema): a scalar number/bool is a numeric string, a nested group is JSON text. Extraction
-- below follows events.md §7's Nullable rule (E4): a field that can be legitimately absent is
-- `Nullable`, and `otel_logs.LogAttributes[key]` missing OR an empty string both become NULL via
-- `nullIf(..., '')`; a field every request always carries stays a plain column.
--
-- RETENTION is a deploy knob, unlike `otel_logs`'s fixed 7 days: `install.sh` seds the
-- `INTERVAL 180 DAY` below before applying this file (same idiom as `cmd_nginx`'s host/cert sed).
-- 180 days is this repo's own default, not from the spec (events.md does not give typed-table
-- retention a number) -- change REQUEST_EVENTS_RETENTION_DAYS at install time, not here.

CREATE TABLE IF NOT EXISTS request_events
(
    -- §6.1 envelope + resource attributes (present on every event, every typed table)
    schema_version              UInt32,
    event_id                    String,
    hash_key_id                 String,
    producer_seq                UInt64,
    producer_id                 String,
    producer_run_id             String,
    producer_kind               LowCardinality(String),
    producer_version            String,
    producer_accountant_version String,
    cg_engine_version           Nullable(String),

    -- §6.2 identity
    user_hash              Nullable(String),
    session_hash           String,
    request_hash           String,
    provider_request_hash  Nullable(String),
    tenant_hash            Nullable(String),
    project_hash           Nullable(String),
    workload_hash          Nullable(String),
    thread_id              String,
    thread_parent          Nullable(String),
    thread_turn            UInt32,

    -- §6.3 client/route/model/params
    client_name             LowCardinality(String),
    client_version          Nullable(String),
    route_provider          LowCardinality(String),
    route_dialect           LowCardinality(String),
    route_host_hash         String,
    route_billing_mode      LowCardinality(String),
    route_redirected        Nullable(Bool),
    model_requested         String,
    model_sent              String,
    model_key               Nullable(String),
    model_context_window    Nullable(UInt32),
    model_context_window_exact Nullable(Bool),
    params_stream           Bool,
    params_max_tokens       Nullable(UInt32),
    params_effort           LowCardinality(Nullable(String)),
    params_thinking_mode    LowCardinality(Nullable(String)),
    params_thinking_budget  Nullable(UInt32),
    params_tool_choice      LowCardinality(Nullable(String)),
    params_temperature      Nullable(Float64),
    params_top_p            Nullable(Float64),
    params_retry            Nullable(UInt32),

    -- §6.4 timing (gaps are view-computed in 006_curated_views.sql, not stored here)
    time_tz_offset_min   Nullable(Int32),
    time_body_read_ms    UInt32,
    time_pipeline_ms     Nullable(UInt32),
    time_cg_engine_ms    Nullable(UInt32),
    time_connect_ms      Nullable(UInt32),
    time_ttfb_ms         Nullable(UInt32),
    time_first_token_ms  Nullable(UInt32),
    time_response_end_ms Nullable(UInt32),
    time_total_ms        UInt32,

    -- §6.5 request structure, per section (tools/system/messages) x copy (in/out)
    tools_in_count    UInt32,  tools_in_bytes    UInt32,  tools_in_media_bytes    UInt32,  tools_in_tokens    Nullable(UInt32),  tools_in_max_bytes    UInt32,
    tools_out_count   UInt32,  tools_out_bytes   UInt32,  tools_out_media_bytes   UInt32,  tools_out_tokens   Nullable(UInt32),  tools_out_max_bytes   UInt32,
    system_in_count   UInt32,  system_in_bytes   UInt32,  system_in_media_bytes  UInt32,  system_in_tokens   Nullable(UInt32),  system_in_max_bytes   UInt32,
    system_out_count  UInt32,  system_out_bytes  UInt32,  system_out_media_bytes UInt32,  system_out_tokens  Nullable(UInt32),  system_out_max_bytes  UInt32,
    messages_in_count   UInt32, messages_in_bytes   UInt32, messages_in_media_bytes   UInt32, messages_in_tokens   Nullable(UInt32), messages_in_max_bytes   UInt32,
    messages_out_count  UInt32, messages_out_bytes  UInt32, messages_out_media_bytes  UInt32, messages_out_tokens  Nullable(UInt32), messages_out_max_bytes  UInt32,
    messages_in_tokens_basis  LowCardinality(Nullable(String)),
    messages_out_tokens_basis LowCardinality(Nullable(String)),

    -- message-shape counts (messages section only, per §6.5)
    msg_user              Nullable(UInt32),
    msg_assistant          Nullable(UInt32),
    blk_text               Nullable(UInt32),
    blk_tool_use            Nullable(UInt32),
    blk_tool_result         Nullable(UInt32),
    blk_thinking            Nullable(UInt32),
    blk_image_base64         Nullable(UInt32),
    blk_image_url            Nullable(UInt32),
    blk_image_file            Nullable(UInt32),
    blk_document_base64        Nullable(UInt32),
    blk_document_url           Nullable(UInt32),
    blk_document_file         Nullable(UInt32),
    blk_document_text         Nullable(UInt32),
    tool_result_bytes          Nullable(UInt32),
    tool_result_max_bytes      Nullable(UInt32),
    opaque_bytes                Nullable(UInt32),

    -- cache structure: breakpoints / prefix-at-breakpoints / common_prefix.
    -- `breakpoints` and `prefix_at_breakpoints` are the RECEIVED body (body.in.*): the client's own
    -- cache marks. `out_breakpoints` and `out_prefix_at_breakpoints` are the FORWARDED body
    -- (body.out.*): the marks after the host's rewrite. A producer that does not change the body
    -- may send only one copy, so read the copy you need, not "whichever is set".
    breakpoints            Array(Tuple(section LowCardinality(String), index UInt32, ttl LowCardinality(String))),
    prefix_at_breakpoints  Array(String),
    out_breakpoints            Array(Tuple(section LowCardinality(String), index UInt32, ttl LowCardinality(String))),
    out_prefix_at_breakpoints  Array(String),
    prefix_at_messages     Array(Tuple(hash String, bytes UInt32)),
    common_prefix_section   LowCardinality(Nullable(String)),
    common_prefix_index     Nullable(UInt32),
    common_prefix_bytes     Nullable(UInt32),

    -- §6.5.1 trigger
    trigger_kind              LowCardinality(String),
    trigger_basis              LowCardinality(String),
    trigger_tool_results_by    Map(String, UInt32),
    trigger_tool_errors        Nullable(UInt32),
    trigger_tool_result_bytes  Nullable(UInt32),
    trigger_parallel           Nullable(Bool),

    -- §6.5.2 tool declarations (list) + scalar
    tools_decl Array(Tuple(
        id     String,
        name   Nullable(String),
        kind   LowCardinality(String),
        bytes  UInt32,
        tokens Nullable(UInt32),
        state  LowCardinality(String),
        search Bool
    )),
    tools_decl_known Bool,

    -- §6.6 response
    resp_status        UInt32,
    resp_error_kind    LowCardinality(Nullable(String)),
    -- §6.6.2 provider error class, under resp.error.*
    resp_error_provider_type LowCardinality(Nullable(String)),
    resp_error_class         LowCardinality(Nullable(String)),
    resp_error_prompt_tokens Nullable(UInt32),
    resp_error_max_tokens    Nullable(UInt32),
    resp_error_limit_tokens  Nullable(UInt32),
    resp_stop_reason   LowCardinality(Nullable(String)),
    resp_bytes         Nullable(UInt32),
    resp_blk_text      Nullable(UInt32),
    resp_blk_thinking  Nullable(UInt32),
    resp_tool_use_by   Map(String, UInt32),
    resp_sse_buffered  Nullable(Bool),

    -- §6.6.1 limits
    limit_api_tokens_left_pct    Nullable(Float64),
    limit_api_requests_left_pct  Nullable(Float64),
    limit_sub_5h_util_pct        Nullable(Float64),
    limit_sub_5h_reset_at        Nullable(DateTime64(3)),
    limit_sub_5h_status          LowCardinality(Nullable(String)),
    limit_sub_7d_util_pct        Nullable(Float64),
    limit_sub_7d_reset_at        Nullable(DateTime64(3)),
    limit_sub_7d_status          LowCardinality(Nullable(String)),
    limit_budget_used_pct        Nullable(Float64),

    -- §6.7 tokens/cost
    tokens_input           UInt32,
    tokens_cache_read      UInt32,
    tokens_cache_write_5m  UInt32,
    tokens_cache_write_1h  UInt32,
    tokens_output          UInt32,
    tokens_reasoning       Nullable(UInt32),
    cost_amount            Nullable(Float64),
    cost_estimated         Nullable(Bool),
    cost_source            LowCardinality(Nullable(String)),
    cost_provenance        LowCardinality(Nullable(String)),
    cost_currency          LowCardinality(Nullable(String)),
    cost_refused           LowCardinality(Nullable(String)),

    -- §6.8 cache/acct result
    acct_computed           Bool,
    cache_phase             LowCardinality(String),
    cache_host_phase        LowCardinality(Nullable(String)),
    cache_host_miss_reason  LowCardinality(Nullable(String)),
    cache_entry_ttl_s       Nullable(UInt32),
    cache_lifetime          LowCardinality(String),
    cache_min_cacheable     Nullable(UInt32),
    cache_boundary_section      LowCardinality(Nullable(String)),
    cache_boundary_index        Nullable(UInt32),
    cache_shared_warm_section   LowCardinality(Nullable(String)),
    cache_shared_warm_index     Nullable(UInt32),
    cache_effects Array(Tuple(
        kind        LowCardinality(String),
        cause       LowCardinality(Nullable(String)),
        ttl         LowCardinality(Nullable(String)),
        in_baseline Bool,
        estimated   Bool,
        from        LowCardinality(Nullable(String)),
        to          LowCardinality(Nullable(String)),
        saved       Tuple(input UInt32, cache_write_5m UInt32, cache_write_1h UInt32, cache_read UInt32),
        caused      Tuple(input UInt32, cache_write_5m UInt32, cache_write_1h UInt32, cache_read UInt32),
        change      String
    )),
    acct_recomputed      Bool,
    acct_failed_checks Array(Tuple(
        name        LowCardinality(String),
        fatal       Bool,
        operator    LowCardinality(Nullable(String)),
        section     LowCardinality(Nullable(String)),
        idx         Nullable(UInt32),
        unit        LowCardinality(Nullable(String)),
        want        Nullable(Float64),
        want_after  Nullable(Float64),
        got         Nullable(Float64),
        got_after   Nullable(Float64),
        claims      Nullable(String),
        ratio_min   Nullable(Float64),
        ratio_max   Nullable(Float64)
    )),
    acct_unpriced        Array(String),
    acct_compaction      Nullable(String),
    acct_interaction        Tuple(input UInt32, cache_write_5m UInt32, cache_write_1h UInt32, cache_read UInt32),
    acct_interaction_caused Tuple(input UInt32, cache_write_5m UInt32, cache_write_1h UInt32, cache_read UInt32),
    acct_storage_tokens      Nullable(UInt32),
    acct_active_ops          Nullable(UInt32),
    acct_oldest_op_turns     Nullable(UInt32),
    acct_estimate_held       Nullable(Bool),

    -- §6.9 operations (list). The sender nests `size_before`, `size_after`, `at` and `call` as
    -- JSON objects (accountant events/ops.go opMap/callMap); the MV below flattens each nested
    -- path into one member: `size_before.bytes` -> size_before_bytes, `at.section` -> at_section,
    -- `call.route.host_hash` -> call_host_hash, `call.tokens.<tier>` -> call_<tier>_tokens.
    -- `call` (spend only) is sparse: most entries leave every `call_*` member NULL because
    -- `kind != "spend"`.
    acct_ops Array(Tuple(
        kind       LowCardinality(String),
        operator   LowCardinality(String),
        change     String,
        reapplied  Bool,
        dry_run    Bool,
        saved      Tuple(input UInt32, cache_write_5m UInt32, cache_write_1h UInt32, cache_read UInt32),
        caused     Tuple(input UInt32, cache_write_5m UInt32, cache_write_1h UInt32, cache_read UInt32),
        estimated  Bool,
        size_before_bytes       Nullable(Int64),
        size_before_tokens      Nullable(Int64),
        size_before_media_bytes Nullable(Int64),
        size_after_bytes        Nullable(Int64),
        size_after_tokens       Nullable(Int64),
        size_after_media_bytes  Nullable(Int64),
        marker_bytes  Nullable(UInt32),
        at_section    LowCardinality(Nullable(String)),
        at_index      Nullable(UInt32),
        call_model          Nullable(String),
        call_host_hash      Nullable(String),
        call_input_tokens          Nullable(UInt32),
        call_cache_read_tokens     Nullable(UInt32),
        call_cache_write_5m_tokens Nullable(UInt32),
        call_cache_write_1h_tokens Nullable(UInt32),
        call_output_tokens  Nullable(UInt32),
        call_detached       Nullable(Bool),
        call_component      LowCardinality(Nullable(String)),
        call_purpose        LowCardinality(Nullable(String)),
        call_cold           Nullable(Bool),
        call_escalated      Nullable(Bool),
        call_candidate_tokens Nullable(UInt32),
        call_accepted       Nullable(Bool),
        call_rejection      LowCardinality(Nullable(String)),
        call_latency_ms     Nullable(UInt32),
        call_cost           Nullable(Float64),
        -- Migration 0002 (#1844, Phase 4): the call id that joins a spend entry to its
        -- accountant.call event (§6.15.2), the call's reason, and a rewrite's applied_call.
        call_id             Nullable(String),
        call_reason         LowCardinality(Nullable(String)),
        applied_call        Nullable(String)
    )),

    -- §6.9.1-6.9.3 cg.* engine/components/keeper
    cg_mode                  LowCardinality(String),
    cg_applied               Bool,
    cg_fallback_reason       LowCardinality(Nullable(String)),
    cg_cache_aware           Bool,
    cg_preset                LowCardinality(String),
    cg_tokens_before         UInt32,
    cg_tokens_after          UInt32,
    cg_frozen_tokens         UInt32,
    cg_prefix_rewritten      Nullable(Bool),
    cg_saved_gross           UInt32,
    cg_saved_unique          UInt32,
    cg_attempted_tokens      Nullable(UInt32),
    cg_restored_tokens       Nullable(UInt32),
    cg_compaction_point         Nullable(UInt32),
    cg_compaction_point_source  LowCardinality(Nullable(String)),
    cg_components Array(Tuple(
        name         LowCardinality(String),
        action       LowCardinality(String),
        reason       Nullable(String),
        mutated      Bool,
        first        Nullable(Bool),
        saved_gross  Nullable(UInt32),
        saved_unique Nullable(UInt32),
        duration_ms  Nullable(UInt32),
        gates        Map(String, String)
    )),
    cg_sweep_applied_cold       Nullable(UInt32),
    cg_sweep_applied_warm       Nullable(UInt32),
    cg_sweep_referenced_later   Nullable(UInt32),
    cg_sweep_false_ref          Nullable(UInt32),
    cg_sweep_false_warm         Nullable(UInt32),
    cg_sweep_reapplied          Nullable(UInt32),
    cg_sweep_warm_gate          LowCardinality(Nullable(String)),
    cg_sweep_warm_rewrite_tokens Nullable(UInt32),
    cg_expand_calls      Nullable(UInt32),
    cg_expand_tokens     Nullable(UInt32),
    cg_expand_reverts    Nullable(UInt32),
    cg_expand_mismatches Nullable(UInt32),
    cg_expand_by_origin Array(Tuple(origin LowCardinality(String), calls UInt32, tokens UInt32, first Bool)),
    cg_defer_list_tokens            Nullable(UInt32),
    cg_defer_loads                  Nullable(UInt32),
    cg_defer_wrong_guesses          Nullable(UInt32),
    cg_defer_searches               Nullable(UInt32),
    cg_defer_dropped_searches       Nullable(UInt32),
    cg_defer_direct_calls           Nullable(UInt32),
    cg_defer_retries_400            Nullable(UInt32),
    cg_defer_client_search_disabled LowCardinality(Nullable(String)),
    cg_defer_probe                  LowCardinality(Nullable(String)),
    cg_split_stable_tokens  Nullable(UInt32),
    cg_split_tail_hash      Nullable(String),
    cg_summary_gate_basis       LowCardinality(Nullable(String)),
    cg_summary_gate_tokens      Nullable(UInt32),
    cg_summary_reserve_written  Nullable(UInt32),
    cg_summary_reserve_used     Nullable(UInt32),
    cg_summary_reserve_age_s    Nullable(UInt32),
    cg_summary_refresh          LowCardinality(Nullable(String)),
    cg_ka_wait_cause             LowCardinality(Nullable(String)),
    cg_ka_wait_timeout_ms        Nullable(UInt32),
    cg_ka_wake_due_ms            Nullable(UInt32),
    cg_ka_open_background        Nullable(UInt32),
    cg_ka_open_teammate          Nullable(UInt32),
    cg_ka_strategy               LowCardinality(Nullable(String)),
    cg_ka_granted_ttl_s          Nullable(UInt32),
    cg_ka_planned_pings          Nullable(UInt32),
    cg_ka_planned_offsets_ms     Array(UInt32),
    cg_ka_held                   Nullable(Bool),
    cg_ka_skip_reason            LowCardinality(Nullable(String)),
    cg_ka_cfg_min_prefix_tokens  Nullable(UInt32),
    cg_ka_cfg_max_pings          Nullable(UInt32),
    cg_ka_cfg_max_body_bytes     Nullable(UInt32),

    -- §6.9.4 plugins (list)
    plugins Array(Tuple(
        name        LowCardinality(String),
        direction   LowCardinality(String),
        phase       LowCardinality(String),
        action      LowCardinality(String),
        reason      Nullable(String),
        mutated     Bool,
        shadow      Bool,
        late        Bool,
        duration_ms Nullable(UInt32)
    )),

    -- §6.12 host extras (§7 E9: only these two maps ever carry an extra; a value's own type check
    -- already happened when it was JSONExtract-built below, not in this column list)
    x_num Map(String, Float64),
    x_str Map(String, String),

    -- derived at insert time, not stored twice elsewhere: the record's own emit time
    at DateTime64(3)
)
ENGINE = MergeTree
PARTITION BY toYYYYMM(at)
ORDER BY (session_hash, thread_id, at)
TTL toDateTime(at) + INTERVAL 180 DAY  -- REQUEST_EVENTS_RETENTION_DAYS, sed'd by install.sh
SETTINGS nullable_serialization_version = 'allow_sparse';

-- Tier-map tuple helper, repeated inline above (ClickHouse has no shared struct types across
-- table defs); kept as one shape everywhere a "saved"/"caused"/"interaction" tier map appears:
-- Tuple(input UInt32, cache_write_5m UInt32, cache_write_1h UInt32, cache_read UInt32).

CREATE MATERIALIZED VIEW IF NOT EXISTS request_events_mv
TO request_events
AS
SELECT
    toUInt32OrZero(LogAttributes['schema_version'])            AS schema_version,
    LogAttributes['event_id']                                   AS event_id,
    LogAttributes['hash_key_id']                                 AS hash_key_id,
    toUInt64OrZero(LogAttributes['producer.seq'])                AS producer_seq,
    -- events.md §6.1's resource table: the OTel-standard `service.*` names are used where OTel
    -- defines one, not an accountant-specific name (round-5 review finding 3).
    ResourceAttributes['service.instance.id']                     AS producer_id,
    ResourceAttributes['producer.run_id']                          AS producer_run_id,
    ResourceAttributes['service.name']                              AS producer_kind,
    ResourceAttributes['service.version']                            AS producer_version,
    ResourceAttributes['producer.accountant.version']                 AS producer_accountant_version,
    -- cg_engine_version is the resource attribute `cg.engine.version` (the engine's version
    -- string), not the record attribute `cg.engine.config_hash` (a config hash) -- two different
    -- fields the original column conflated (round-5 review finding 4).
    nullIf(ResourceAttributes['cg.engine.version'], '')                AS cg_engine_version,

    nullIf(LogAttributes['user_hash'], '')               AS user_hash,
    LogAttributes['session_hash']                         AS session_hash,
    LogAttributes['request_hash']                          AS request_hash,
    nullIf(LogAttributes['provider_request_hash'], '')      AS provider_request_hash,
    nullIf(LogAttributes['tenant_hash'], '')                 AS tenant_hash,
    nullIf(LogAttributes['project_hash'], '')                 AS project_hash,
    nullIf(LogAttributes['workload_hash'], '')                 AS workload_hash,
    LogAttributes['thread.id']                                   AS thread_id,
    nullIf(LogAttributes['thread.parent'], '')                    AS thread_parent,
    toUInt32OrZero(LogAttributes['thread.turn'])                   AS thread_turn,

    LogAttributes['client.name']        AS client_name,
    nullIf(LogAttributes['client.version'], '')           AS client_version,
    LogAttributes['route.provider']      AS route_provider,
    LogAttributes['route.dialect']        AS route_dialect,
    LogAttributes['route.host_hash']       AS route_host_hash,
    LogAttributes['route.billing_mode']     AS route_billing_mode,
    if(LogAttributes['route.redirected'] = '', NULL, LogAttributes['route.redirected'] IN ('true','1'))          AS route_redirected,
    LogAttributes['model.requested']   AS model_requested,
    LogAttributes['model.sent']         AS model_sent,
    nullIf(LogAttributes['model.key'], '')                AS model_key,
    toUInt32OrNull(LogAttributes['model.context_window'])    AS model_context_window,
    if(LogAttributes['model.context_window_exact'] = '', NULL, LogAttributes['model.context_window_exact'] IN ('true','1')) AS model_context_window_exact,
    (LogAttributes['params.stream'] IN ('true','1'))          AS params_stream,
    toUInt32OrNull(LogAttributes['params.max_tokens'])       AS params_max_tokens,
    nullIf(LogAttributes['params.effort'], '')                AS params_effort,
    nullIf(LogAttributes['params.thinking_mode'], '')          AS params_thinking_mode,
    toUInt32OrNull(LogAttributes['params.thinking_budget'])      AS params_thinking_budget,
    nullIf(LogAttributes['params.tool_choice'], '')                AS params_tool_choice,
    toFloat64OrNull(LogAttributes['params.temperature'])            AS params_temperature,
    toFloat64OrNull(LogAttributes['params.top_p'])                   AS params_top_p,
    toUInt32OrNull(LogAttributes['params.retry'])                       AS params_retry,

    toInt32OrNull(LogAttributes['time.tz_offset_min'])     AS time_tz_offset_min,
    toUInt32OrZero(LogAttributes['time.body_read_ms'])      AS time_body_read_ms,
    toUInt32OrNull(LogAttributes['time.pipeline_ms'])        AS time_pipeline_ms,
    toUInt32OrNull(LogAttributes['time.cg_engine_ms'])        AS time_cg_engine_ms,
    toUInt32OrNull(LogAttributes['time.connect_ms'])           AS time_connect_ms,
    toUInt32OrNull(LogAttributes['time.ttfb_ms'])               AS time_ttfb_ms,
    toUInt32OrNull(LogAttributes['time.first_token_ms'])          AS time_first_token_ms,
    toUInt32OrNull(LogAttributes['time.response_end_ms'])          AS time_response_end_ms,
    toUInt32OrZero(LogAttributes['time.total_ms'])                  AS time_total_ms,

    -- events.md §6.5: the sender's real prefix is "body.in"/"body.out", not the section name
    -- (round-5 review finding 1).
    toUInt32OrZero(LogAttributes['body.in.tools.count'])  AS tools_in_count,  toUInt32OrZero(LogAttributes['body.in.tools.bytes'])  AS tools_in_bytes,  toUInt32OrZero(LogAttributes['body.in.tools.media_bytes'])  AS tools_in_media_bytes,  toUInt32OrNull(LogAttributes['body.in.tools.tokens'])  AS tools_in_tokens,  toUInt32OrZero(LogAttributes['body.in.tools.max_bytes'])  AS tools_in_max_bytes,
    toUInt32OrZero(LogAttributes['body.out.tools.count']) AS tools_out_count, toUInt32OrZero(LogAttributes['body.out.tools.bytes']) AS tools_out_bytes, toUInt32OrZero(LogAttributes['body.out.tools.media_bytes']) AS tools_out_media_bytes, toUInt32OrNull(LogAttributes['body.out.tools.tokens']) AS tools_out_tokens, toUInt32OrZero(LogAttributes['body.out.tools.max_bytes']) AS tools_out_max_bytes,
    toUInt32OrZero(LogAttributes['body.in.system.count'])  AS system_in_count,  toUInt32OrZero(LogAttributes['body.in.system.bytes'])  AS system_in_bytes,  toUInt32OrZero(LogAttributes['body.in.system.media_bytes'])  AS system_in_media_bytes,  toUInt32OrNull(LogAttributes['body.in.system.tokens'])  AS system_in_tokens,  toUInt32OrZero(LogAttributes['body.in.system.max_bytes'])  AS system_in_max_bytes,
    toUInt32OrZero(LogAttributes['body.out.system.count']) AS system_out_count, toUInt32OrZero(LogAttributes['body.out.system.bytes']) AS system_out_bytes, toUInt32OrZero(LogAttributes['body.out.system.media_bytes']) AS system_out_media_bytes, toUInt32OrNull(LogAttributes['body.out.system.tokens']) AS system_out_tokens, toUInt32OrZero(LogAttributes['body.out.system.max_bytes']) AS system_out_max_bytes,
    toUInt32OrZero(LogAttributes['body.in.messages.count'])  AS messages_in_count,  toUInt32OrZero(LogAttributes['body.in.messages.bytes'])  AS messages_in_bytes,  toUInt32OrZero(LogAttributes['body.in.messages.media_bytes'])  AS messages_in_media_bytes,  toUInt32OrNull(LogAttributes['body.in.messages.tokens'])  AS messages_in_tokens,  toUInt32OrZero(LogAttributes['body.in.messages.max_bytes'])  AS messages_in_max_bytes,
    toUInt32OrZero(LogAttributes['body.out.messages.count']) AS messages_out_count, toUInt32OrZero(LogAttributes['body.out.messages.bytes']) AS messages_out_bytes, toUInt32OrZero(LogAttributes['body.out.messages.media_bytes']) AS messages_out_media_bytes, toUInt32OrNull(LogAttributes['body.out.messages.tokens']) AS messages_out_tokens, toUInt32OrZero(LogAttributes['body.out.messages.max_bytes']) AS messages_out_max_bytes,
    -- tokens_basis is one field per COPY, not per section (events.md §6.5's "one field for each
    -- copy, not for each section") -- "body.in.tokens_basis", never "messages.in.tokens_basis".
    nullIf(LogAttributes['body.in.tokens_basis'], '')   AS messages_in_tokens_basis,
    nullIf(LogAttributes['body.out.tokens_basis'], '')  AS messages_out_tokens_basis,

    -- Message-shape counts are per-copy too; these columns keep the "in" copy only (the existing
    -- scoping choice this table already made, not expanded here -- see the round-5 review).
    toUInt32OrNull(LogAttributes['body.in.msg.user'])       AS msg_user,
    toUInt32OrNull(LogAttributes['body.in.msg.assistant'])   AS msg_assistant,
    toUInt32OrNull(LogAttributes['body.in.blk.text'])          AS blk_text,
    toUInt32OrNull(LogAttributes['body.in.blk.tool_use'])        AS blk_tool_use,
    toUInt32OrNull(LogAttributes['body.in.blk.tool_result'])       AS blk_tool_result,
    toUInt32OrNull(LogAttributes['body.in.blk.thinking'])            AS blk_thinking,
    toUInt32OrNull(LogAttributes['body.in.blk.image.base64'])          AS blk_image_base64,
    toUInt32OrNull(LogAttributes['body.in.blk.image.url'])               AS blk_image_url,
    toUInt32OrNull(LogAttributes['body.in.blk.image.file'])                AS blk_image_file,
    toUInt32OrNull(LogAttributes['body.in.blk.document.base64'])            AS blk_document_base64,
    toUInt32OrNull(LogAttributes['body.in.blk.document.url'])                 AS blk_document_url,
    toUInt32OrNull(LogAttributes['body.in.blk.document.file'])                  AS blk_document_file,
    toUInt32OrNull(LogAttributes['body.in.blk.document.text'])                   AS blk_document_text,
    toUInt32OrNull(LogAttributes['body.in.tool_result.bytes'])                    AS tool_result_bytes,
    toUInt32OrNull(LogAttributes['body.in.tool_result.max_bytes'])                 AS tool_result_max_bytes,
    toUInt32OrNull(LogAttributes['body.in.opaque_bytes'])                           AS opaque_bytes,

    -- breakpoints/prefix_at_breakpoints are each sent as ONE JSON-string attribute per copy
    -- (events/structure.go's encodeBreakpoints/encodePrefixAtBreakpoints); JSONExtract walks that
    -- text. common_prefix, unlike those two, is sent as three separate flat attributes, one per
    -- member (encodeCommonPrefix) -- not a JSON blob, so it reads like cache.boundary/
    -- cache.shared_warm below, not like breakpoints (round-5 review findings 1 and 2).
    JSONExtract(LogAttributes['body.in.breakpoints'], 'Array(Tuple(section String, index UInt32, ttl String))')             AS breakpoints,
    JSONExtract(LogAttributes['body.in.prefix_at_breakpoints'], 'Array(String)')                                             AS prefix_at_breakpoints,
    JSONExtract(LogAttributes['body.out.breakpoints'], 'Array(Tuple(section String, index UInt32, ttl String))')            AS out_breakpoints,
    JSONExtract(LogAttributes['body.out.prefix_at_breakpoints'], 'Array(String)')                                            AS out_prefix_at_breakpoints,
    -- prefix_at_messages is sent on body.out only (never body.in): it is off by default
    -- (events.prefix_at_messages) and describes the forwarded body, not the one received.
    JSONExtract(LogAttributes['body.out.prefix_at_messages'], 'Array(Tuple(hash String, bytes UInt32))')                      AS prefix_at_messages,
    nullIf(LogAttributes['body.in.common_prefix.section'], '')                                                                AS common_prefix_section,
    toUInt32OrNull(LogAttributes['body.in.common_prefix.index'])                                                               AS common_prefix_index,
    toUInt32OrNull(LogAttributes['body.in.common_prefix.bytes'])                                                                AS common_prefix_bytes,

    LogAttributes['trigger.kind']   AS trigger_kind,
    LogAttributes['trigger.basis']   AS trigger_basis,
    JSONExtract(LogAttributes['trigger.tool_results_by'], 'Map(String, UInt32)')  AS trigger_tool_results_by,
    toUInt32OrNull(LogAttributes['trigger.tool_errors'])                            AS trigger_tool_errors,
    toUInt32OrNull(LogAttributes['trigger.tool_result_bytes'])                       AS trigger_tool_result_bytes,
    if(LogAttributes['trigger.parallel'] = '', NULL, LogAttributes['trigger.parallel'] IN ('true','1'))                                   AS trigger_parallel,

    JSONExtract(LogAttributes['tools.decl'], 'Array(Tuple(id String, name Nullable(String), kind String, bytes UInt32, tokens Nullable(UInt32), state String, search Bool))') AS tools_decl,
    (LogAttributes['tools.decl_known'] IN ('true','1')) AS tools_decl_known,

    toUInt32OrZero(LogAttributes['resp.status'])               AS resp_status,
    nullIf(LogAttributes['resp.error_kind'], '')                 AS resp_error_kind,
    nullIf(LogAttributes['resp.error.provider_type'], '')         AS resp_error_provider_type,
    nullIf(LogAttributes['resp.error.class'], '')                  AS resp_error_class,
    toUInt32OrNull(LogAttributes['resp.error.prompt_tokens'])       AS resp_error_prompt_tokens,
    toUInt32OrNull(LogAttributes['resp.error.max_tokens'])           AS resp_error_max_tokens,
    toUInt32OrNull(LogAttributes['resp.error.limit_tokens'])          AS resp_error_limit_tokens,
    nullIf(LogAttributes['resp.stop_reason'], '')                  AS resp_stop_reason,
    toUInt32OrNull(LogAttributes['resp.bytes'])                     AS resp_bytes,
    toUInt32OrNull(LogAttributes['resp.blk.text'])                   AS resp_blk_text,
    toUInt32OrNull(LogAttributes['resp.blk.thinking'])                 AS resp_blk_thinking,
    JSONExtract(LogAttributes['resp.tool_use_by'], 'Map(String, UInt32)') AS resp_tool_use_by,
    if(LogAttributes['resp.sse_buffered'] = '', NULL, LogAttributes['resp.sse_buffered'] IN ('true','1'))                        AS resp_sse_buffered,

    toFloat64OrNull(LogAttributes['limit.api.tokens_left_pct'])      AS limit_api_tokens_left_pct,
    toFloat64OrNull(LogAttributes['limit.api.requests_left_pct'])     AS limit_api_requests_left_pct,
    toFloat64OrNull(LogAttributes['limit.sub.5h.util_pct'])            AS limit_sub_5h_util_pct,
    parseDateTime64BestEffortOrNull(LogAttributes['limit.sub.5h.reset_at'], 3) AS limit_sub_5h_reset_at,
    nullIf(LogAttributes['limit.sub.5h.status'], '')                    AS limit_sub_5h_status,
    toFloat64OrNull(LogAttributes['limit.sub.7d.util_pct'])              AS limit_sub_7d_util_pct,
    parseDateTime64BestEffortOrNull(LogAttributes['limit.sub.7d.reset_at'], 3) AS limit_sub_7d_reset_at,
    nullIf(LogAttributes['limit.sub.7d.status'], '')                      AS limit_sub_7d_status,
    toFloat64OrNull(LogAttributes['limit.budget.used_pct'])                AS limit_budget_used_pct,

    toUInt32OrZero(LogAttributes['tokens.input'])          AS tokens_input,
    toUInt32OrZero(LogAttributes['tokens.cache_read'])       AS tokens_cache_read,
    toUInt32OrZero(LogAttributes['tokens.cache_write_5m'])    AS tokens_cache_write_5m,
    toUInt32OrZero(LogAttributes['tokens.cache_write_1h'])     AS tokens_cache_write_1h,
    toUInt32OrZero(LogAttributes['tokens.output'])              AS tokens_output,
    toUInt32OrNull(LogAttributes['tokens.reasoning'])            AS tokens_reasoning,
    toFloat64OrNull(LogAttributes['cost.amount'])                 AS cost_amount,
    if(LogAttributes['cost.estimated'] = '', NULL, LogAttributes['cost.estimated'] IN ('true','1'))                  AS cost_estimated,
    nullIf(LogAttributes['cost.source'], '')                        AS cost_source,
    nullIf(LogAttributes['cost.provenance'], '')                     AS cost_provenance,
    nullIf(LogAttributes['cost.currency'], '')                        AS cost_currency,
    nullIf(LogAttributes['cost.refused'], '')                        AS cost_refused,

    (LogAttributes['acct.computed'] IN ('true','1'))         AS acct_computed,
    LogAttributes['cache.phase']                          AS cache_phase,
    nullIf(LogAttributes['cache.host_phase'], '')           AS cache_host_phase,
    nullIf(LogAttributes['cache.host_miss_reason'], '')       AS cache_host_miss_reason,
    toUInt32OrNull(LogAttributes['cache.entry_ttl_s'])          AS cache_entry_ttl_s,
    LogAttributes['cache.lifetime']                              AS cache_lifetime,
    toUInt32OrNull(LogAttributes['cache.min_cacheable'])           AS cache_min_cacheable,
    -- The sender emits each member as its own flat attribute (events/cacheacct.go), never a JSON
    -- blob under the bare name -- round-5 review finding 2.
    nullIf(LogAttributes['cache.boundary.section'], '')           AS cache_boundary_section,
    toUInt32OrNull(LogAttributes['cache.boundary.index'])          AS cache_boundary_index,
    nullIf(LogAttributes['cache.shared_warm.section'], '')         AS cache_shared_warm_section,
    toUInt32OrNull(LogAttributes['cache.shared_warm.index'])        AS cache_shared_warm_index,
    JSONExtract(LogAttributes['cache.effects'], 'Array(Tuple(kind String, cause Nullable(String), ttl Nullable(String), in_baseline Bool, estimated Bool, from Nullable(String), to Nullable(String), saved Tuple(input UInt32, cache_write_5m UInt32, cache_write_1h UInt32, cache_read UInt32), caused Tuple(input UInt32, cache_write_5m UInt32, cache_write_1h UInt32, cache_read UInt32), change String))') AS cache_effects,
    (LogAttributes['acct.recomputed'] IN ('true','1')) AS acct_recomputed,
    JSONExtract(LogAttributes['acct.failed_checks'], 'Array(Tuple(name String, fatal Bool, operator Nullable(String), section Nullable(String), idx Nullable(UInt32), unit Nullable(String), want Nullable(Float64), want_after Nullable(Float64), got Nullable(Float64), got_after Nullable(Float64), claims Nullable(String), ratio_min Nullable(Float64), ratio_max Nullable(Float64)))') AS acct_failed_checks,
    JSONExtract(LogAttributes['acct.unpriced'], 'Array(String)') AS acct_unpriced,
    nullIf(LogAttributes['acct.compaction'], '') AS acct_compaction,
    JSONExtract(LogAttributes['acct.interaction'], 'Tuple(input UInt32, cache_write_5m UInt32, cache_write_1h UInt32, cache_read UInt32)') AS acct_interaction,
    JSONExtract(LogAttributes['acct.interaction_caused'], 'Tuple(input UInt32, cache_write_5m UInt32, cache_write_1h UInt32, cache_read UInt32)') AS acct_interaction_caused,
    toUInt32OrNull(LogAttributes['acct.storage_tokens'])     AS acct_storage_tokens,
    toUInt32OrNull(LogAttributes['acct.active_ops'])           AS acct_active_ops,
    toUInt32OrNull(LogAttributes['acct.oldest_op_turns'])        AS acct_oldest_op_turns,
    if(LogAttributes['acct.estimate_held'] = '', NULL, LogAttributes['acct.estimate_held'] IN ('true','1'))             AS acct_estimate_held,

    -- acct.ops: one JSON object per op, with NESTED objects (see the column comment above). A
    -- flat JSONExtract into the column's Tuple type cannot follow a nested path, so each entry is
    -- read member by member with a JSON path, then CAST to the column's Tuple type. The inner
    -- tuple() has no names, so the CAST is BY POSITION: keep its members in the same order as the
    -- column's Tuple type, or a member lands in the wrong column. A
    -- missing path gives NULL for a Nullable member and the type default for a plain one, the
    -- same result the old flat JSONExtract gave for a missing key.
    arrayMap(o -> CAST(tuple(
            JSONExtractString(o, 'kind'),
            JSONExtractString(o, 'operator'),
            JSONExtractString(o, 'change'),
            JSONExtract(o, 'reapplied', 'Bool'),
            JSONExtract(o, 'dry_run', 'Bool'),
            JSONExtract(o, 'saved', 'Tuple(input UInt32, cache_write_5m UInt32, cache_write_1h UInt32, cache_read UInt32)'),
            JSONExtract(o, 'caused', 'Tuple(input UInt32, cache_write_5m UInt32, cache_write_1h UInt32, cache_read UInt32)'),
            JSONExtract(o, 'estimated', 'Bool'),
            JSONExtract(o, 'size_before', 'bytes', 'Nullable(Int64)'),
            JSONExtract(o, 'size_before', 'tokens', 'Nullable(Int64)'),
            JSONExtract(o, 'size_before', 'media_bytes', 'Nullable(Int64)'),
            JSONExtract(o, 'size_after', 'bytes', 'Nullable(Int64)'),
            JSONExtract(o, 'size_after', 'tokens', 'Nullable(Int64)'),
            JSONExtract(o, 'size_after', 'media_bytes', 'Nullable(Int64)'),
            JSONExtract(o, 'marker_bytes', 'Nullable(UInt32)'),
            JSONExtract(o, 'at', 'section', 'Nullable(String)'),
            JSONExtract(o, 'at', 'index', 'Nullable(UInt32)'),
            JSONExtract(o, 'call', 'model', 'Nullable(String)'),
            JSONExtract(o, 'call', 'route', 'host_hash', 'Nullable(String)'),
            JSONExtract(o, 'call', 'tokens', 'input', 'Nullable(UInt32)'),
            JSONExtract(o, 'call', 'tokens', 'cache_read', 'Nullable(UInt32)'),
            JSONExtract(o, 'call', 'tokens', 'cache_write_5m', 'Nullable(UInt32)'),
            JSONExtract(o, 'call', 'tokens', 'cache_write_1h', 'Nullable(UInt32)'),
            JSONExtract(o, 'call', 'tokens', 'output', 'Nullable(UInt32)'),
            JSONExtract(o, 'call', 'detached', 'Nullable(Bool)'),
            JSONExtract(o, 'call', 'component', 'Nullable(String)'),
            JSONExtract(o, 'call', 'purpose', 'Nullable(String)'),
            JSONExtract(o, 'call', 'cold', 'Nullable(Bool)'),
            JSONExtract(o, 'call', 'escalated', 'Nullable(Bool)'),
            JSONExtract(o, 'call', 'candidate_tokens', 'Nullable(UInt32)'),
            JSONExtract(o, 'call', 'accepted', 'Nullable(Bool)'),
            JSONExtract(o, 'call', 'rejection', 'Nullable(String)'),
            JSONExtract(o, 'call', 'latency_ms', 'Nullable(UInt32)'),
            JSONExtract(o, 'call', 'cost', 'Nullable(Float64)'),
            JSONExtract(o, 'call', 'id', 'Nullable(String)'),
            JSONExtract(o, 'call', 'reason', 'Nullable(String)'),
            JSONExtract(o, 'applied_call', 'Nullable(String)')
        ), 'Tuple(kind String, operator String, change String, reapplied Bool, dry_run Bool, saved Tuple(input UInt32, cache_write_5m UInt32, cache_write_1h UInt32, cache_read UInt32), caused Tuple(input UInt32, cache_write_5m UInt32, cache_write_1h UInt32, cache_read UInt32), estimated Bool, size_before_bytes Nullable(Int64), size_before_tokens Nullable(Int64), size_before_media_bytes Nullable(Int64), size_after_bytes Nullable(Int64), size_after_tokens Nullable(Int64), size_after_media_bytes Nullable(Int64), marker_bytes Nullable(UInt32), at_section Nullable(String), at_index Nullable(UInt32), call_model Nullable(String), call_host_hash Nullable(String), call_input_tokens Nullable(UInt32), call_cache_read_tokens Nullable(UInt32), call_cache_write_5m_tokens Nullable(UInt32), call_cache_write_1h_tokens Nullable(UInt32), call_output_tokens Nullable(UInt32), call_detached Nullable(Bool), call_component Nullable(String), call_purpose Nullable(String), call_cold Nullable(Bool), call_escalated Nullable(Bool), call_candidate_tokens Nullable(UInt32), call_accepted Nullable(Bool), call_rejection Nullable(String), call_latency_ms Nullable(UInt32), call_cost Nullable(Float64), call_id Nullable(String), call_reason Nullable(String), applied_call Nullable(String))'),
        JSONExtractArrayRaw(LogAttributes['acct.ops'])) AS acct_ops,

    LogAttributes['cg.mode']                 AS cg_mode,
    (LogAttributes['cg.applied'] IN ('true','1'))  AS cg_applied,
    nullIf(LogAttributes['cg.fallback_reason'], '') AS cg_fallback_reason,
    (LogAttributes['cg.cache_aware'] IN ('true','1')) AS cg_cache_aware,
    LogAttributes['cg.preset']                      AS cg_preset,
    toUInt32OrZero(LogAttributes['cg.tokens_before']) AS cg_tokens_before,
    toUInt32OrZero(LogAttributes['cg.tokens_after'])   AS cg_tokens_after,
    toUInt32OrZero(LogAttributes['cg.frozen_tokens'])   AS cg_frozen_tokens,
    if(LogAttributes['cg.prefix_rewritten'] = '', NULL, LogAttributes['cg.prefix_rewritten'] IN ('true','1'))   AS cg_prefix_rewritten,
    toUInt32OrZero(LogAttributes['cg.saved_gross'])       AS cg_saved_gross,
    toUInt32OrZero(LogAttributes['cg.saved_unique'])       AS cg_saved_unique,
    toUInt32OrNull(LogAttributes['cg.attempted_tokens'])    AS cg_attempted_tokens,
    toUInt32OrNull(LogAttributes['cg.restored_tokens'])      AS cg_restored_tokens,
    toUInt32OrNull(LogAttributes['cg.compaction_point'])      AS cg_compaction_point,
    nullIf(LogAttributes['cg.compaction_point_source'], '')    AS cg_compaction_point_source,
    JSONExtract(LogAttributes['cg.components'], 'Array(Tuple(name String, action String, reason Nullable(String), mutated Bool, first Nullable(Bool), saved_gross Nullable(UInt32), saved_unique Nullable(UInt32), duration_ms Nullable(UInt32), gates Map(String, String)))') AS cg_components,
    toUInt32OrNull(LogAttributes['cg.sweep.applied_cold'])       AS cg_sweep_applied_cold,
    toUInt32OrNull(LogAttributes['cg.sweep.applied_warm'])        AS cg_sweep_applied_warm,
    toUInt32OrNull(LogAttributes['cg.sweep.referenced_later'])     AS cg_sweep_referenced_later,
    toUInt32OrNull(LogAttributes['cg.sweep.false_ref'])              AS cg_sweep_false_ref,
    toUInt32OrNull(LogAttributes['cg.sweep.false_warm'])              AS cg_sweep_false_warm,
    toUInt32OrNull(LogAttributes['cg.sweep.reapplied'])                AS cg_sweep_reapplied,
    nullIf(LogAttributes['cg.sweep.warm_gate'], '')                      AS cg_sweep_warm_gate,
    toUInt32OrNull(LogAttributes['cg.sweep.warm_rewrite_tokens'])         AS cg_sweep_warm_rewrite_tokens,
    toUInt32OrNull(LogAttributes['cg.expand.calls'])      AS cg_expand_calls,
    toUInt32OrNull(LogAttributes['cg.expand.tokens'])      AS cg_expand_tokens,
    toUInt32OrNull(LogAttributes['cg.expand.reverts'])      AS cg_expand_reverts,
    toUInt32OrNull(LogAttributes['cg.expand.mismatches'])    AS cg_expand_mismatches,
    JSONExtract(LogAttributes['cg.expand.by_origin'], 'Array(Tuple(origin String, calls UInt32, tokens UInt32, first Bool))') AS cg_expand_by_origin,
    toUInt32OrNull(LogAttributes['cg.defer.list_tokens'])             AS cg_defer_list_tokens,
    toUInt32OrNull(LogAttributes['cg.defer.loads'])                    AS cg_defer_loads,
    toUInt32OrNull(LogAttributes['cg.defer.wrong_guesses'])             AS cg_defer_wrong_guesses,
    toUInt32OrNull(LogAttributes['cg.defer.searches'])                   AS cg_defer_searches,
    toUInt32OrNull(LogAttributes['cg.defer.dropped_searches'])            AS cg_defer_dropped_searches,
    toUInt32OrNull(LogAttributes['cg.defer.direct_calls'])                 AS cg_defer_direct_calls,
    toUInt32OrNull(LogAttributes['cg.defer.retries_400'])                   AS cg_defer_retries_400,
    nullIf(LogAttributes['cg.defer.client_search_disabled'], '')           AS cg_defer_client_search_disabled,
    nullIf(LogAttributes['cg.defer.probe'], '')                                AS cg_defer_probe,
    toUInt32OrNull(LogAttributes['cg.split.stable_tokens'])  AS cg_split_stable_tokens,
    nullIf(LogAttributes['cg.split.tail_hash'], '')            AS cg_split_tail_hash,
    nullIf(LogAttributes['cg.summary.gate_basis'], '')   AS cg_summary_gate_basis,
    toUInt32OrNull(LogAttributes['cg.summary.gate_tokens']) AS cg_summary_gate_tokens,
    toUInt32OrNull(LogAttributes['cg.summary.reserve_written']) AS cg_summary_reserve_written,
    toUInt32OrNull(LogAttributes['cg.summary.reserve_used'])     AS cg_summary_reserve_used,
    toUInt32OrNull(LogAttributes['cg.summary.reserve_age_s'])    AS cg_summary_reserve_age_s,
    nullIf(LogAttributes['cg.summary.refresh'], '')              AS cg_summary_refresh,
    nullIf(LogAttributes['cg.ka.wait_cause'], '')     AS cg_ka_wait_cause,
    toUInt32OrNull(LogAttributes['cg.ka.wait_timeout_ms']) AS cg_ka_wait_timeout_ms,
    toUInt32OrNull(LogAttributes['cg.ka.wake_due_ms'])       AS cg_ka_wake_due_ms,
    toUInt32OrNull(LogAttributes['cg.ka.open_background']) AS cg_ka_open_background,
    toUInt32OrNull(LogAttributes['cg.ka.open_teammate'])   AS cg_ka_open_teammate,
    nullIf(LogAttributes['cg.ka.strategy'], '')                    AS cg_ka_strategy,
    toUInt32OrNull(LogAttributes['cg.ka.granted_ttl_s'])             AS cg_ka_granted_ttl_s,
    toUInt32OrNull(LogAttributes['cg.ka.planned_pings'])               AS cg_ka_planned_pings,
    JSONExtract(LogAttributes['cg.ka.planned_offsets_ms'], 'Array(UInt32)') AS cg_ka_planned_offsets_ms,
    if(LogAttributes['cg.ka.held'] = '', NULL, LogAttributes['cg.ka.held'] IN ('true','1'))                               AS cg_ka_held,
    nullIf(LogAttributes['cg.ka.skip_reason'], '')                            AS cg_ka_skip_reason,
    toUInt32OrNull(LogAttributes['cg.ka.cfg.min_prefix_tokens'])                AS cg_ka_cfg_min_prefix_tokens,
    toUInt32OrNull(LogAttributes['cg.ka.cfg.max_pings'])                          AS cg_ka_cfg_max_pings,
    toUInt32OrNull(LogAttributes['cg.ka.cfg.max_body_bytes'])                      AS cg_ka_cfg_max_body_bytes,

    JSONExtract(LogAttributes['plugins'], 'Array(Tuple(name String, direction String, phase String, action String, reason Nullable(String), mutated Bool, shadow Bool, late Bool, duration_ms Nullable(UInt32)))') AS plugins,

    -- Extras (§6.12): the wire sends one attribute per extra, named `x.<service.name>.<key>`.
    -- OTLP/HTTP log attributes are always strings on the wire, so the shape check (keep
    -- int/double/bool, or a hash/enum-shaped string; drop anything else) runs here, "one level
    -- later" than the collector's own name-only allowlist, per events.md §7's own description of
    -- this mechanism. The map key is the LAST dot-separated segment of the attribute name (the
    -- `<key>` part) -- matching this view's own pre-existing bare-key lookups elsewhere
    -- (`006_curated_views.sql`'s `x_num['booked_preset']` etc, which name a context-guru extra by
    -- `<key>` alone, per its own comment there). This deliberately drops `<service.name>`, so two
    -- hosts declaring the SAME `<key>` collide in one map entry -- an accepted limitation, not
    -- events.md §6.12 point 5's stricter "stay apart" rule, which would need the full qualified
    -- name as the key instead; revisit if a deployment actually runs two hosts with colliding
    -- extra names.
    mapApply(
        (k, v) -> (splitByChar('.', k)[-1], multiIf(v = 'true', 1.0, v = 'false', 0.0, toFloat64OrZero(v))),
        mapFilter((k, v) -> startsWith(k, 'x.') AND (v IN ('true', 'false') OR toFloat64OrNull(v) IS NOT NULL), LogAttributes)
    ) AS x_num,
    mapApply(
        (k, v) -> (splitByChar('.', k)[-1], v),
        mapFilter((k, v) -> startsWith(k, 'x.') AND v NOT IN ('true', 'false') AND toFloat64OrNull(v) IS NULL
            AND (match(v, '^[0-9a-f]{32}$') OR match(v, '^[a-z][a-z0-9_]{0,31}$')), LogAttributes)
    ) AS x_str,

    Timestamp AS at
FROM otel_logs
WHERE EventName = 'accountant.request';
