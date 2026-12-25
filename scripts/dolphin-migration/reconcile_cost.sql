-- =============================================================================
-- DolphinLitePark -> new-api External Cost & Gross Margin Reconciliation SQL
-- =============================================================================
-- For a shared, read-only report across all three engines use audit_snapshot.py
-- report --help. These legacy SQL comparisons require prevalidated JSON, use as_of
-- as the exclusive lifecycle cutoff, and leave supplier prices unset by design.
-- Target Engines:
--   - Primary dialect: PostgreSQL >= 12 (JSONB operators `->>`, `#>`, `#>>`)
--   - Annotated compatible counterpart: MySQL >= 8.0 (Section 4, including Relay,
--     Task, and Section 3 Anomaly Buckets using `JSON_VALID`, `JSON_UNQUOTE(JSON_EXTRACT(...))`, `JSON_LENGTH`)
--   - Concise SQLite >= 3.38 (JSON1) adaptation notes (Section 5)
--
-- Data Sources (new-api schema — query DB directly or via Root privilege;
-- non-Root Admin API exports strip `other.root_info` such as `upstream_task_id`!):
--   - `logs`     (model/log.go: Type 2=Consume, 5=Error, 6=Refund; `created_at` Unix sec)
--   - `tasks`    (model/task.go: terminal `status`, `submit_time`, `properties`, `private_data`)
--   - `channels` (model/channel.go: `name`, `tag`, `setting` -> `cost_multiplier`)
--
-- IMPORTANT — `LOG_DSN` / ClickHouse Split-Database Deployments:
--   When new-api is configured with a separate `LOG_DSN` (dedicated PostgreSQL/MySQL
--   log DB or ClickHouse), `logs` resides in the log database while `channels` and
--   `tasks` remain in the primary `SQL_DSN` database. In split-DB mode, single-DB
--   `logs LEFT JOIN channels LEFT JOIN tasks` CANNOT run directly; instead:
--     1. Extract aggregated `logs` metrics from `LOG_DSN` / ClickHouse keyed by
--        `(channel_id, effective_upstream_model, usage_semantic, billing_source)` (Section 1)
--        or by user, channel, public task ID and event (Sections 2 & 3). On ClickHouse, use `JSONExtractString(other, ...)`,
--        `JSONExtractInt(other, ...)`, and `JSONLength(other, 'admin_info', 'use_channel')`.
--     2. Join those extracts against `channels`, `tasks`, and `supplier_cost_rates`
--        externally (BI / DuckDB / PostgreSQL `postgres_fdw`).
--
-- IMPORTANT — Cost Proxy vs Formal Finance Close:
--   * `est_cost_usd_by_k = net_revenue_usd * channel_cost_multiplier` is an
--     APPROXIMATE channel-tier proxy ONLY. It is sensitive to customer group discounts
--     (`group_ratio`), sell-price vs official-list-price spread, and intra-channel K
--     spread (e.g. unified VolcAsset channels spanning 34%–72% K).
--   * For formal finance close, populate the `provider_model_unit_cost` CTE (or swap
--     it for a persistent `supplier_cost_rates` table) to compute exact per-model
--     `exact_cost_usd` and `exact_gross_margin_usd` from actual metered usage quantities.
--
-- Parameters (replace placeholders or bind via psql `-v` / BI tool):
--   :start_ts     = Unix epoch seconds inclusive (e.g. EXTRACT(EPOCH FROM DATE '2026-12-01')::bigint)
--   :end_ts       = Unix epoch seconds exclusive (e.g. EXTRACT(EPOCH FROM DATE '2026-12-02')::bigint)
--   :quota_unit   = 500000.0  (new-api common.QuotaPerUnit = $1.00 USD)
--   :fx_usd_cny   = 7.3       (agreed system FX rate)
--
-- External Supplier Rate Table Schema (for exact finance-close `provider_model_unit_cost` join):
--   supplier_cost_rates(
--     provider_tag TEXT,          -- e.g. '360商中'
--     upstream_model_name TEXT,   -- e.g. 'deepseek/deepseek-v4-flash'
--     input_usd_per_1m NUMERIC,
--     output_usd_per_1m NUMERIC,
--     cache_read_usd_per_1m NUMERIC,
--     cache_write_5m_usd_per_1m NUMERIC,
--     cache_write_1h_usd_per_1m NUMERIC,
--     cache_write_12h_usd_per_1m NUMERIC,
--     image_usd_per_unit NUMERIC,
--     video_usd_per_sec NUMERIC,
--     video_usd_per_1m_tokens NUMERIC,
--     task_count_usd_per_unit NUMERIC
--   )
-- =============================================================================


-- =============================================================================
-- SECTION 1 (PostgreSQL): Relay Requests (Text / Audio / HTTP Image) Reconciliation
--   - Excludes task logs (`is_task = true`), which are reconciled in Section 2.
--   - Effective model name uses `COALESCE(NULLIF(other->>'upstream_model_name',''), model_name)`.
--   - Deducts `Type = 6` refunds from `Type = 2` consume rows.
--   - Branches on `usage_semantic` (`anthropic` vs OpenAI/Gemini) to compute net
--     non-cached input tokens and 5m / 1h / 12h cache-write tokens accurately.
-- =============================================================================
WITH params AS (
  SELECT
    EXTRACT(EPOCH FROM (date_trunc('day', now() AT TIME ZONE 'UTC') - INTERVAL '1 day'))::bigint AS start_ts,
    EXTRACT(EPOCH FROM date_trunc('day', now() AT TIME ZONE 'UTC'))::bigint                      AS end_ts,
    500000.0::numeric                                                                           AS quota_per_unit,
    7.3::numeric                                                                                AS fx_usd_cny
),
-- Exact Finance-Close Rate Table CTE Template:
-- Replace the `WHERE FALSE` placeholder below with `SELECT ... FROM supplier_cost_rates`
-- (or inline VALUES rows) to compute exact per-(provider_tag, upstream_model_name) supplier
-- cost & gross margin without channel-K / group-discount distortion.
provider_model_unit_cost AS (
  SELECT
    NULL::text    AS provider_tag,
    NULL::text    AS upstream_model_name,
    NULL::numeric AS input_usd_per_1m,
    NULL::numeric AS output_usd_per_1m,
    NULL::numeric AS cache_read_usd_per_1m,
    NULL::numeric AS cache_write_5m_usd_per_1m,
    NULL::numeric AS cache_write_1h_usd_per_1m,
    NULL::numeric AS cache_write_12h_usd_per_1m,
    NULL::numeric AS image_usd_per_unit
  WHERE FALSE
),
relay_logs AS (
  SELECT
    l.id,
    l.created_at,
    l.type,
    l.channel_id,
    c.name AS channel_name,
    COALESCE(c.tag, '') AS channel_tag,
    COALESCE(
      NULLIF(
        CASE WHEN c.setting IS NOT NULL AND left(btrim(c.setting), 1) = '{'
             THEN (c.setting::jsonb)->>'cost_multiplier'
        END,
        ''
      )::numeric,
      1.0
    ) AS channel_cost_multiplier,
    l.model_name AS client_model_name,
    CASE
      WHEN l.other IS NOT NULL AND left(btrim(l.other), 1) = '{'
      THEN l.other::jsonb
      ELSE '{}'::jsonb
    END AS other_json,
    l.quota,
    l.prompt_tokens,
    l.completion_tokens,
    l.is_stream
  FROM logs l
  CROSS JOIN params p
  LEFT JOIN channels c ON c.id = l.channel_id
  WHERE l.created_at >= p.start_ts
    AND l.created_at <  p.end_ts
    AND l.type IN (2, 6)
    AND COALESCE(
      CASE WHEN l.other IS NOT NULL AND left(btrim(l.other), 1) = '{'
           THEN (l.other::jsonb)->>'is_task'
      END,
      'false'
    ) <> 'true'
),
relay_normalized AS (
  SELECT
    r.id,
    r.type,
    r.channel_id,
    r.channel_name,
    r.channel_tag,
    r.channel_cost_multiplier,
    r.client_model_name,
    COALESCE(NULLIF(r.other_json->>'upstream_model_name', ''), r.client_model_name) AS effective_upstream_model,
    COALESCE(NULLIF(r.other_json->>'billing_source', ''), 'unknown')                 AS billing_source,
    COALESCE(NULLIF(r.other_json->>'billing_mode', ''), 'legacy')                   AS billing_mode,
    CASE
      WHEN r.other_json->>'usage_semantic' = 'anthropic'
        OR COALESCE(r.other_json->>'claude', 'false') = 'true'
      THEN 'anthropic'
      ELSE 'openai_compatible'
    END AS usage_semantic,
    -- Signed quota: Type=2 consume is positive, Type=6 refund is negative.
    CASE WHEN r.type = 2 THEN r.quota WHEN r.type = 6 THEN -r.quota ELSE 0 END AS net_quota,
    -- Only count billed token/image usage on Type=2 rows (Type=6 refunds reverse quota).
    CASE WHEN r.type = 2 THEN r.prompt_tokens ELSE 0 END                       AS raw_prompt_tokens,
    CASE WHEN r.type = 2 THEN r.completion_tokens ELSE 0 END                   AS completion_tokens,
    CASE WHEN r.type = 2 THEN COALESCE(NULLIF(r.other_json->>'cache_tokens', '')::bigint, 0) ELSE 0 END AS cache_read_tokens,
    CASE
      WHEN r.type <> 2 THEN 0
      WHEN NULLIF(r.other_json->>'cache_creation_tokens_5m', '') IS NOT NULL
        THEN (r.other_json->>'cache_creation_tokens_5m')::bigint
      ELSE GREATEST(
        COALESCE(NULLIF(r.other_json->>'cache_creation_tokens', '')::bigint, 0)
        - COALESCE(NULLIF(r.other_json->>'cache_creation_tokens_1h', '')::bigint, 0)
        - COALESCE(NULLIF(r.other_json->>'cache_creation_tokens_12h', '')::bigint, 0),
        0
      )
    END AS cache_write_5m_tokens,
    CASE WHEN r.type = 2 THEN COALESCE(NULLIF(r.other_json->>'cache_creation_tokens_1h', '')::bigint, 0) ELSE 0 END  AS cache_write_1h_tokens,
    CASE WHEN r.type = 2 THEN COALESCE(NULLIF(r.other_json->>'cache_creation_tokens_12h', '')::bigint, 0) ELSE 0 END AS cache_write_12h_tokens,
    CASE WHEN r.type = 2 THEN COALESCE(NULLIF(r.other_json->>'image_count', '')::bigint, 0) ELSE 0 END               AS billed_image_count,
    -- Anomaly flags for visibility
    (COALESCE(r.other_json #>> '{admin_info,local_count_tokens}', 'false') = 'true') AS is_local_count_tokens,
    (
      jsonb_typeof(r.other_json->'stream_status') = 'object'
      AND (
        COALESCE(r.other_json #>> '{stream_status,status}', 'ok') <> 'ok'
        OR COALESCE(r.other_json #>> '{stream_status,end_reason}', '') NOT IN ('', 'done', 'eof', 'handler_stop')
      )
    ) AS is_stream_abnormal,
    (
      CASE
        WHEN jsonb_typeof(r.other_json #> '{admin_info,use_channel}') = 'array'
        THEN jsonb_array_length(r.other_json #> '{admin_info,use_channel}')
        ELSE 0
      END > 1
    ) AS is_retried_request
  FROM relay_logs r
),
relay_with_net_input AS (
  SELECT
    rn.*,
    CASE
      -- Anthropic semantic: `prompt_tokens` (`input_tokens`) ALREADY excludes cache reads & writes.
      WHEN rn.usage_semantic = 'anthropic' THEN rn.raw_prompt_tokens
      -- OpenAI / Gemini semantic: `prompt_tokens` INCLUDES cache reads & writes; subtract to get net uncached input.
      ELSE GREATEST(
        rn.raw_prompt_tokens
        - rn.cache_read_tokens
        - rn.cache_write_5m_tokens
        - rn.cache_write_1h_tokens
        - rn.cache_write_12h_tokens,
        0
      )
    END AS net_input_tokens
  FROM relay_normalized rn
)
SELECT
  rn.channel_id,
  rn.channel_name,
  rn.channel_tag,
  rn.channel_cost_multiplier,
  rn.client_model_name,
  rn.effective_upstream_model,
  rn.usage_semantic,
  rn.billing_source,
  COUNT(*) FILTER (WHERE rn.type = 2)                                   AS consume_count,
  COUNT(*) FILTER (WHERE rn.type = 6)                                   AS refund_count,
  SUM(rn.net_input_tokens)                                              AS total_net_input_tokens,
  SUM(rn.completion_tokens)                                             AS total_completion_tokens,
  SUM(rn.cache_read_tokens)                                             AS total_cache_read_tokens,
  SUM(rn.cache_write_5m_tokens)                                         AS total_cache_write_5m_tokens,
  SUM(rn.cache_write_1h_tokens)                                         AS total_cache_write_1h_tokens,
  SUM(rn.cache_write_12h_tokens)                                        AS total_cache_write_12h_tokens,
  SUM(rn.billed_image_count)                                            AS total_billed_images,
  SUM(rn.net_quota)                                                     AS net_revenue_quota,
  ROUND(SUM(rn.net_quota) / p.quota_per_unit, 6)                        AS net_revenue_usd,
  ROUND((SUM(rn.net_quota) / p.quota_per_unit) * p.fx_usd_cny, 4)       AS net_revenue_cny,
  -- APPROXIMATE channel-tier proxy ONLY (sensitive to group_ratio discounts, sell vs official
  -- list price spread, and intra-channel multi-model K spread; DO NOT use for formal finance close).
  ROUND((SUM(rn.net_quota) / p.quota_per_unit) * rn.channel_cost_multiplier, 6) AS est_cost_usd_by_k,
  ROUND((SUM(rn.net_quota) / p.quota_per_unit) * (1.0 - rn.channel_cost_multiplier), 6) AS est_gross_margin_usd_by_k,
  -- Exact finance-close supplier cost & margin (non-NULL once `provider_model_unit_cost` is populated)
  CASE
    WHEN pmuc.provider_tag IS NOT NULL THEN ROUND(
      (
        SUM(rn.net_input_tokens) * COALESCE(pmuc.input_usd_per_1m, 0)
        + SUM(rn.completion_tokens) * COALESCE(pmuc.output_usd_per_1m, 0)
        + SUM(rn.cache_read_tokens) * COALESCE(pmuc.cache_read_usd_per_1m, pmuc.input_usd_per_1m, 0)
        + SUM(rn.cache_write_5m_tokens) * COALESCE(pmuc.cache_write_5m_usd_per_1m, pmuc.input_usd_per_1m, 0)
        + SUM(rn.cache_write_1h_tokens) * COALESCE(pmuc.cache_write_1h_usd_per_1m, pmuc.input_usd_per_1m, 0)
        + SUM(rn.cache_write_12h_tokens) * COALESCE(pmuc.cache_write_12h_usd_per_1m, pmuc.input_usd_per_1m, 0)
      ) / 1000000.0
      + SUM(rn.billed_image_count) * COALESCE(pmuc.image_usd_per_unit, 0),
      6
    )
    ELSE NULL
  END AS exact_cost_usd,
  CASE
    WHEN pmuc.provider_tag IS NOT NULL THEN ROUND(
      (SUM(rn.net_quota) / p.quota_per_unit) - (
        (
          SUM(rn.net_input_tokens) * COALESCE(pmuc.input_usd_per_1m, 0)
          + SUM(rn.completion_tokens) * COALESCE(pmuc.output_usd_per_1m, 0)
          + SUM(rn.cache_read_tokens) * COALESCE(pmuc.cache_read_usd_per_1m, pmuc.input_usd_per_1m, 0)
          + SUM(rn.cache_write_5m_tokens) * COALESCE(pmuc.cache_write_5m_usd_per_1m, pmuc.input_usd_per_1m, 0)
          + SUM(rn.cache_write_1h_tokens) * COALESCE(pmuc.cache_write_1h_usd_per_1m, pmuc.input_usd_per_1m, 0)
          + SUM(rn.cache_write_12h_tokens) * COALESCE(pmuc.cache_write_12h_usd_per_1m, pmuc.input_usd_per_1m, 0)
        ) / 1000000.0
        + SUM(rn.billed_image_count) * COALESCE(pmuc.image_usd_per_unit, 0)
      ),
      6
    )
    ELSE NULL
  END AS exact_gross_margin_usd,
  COUNT(*) FILTER (WHERE rn.is_local_count_tokens)                      AS anomaly_local_count_cnt,
  COUNT(*) FILTER (WHERE rn.is_stream_abnormal)                         AS anomaly_stream_abnormal_cnt,
  COUNT(*) FILTER (WHERE rn.is_retried_request)                         AS anomaly_retried_cnt
FROM relay_with_net_input rn
CROSS JOIN params p
LEFT JOIN provider_model_unit_cost pmuc
  ON pmuc.provider_tag = rn.channel_tag
 AND pmuc.upstream_model_name = rn.effective_upstream_model
GROUP BY
  rn.channel_id,
  rn.channel_name,
  rn.channel_tag,
  rn.channel_cost_multiplier,
  rn.client_model_name,
  rn.effective_upstream_model,
  rn.usage_semantic,
  rn.billing_source,
  p.quota_per_unit,
  p.fx_usd_cny,
  pmuc.provider_tag,
  pmuc.input_usd_per_1m,
  pmuc.output_usd_per_1m,
  pmuc.cache_read_usd_per_1m,
  pmuc.cache_write_5m_usd_per_1m,
  pmuc.cache_write_1h_usd_per_1m,
  pmuc.cache_write_12h_usd_per_1m,
  pmuc.image_usd_per_unit
ORDER BY net_revenue_usd DESC;


-- =============================================================================
-- SECTION 2 (PostgreSQL): Async & Sync Task Reconciliation (Deduplicated by user, channel and public task ID)
--   - Joins `logs` (`Type IN (2, 6)`) + `tasks` + `channels`.
--   - Window log net = consume minus refunds. Select facts and tier from ONE
--     verified event. Missing evidence is not a zero delta. Do not use the
--     unknown/conflict groups or this window's counts for a financial close.
--   - Run against one complete log stream, with a known ingestion watermark.
--     A cross-day lifecycle needs a separate attribution policy. This query
--     flags it and leaves its funds in the window in which they were logged.
--   - For investigation inspect the classified CTE by internal task_pk,
--     task_facts/task_tier and log_facts/log_tier. Never export raw JSON blobs.
-- =============================================================================
WITH params AS (
  SELECT
    EXTRACT(EPOCH FROM (date_trunc('day', now() AT TIME ZONE 'UTC') - INTERVAL '1 day'))::bigint AS start_ts,
    EXTRACT(EPOCH FROM date_trunc('day', now() AT TIME ZONE 'UTC'))::bigint                      AS end_ts,
    500000.0::numeric                                                                           AS quota_per_unit,
    7.3::numeric                                                                                AS fx_usd_cny
),
-- Exact Finance-Close Rate Table CTE Template (TaskPlugin / Video / Image / 3D / Document):
-- Replace the `WHERE FALSE` placeholder below with `SELECT ... FROM supplier_cost_rates`.
provider_model_unit_cost AS (
  SELECT
    NULL::text    AS provider_tag,
    NULL::text    AS upstream_model_name,
    NULL::numeric AS video_usd_per_sec,
    NULL::numeric AS video_usd_per_1m_tokens,
    NULL::numeric AS image_usd_per_unit,
    NULL::numeric AS task_count_usd_per_unit
  WHERE FALSE
),
task_log_rows AS (
  SELECT l.id, l.created_at, l.type, l.user_id, l.channel_id, l.model_name, l.quota,
    CASE WHEN left(btrim(l.other::text), 1) = '{'
             THEN l.other::jsonb ELSE '{}'::jsonb END AS meta
  FROM logs l CROSS JOIN params p
  WHERE l.created_at >= p.start_ts AND l.created_at < p.end_ts AND l.type IN (2, 6)
),
events AS (
  SELECT id, created_at, type, user_id, channel_id, model_name, quota,
    NULLIF(meta #>> '{task_id}', '') AS task_id,
    CASE WHEN NULLIF(meta #>> '{task_id}', '') IS NULL THEN id ELSE 0 END AS orphan_id,
    NULLIF(meta #>> '{upstream_model_name}', '') AS upstream_model,
    NULLIF(meta #>> '{root_info,upstream_task_id}', '') AS upstream_id,
    NULLIF(meta #>> '{billing_source}', '') AS funding,
    CASE WHEN type = 2 AND NOT (meta ?| ARRAY['pre_consumed_quota','actual_quota','reason']) THEN 1 ELSE 0 END AS is_submit,
    CASE WHEN jsonb_typeof(meta #> '{pre_consumed_quota}') = 'number' THEN (meta #>> '{pre_consumed_quota}')::numeric END AS pre_quota,
    CASE WHEN jsonb_typeof(meta #> '{actual_quota}') = 'number' THEN (meta #>> '{actual_quota}')::numeric END AS actual_quota,
    NULLIF(meta #>> '{reason}', '') AS reason,
    CASE WHEN jsonb_typeof(meta #> '{usage_facts}') = 'object' THEN meta #> '{usage_facts}' END AS log_facts,
    meta #>> '{matched_tier}' AS log_tier
  FROM task_log_rows WHERE meta #> '{is_task}' = 'true'::jsonb
),
task_logs_dedup AS (
  SELECT tl.user_id, tl.channel_id, tl.task_id, tl.orphan_id,
    MIN(tl.created_at) AS first_ts, MAX(tl.created_at) AS last_ts,
    MAX(tl.model_name) AS log_model_name, MAX(tl.upstream_model) AS log_upstream_model,
    MAX(tl.upstream_id) AS log_upstream_id, MAX(tl.funding) AS log_source,
    COUNT(*) AS log_rows,
    COUNT(tl.model_name) AS nn_models, COUNT(tl.upstream_model) AS nn_upstream_models,
    COUNT(tl.upstream_id) AS nn_upstream_ids, COUNT(tl.funding) AS nn_sources,
    COUNT(DISTINCT tl.model_name) AS models, COUNT(DISTINCT tl.upstream_model) AS upstream_models,
    COUNT(DISTINCT tl.upstream_id) AS upstream_ids, COUNT(DISTINCT tl.funding) AS sources,
    SUM(CASE WHEN tl.type = 2 THEN tl.quota WHEN tl.type = 6 THEN -tl.quota ELSE 0 END) AS net_quota,
    SUM(CASE WHEN tl.type = 2 THEN 1 ELSE 0 END) AS consume_log_rows,
    SUM(CASE WHEN tl.type = 6 THEN 1 ELSE 0 END) AS refund_log_rows,
    SUM(tl.is_submit) AS submits, MAX(CASE WHEN tl.is_submit = 1 THEN tl.quota END) AS submitted,
    MAX(CASE WHEN tl.is_submit = 1 THEN tl.id END) AS submit_id, MAX(tl.id) AS last_id
  FROM events tl
  GROUP BY tl.user_id, tl.channel_id, tl.task_id, tl.orphan_id
),
task_matches AS (
  SELECT d.*, e.type AS last_type, e.quota AS last_quota, e.pre_quota, e.actual_quota, e.reason,
    e.log_facts, e.log_tier, t.id AS task_pk, t.quota AS task_quota,
    t.submit_time, t.finish_time, t.platform, COALESCE(t.status, 'LOG_ONLY') AS task_status,
    CASE WHEN left(btrim(t.properties::text), 1) = '{'
             THEN t.properties::jsonb ELSE '{}'::jsonb END AS props,
    CASE WHEN left(btrim(t.private_data::text), 1) = '{'
             THEN t.private_data::jsonb ELSE '{}'::jsonb END AS snapshot
  FROM task_logs_dedup d JOIN events e ON e.id = d.last_id
  LEFT JOIN tasks t ON t.task_id = d.task_id AND t.user_id = d.user_id AND t.channel_id = d.channel_id
    AND NOT EXISTS (SELECT 1 FROM tasks other_task WHERE other_task.task_id = t.task_id AND other_task.id <> t.id)
),
evidence AS (
  SELECT m.*,
    NULLIF(props #>> '{origin_model_name}', '') AS origin_model,
    NULLIF(props #>> '{upstream_model_name}', '') AS upstream_model,
    NULLIF(snapshot #>> '{upstream_task_id}', '') AS upstream_id,
    NULLIF(snapshot #>> '{billing_source}', '') AS task_source,
    CASE WHEN jsonb_typeof(snapshot #> '{billing_context,tiered_snapshot,usage_facts}') = 'object' THEN snapshot #> '{billing_context,tiered_snapshot,usage_facts}' END AS task_facts,
    snapshot #>> '{billing_context,tiered_snapshot,estimated_tier}' AS task_tier,
    snapshot #>> '{final_billing,state}' AS final_state,
    CASE WHEN jsonb_typeof(snapshot #> '{final_billing,pre_consumed_quota}') = 'number' THEN (snapshot #>> '{final_billing,pre_consumed_quota}')::numeric END AS final_pre,
    CASE WHEN jsonb_typeof(snapshot #> '{final_billing,target_quota}') = 'number' THEN (snapshot #>> '{final_billing,target_quota}')::numeric END AS final_target,
    CASE WHEN jsonb_typeof(snapshot #> '{final_billing,updated_at}') = 'number' THEN (snapshot #>> '{final_billing,updated_at}')::numeric END AS final_ts,
    snapshot #>> '{submit_billing,state}' AS submit_state,
    CASE WHEN jsonb_typeof(snapshot #> '{submit_billing,updated_at}') = 'number' THEN (snapshot #>> '{submit_billing,updated_at}')::numeric END AS submit_ts,
    CASE WHEN jsonb_typeof(snapshot #> '{submit_billing,accounting_errors}') = 'array'
      THEN jsonb_array_length(snapshot #> '{submit_billing,accounting_errors}') ELSE 0 END AS submit_errors,
    CASE WHEN jsonb_typeof(snapshot #> '{submit_billing,confirmed_quota}') = 'number' THEN (snapshot #>> '{submit_billing,confirmed_quota}')::numeric END AS confirmed
  FROM task_matches m
),
classified AS (
  SELECT v.*,
    CASE WHEN sources > 1 OR (sources = 1 AND log_rows > nn_sources) OR log_source IS DISTINCT FROM task_source THEN 'conflict'
         ELSE COALESCE(task_source, log_source, 'unknown') END AS billing_source,
    CASE
      WHEN task_pk IS NULL OR models <> 1 OR log_rows > nn_models
        OR upstream_ids > 1 OR (upstream_ids = 1 AND log_rows > nn_upstream_ids)
        OR upstream_models > 1 OR (upstream_models = 1 AND log_rows > nn_upstream_models)
        OR origin_model IS DISTINCT FROM log_model_name
        OR upstream_model IS DISTINCT FROM log_upstream_model
        OR upstream_id IS DISTINCT FROM log_upstream_id
        THEN 'identity_unknown'
      WHEN submit_time < p.start_ts OR finish_time >= p.end_ts OR submit_ts >= p.end_ts OR final_ts >= p.end_ts THEN 'outside_window'
      -- An unconfirmed queued submission can have a terminal failure.
      WHEN final_state IN ('funding_error', 'unconfirmed_submit_error') THEN final_state
      WHEN final_state LIKE '%!_error' ESCAPE '!' THEN 'accounting_error'
      WHEN submit_state = 'pending' THEN 'submit_pending'
      WHEN submit_state = 'queued' THEN 'submit_queued'
      WHEN submit_state = 'funding_error' THEN 'submit_funding_error'
      WHEN submit_state = 'token_error' THEN 'submit_token_error'
      WHEN submit_errors > 0 THEN 'accounting_error'
      WHEN final_state = 'pending' THEN 'final_pending'
      WHEN final_state = 'queued' THEN 'final_queued'
      WHEN final_state = 'retained' THEN final_state
      WHEN submit_time IS NULL OR first_ts < submit_time - 60 OR submits <> 1 OR submitted IS NULL OR submitted < 0
        OR (submit_state IS NOT NULL AND (submit_state <> 'settled' OR confirmed IS NULL OR confirmed <> submitted))
        THEN 'missing_evidence'
      WHEN final_state IS NOT NULL AND (final_state <> 'settled' OR final_ts IS NULL OR final_ts < submit_time
        OR final_pre IS NULL OR final_pre <> submitted OR final_target IS NULL OR final_target <> net_quota
        OR task_quota <> net_quota) THEN 'write_conflict'
      WHEN task_status = 'FAILURE' AND task_quota = 0 AND net_quota = 0 AND last_type = 6
        AND reason IS NOT NULL AND submit_id < last_id AND pre_quota IS NULL AND actual_quota IS NULL AND last_quota = submitted
        AND consume_log_rows = 1 AND refund_log_rows = 1 THEN 'failed_refunded'
      WHEN task_status <> 'SUCCESS' OR finish_time IS NULL OR finish_time < submit_time THEN 'unresolved'
      WHEN consume_log_rows = 1 AND refund_log_rows = 0 THEN
        CASE WHEN final_state = 'settled' AND task_quota = submitted AND task_facts IS NOT NULL AND NOT (task_facts = '{}'::jsonb)
               AND task_tier IS NOT NULL THEN 'zero_delta'
             ELSE 'unverified_submit' END
      WHEN consume_log_rows + refund_log_rows = 2 AND submit_id < last_id AND reason IS NULL
        AND last_quota > 0 AND pre_quota = submitted AND actual_quota = net_quota AND net_quota >= 0
        AND log_facts IS NOT NULL AND NOT (log_facts = '{}'::jsonb) AND log_tier IS NOT NULL THEN
        CASE WHEN task_quota = net_quota AND task_facts = log_facts AND task_tier = log_tier
               THEN CASE WHEN last_type = 6 THEN 'reduction' ELSE 'supplement' END
             WHEN final_state IS NULL THEN 'historical_conflict'
             ELSE 'write_conflict' END
      ELSE 'missing_evidence'
    END AS facts_source
  FROM evidence v CROSS JOIN params p
),
task_resolved AS (
  SELECT v.channel_id, c.name AS channel_name, COALESCE(c.tag, '') AS channel_tag,
    COALESCE(NULLIF(CASE WHEN left(btrim(c.setting), 1) = '{'
                        THEN (c.setting::jsonb)->>'cost_multiplier' END, '')::numeric, 1.0) AS channel_cost_multiplier,
    v.platform, v.task_status, COALESCE(v.origin_model, v.log_model_name) AS client_model_name,
    COALESCE(v.upstream_model, v.log_upstream_model, v.origin_model, v.log_model_name) AS effective_upstream_model,
    v.billing_source, v.net_quota, v.consume_log_rows, v.refund_log_rows, v.facts_source,
    CASE WHEN v.facts_source NOT IN ('outside_window', 'identity_unknown')
              AND v.submit_state IN ('settled', 'queued', 'pending', 'funding_error', 'token_error')
         THEN v.submit_state END AS submit_state,
    CASE WHEN v.facts_source = 'zero_delta' THEN v.task_tier
         WHEN v.facts_source IN ('supplement','reduction','historical_conflict') THEN v.log_tier END AS matched_tier,
    CASE WHEN v.facts_source = 'zero_delta' THEN v.task_facts
         WHEN v.facts_source IN ('supplement','reduction','historical_conflict') THEN v.log_facts
         WHEN v.facts_source = 'failed_refunded' THEN '{}'::jsonb END AS terminal_usage_facts
  FROM classified v LEFT JOIN channels c ON c.id = v.channel_id
)
SELECT
  tr.channel_id,
  tr.channel_name,
  tr.channel_tag,
  tr.channel_cost_multiplier,
  tr.platform,
  tr.client_model_name,
  tr.effective_upstream_model,
  tr.facts_source, tr.submit_state, tr.matched_tier,
  tr.billing_source,
  COUNT(*) FILTER (WHERE tr.consume_log_rows > 0)                               AS total_tasks,
  COUNT(*) FILTER (WHERE tr.consume_log_rows > 0 AND tr.task_status = 'SUCCESS') AS succeeded_tasks,
  COUNT(*) FILTER (WHERE tr.consume_log_rows > 0 AND tr.task_status = 'FAILURE') AS failed_tasks,
  -- Billable task usage facts (gate on consume_log_rows > 0 so cross-midnight Day-2 refund-only Type=6 rows
  -- adjust net_revenue without double-counting task volume or supplier cost)
  SUM(CASE WHEN tr.terminal_usage_facts IS NULL THEN NULL
           WHEN tr.consume_log_rows > 0 AND (tr.task_status <> 'FAILURE' OR tr.net_quota > 0)
           THEN COALESCE(NULLIF(tr.terminal_usage_facts->>'seconds', '')::numeric, 0) ELSE 0 END)       AS total_video_seconds,
  SUM(CASE WHEN tr.terminal_usage_facts IS NULL THEN NULL
           WHEN tr.consume_log_rows > 0 AND (tr.task_status <> 'FAILURE' OR tr.net_quota > 0)
           THEN COALESCE(NULLIF(tr.terminal_usage_facts->>'tokens', '')::numeric, 0) ELSE 0 END)        AS total_seedance_tokens,
  SUM(CASE WHEN tr.consume_log_rows > 0 AND (tr.task_status <> 'FAILURE' OR tr.net_quota > 0)
                AND jsonb_typeof(tr.terminal_usage_facts->'input_tokens') = 'number'
                AND tr.terminal_usage_facts->'input_tokens' >= '0'::jsonb
           THEN (tr.terminal_usage_facts->>'input_tokens')::numeric END) AS total_input_tokens,
  SUM(CASE WHEN tr.consume_log_rows > 0 AND (tr.task_status <> 'FAILURE' OR tr.net_quota > 0)
                AND jsonb_typeof(tr.terminal_usage_facts->'output_tokens') = 'number'
                AND tr.terminal_usage_facts->'output_tokens' >= '0'::jsonb
           THEN (tr.terminal_usage_facts->>'output_tokens')::numeric END) AS total_output_tokens,
  SUM(CASE WHEN tr.consume_log_rows > 0 AND (tr.task_status <> 'FAILURE' OR tr.net_quota > 0)
                AND jsonb_typeof(tr.terminal_usage_facts->'video_tokens') = 'number'
                AND tr.terminal_usage_facts->'video_tokens' >= '0'::jsonb
           THEN (tr.terminal_usage_facts->>'video_tokens')::numeric END) AS total_video_tokens,
  SUM(CASE WHEN tr.terminal_usage_facts IS NULL THEN NULL
           WHEN tr.consume_log_rows > 0 AND (tr.task_status <> 'FAILURE' OR tr.net_quota > 0)
           THEN COALESCE(NULLIF(tr.terminal_usage_facts->>'image_count', '')::numeric, 0)
              + COALESCE(NULLIF(tr.terminal_usage_facts->>'images_up_to_1_5k', '')::numeric, 0)
              + COALESCE(NULLIF(tr.terminal_usage_facts->>'images_above_1_5k', '')::numeric, 0)
           ELSE 0 END)                                                                                  AS total_task_images,
  SUM(CASE WHEN tr.terminal_usage_facts IS NULL THEN NULL
           WHEN tr.consume_log_rows > 0 AND (tr.task_status <> 'FAILURE' OR tr.net_quota > 0)
           THEN COALESCE(NULLIF(tr.terminal_usage_facts->>'count', '')::numeric, 0) ELSE 0 END)         AS total_task_count_units,
  SUM(tr.net_quota)                                                             AS net_revenue_quota,
  ROUND(SUM(tr.net_quota) / p.quota_per_unit, 6)                                AS net_revenue_usd,
  ROUND((SUM(tr.net_quota) / p.quota_per_unit) * p.fx_usd_cny, 4)               AS net_revenue_cny,
  -- APPROXIMATE channel-tier proxy ONLY (sensitive to group_ratio discounts and intra-channel
  -- multi-model K spread, e.g. dlp-shanhai-seedance 34%-72% K; DO NOT use for formal finance close).
  ROUND((SUM(tr.net_quota) / p.quota_per_unit) * tr.channel_cost_multiplier, 6) AS est_cost_usd_by_k,
  ROUND((SUM(tr.net_quota) / p.quota_per_unit) * (1.0 - tr.channel_cost_multiplier), 6) AS est_gross_margin_usd_by_k,
  -- Exact finance-close supplier cost & margin (non-NULL once `provider_model_unit_cost` is populated)
  CASE
    WHEN pmuc.provider_tag IS NOT NULL AND tr.facts_source IN ('zero_delta','supplement','reduction')
      AND COUNT(*) FILTER (WHERE tr.terminal_usage_facts ?| ARRAY['input_tokens','output_tokens','video_tokens']) = 0 THEN ROUND(
      SUM(CASE WHEN tr.terminal_usage_facts IS NULL THEN NULL
           WHEN tr.consume_log_rows > 0 AND (tr.task_status <> 'FAILURE' OR tr.net_quota > 0)
               THEN COALESCE(NULLIF(tr.terminal_usage_facts->>'seconds', '')::numeric, 0) ELSE 0 END) * COALESCE(pmuc.video_usd_per_sec, 0)
      + SUM(CASE WHEN tr.terminal_usage_facts IS NULL THEN NULL
           WHEN tr.consume_log_rows > 0 AND (tr.task_status <> 'FAILURE' OR tr.net_quota > 0)
                 THEN COALESCE(NULLIF(tr.terminal_usage_facts->>'tokens', '')::numeric, 0) ELSE 0 END) * COALESCE(pmuc.video_usd_per_1m_tokens, 0) / 1000000.0
      + SUM(CASE WHEN tr.terminal_usage_facts IS NULL THEN NULL
           WHEN tr.consume_log_rows > 0 AND (tr.task_status <> 'FAILURE' OR tr.net_quota > 0)
                 THEN COALESCE(NULLIF(tr.terminal_usage_facts->>'image_count', '')::numeric, 0)
                    + COALESCE(NULLIF(tr.terminal_usage_facts->>'images_up_to_1_5k', '')::numeric, 0)
                    + COALESCE(NULLIF(tr.terminal_usage_facts->>'images_above_1_5k', '')::numeric, 0)
                 ELSE 0 END) * COALESCE(pmuc.image_usd_per_unit, 0)
      + SUM(CASE WHEN tr.terminal_usage_facts IS NULL THEN NULL
           WHEN tr.consume_log_rows > 0 AND (tr.task_status <> 'FAILURE' OR tr.net_quota > 0)
                 THEN COALESCE(NULLIF(tr.terminal_usage_facts->>'count', '')::numeric, 0) ELSE 0 END) * COALESCE(pmuc.task_count_usd_per_unit, 0),
      6
    )
    ELSE NULL
  END AS exact_cost_usd,
  CASE
    WHEN pmuc.provider_tag IS NOT NULL AND tr.facts_source IN ('zero_delta','supplement','reduction')
      AND COUNT(*) FILTER (WHERE tr.terminal_usage_facts ?| ARRAY['input_tokens','output_tokens','video_tokens']) = 0 THEN ROUND(
      (SUM(tr.net_quota) / p.quota_per_unit) - (
        SUM(CASE WHEN tr.terminal_usage_facts IS NULL THEN NULL
           WHEN tr.consume_log_rows > 0 AND (tr.task_status <> 'FAILURE' OR tr.net_quota > 0)
                 THEN COALESCE(NULLIF(tr.terminal_usage_facts->>'seconds', '')::numeric, 0) ELSE 0 END) * COALESCE(pmuc.video_usd_per_sec, 0)
        + SUM(CASE WHEN tr.terminal_usage_facts IS NULL THEN NULL
           WHEN tr.consume_log_rows > 0 AND (tr.task_status <> 'FAILURE' OR tr.net_quota > 0)
                   THEN COALESCE(NULLIF(tr.terminal_usage_facts->>'tokens', '')::numeric, 0) ELSE 0 END) * COALESCE(pmuc.video_usd_per_1m_tokens, 0) / 1000000.0
        + SUM(CASE WHEN tr.terminal_usage_facts IS NULL THEN NULL
           WHEN tr.consume_log_rows > 0 AND (tr.task_status <> 'FAILURE' OR tr.net_quota > 0)
                   THEN COALESCE(NULLIF(tr.terminal_usage_facts->>'image_count', '')::numeric, 0)
                      + COALESCE(NULLIF(tr.terminal_usage_facts->>'images_up_to_1_5k', '')::numeric, 0)
                      + COALESCE(NULLIF(tr.terminal_usage_facts->>'images_above_1_5k', '')::numeric, 0)
                   ELSE 0 END) * COALESCE(pmuc.image_usd_per_unit, 0)
        + SUM(CASE WHEN tr.terminal_usage_facts IS NULL THEN NULL
           WHEN tr.consume_log_rows > 0 AND (tr.task_status <> 'FAILURE' OR tr.net_quota > 0)
                   THEN COALESCE(NULLIF(tr.terminal_usage_facts->>'count', '')::numeric, 0) ELSE 0 END) * COALESCE(pmuc.task_count_usd_per_unit, 0)
      ),
      6
    )
    ELSE NULL
  END AS exact_gross_margin_usd
FROM task_resolved tr
CROSS JOIN params p
LEFT JOIN provider_model_unit_cost pmuc
  ON pmuc.provider_tag = tr.channel_tag
 AND pmuc.upstream_model_name = tr.effective_upstream_model
GROUP BY
  tr.channel_id,
  tr.channel_name,
  tr.channel_tag,
  tr.channel_cost_multiplier,
  tr.platform,
  tr.client_model_name,
  tr.effective_upstream_model,
  tr.facts_source, tr.submit_state, tr.matched_tier,
  tr.billing_source,
  p.quota_per_unit,
  p.fx_usd_cny,
  pmuc.provider_tag,
  pmuc.video_usd_per_sec,
  pmuc.video_usd_per_1m_tokens,
  pmuc.image_usd_per_unit,
  pmuc.task_count_usd_per_unit
ORDER BY net_revenue_usd DESC;


-- =============================================================================
-- SECTION 3 (PostgreSQL): Anomaly & Variance Buckets
--   Separately isolates every known reconciliation blind spot for daily ops review:
--   1. `local_count_tokens`          — upstream missing usage / disconnect fallback estimate
--   2. `stream_status_abnormal`      — SSE aborted / error / truncated before final usage
--   3. `retry_multi_hop_use_channel` — multi-channel retry (prior failed hops may have upstream cost)
--   4. `error_log_type5`             — Type=5 failed requests (track upstream leak exposure)
--   5. `quota_saturation_clamped`    — billing safety clamp audit events
--   6. `task_facts_drift` — terminal `tasks.private_data` usage_facts != log usage_facts
--   6b. `task_missing_logs`        — expression task without a matching visible event
--   7. `failed_task_unrefunded`      — failed task with positive net quota
-- =============================================================================
WITH params AS (
  SELECT
    EXTRACT(EPOCH FROM (date_trunc('day', now() AT TIME ZONE 'UTC') - INTERVAL '1 day'))::bigint AS start_ts,
    EXTRACT(EPOCH FROM date_trunc('day', now() AT TIME ZONE 'UTC'))::bigint                      AS end_ts,
    floor(EXTRACT(EPOCH FROM now()))::bigint AS as_of,
    500000.0::numeric                                                                           AS quota_per_unit
),
parsed_logs AS (
  SELECT
    l.id, l.user_id,
    l.type,
    l.channel_id,
    l.model_name,
    l.quota,
    l.prompt_tokens,
    l.completion_tokens,
    CASE
      WHEN l.other IS NOT NULL AND left(btrim(l.other), 1) = '{'
      THEN l.other::jsonb
      ELSE '{}'::jsonb
    END AS other_json
  FROM logs l
  CROSS JOIN params p
  WHERE l.created_at >= p.start_ts
    AND l.created_at <  p.end_ts
    AND l.type IN (2, 5, 6)
),
bucket_rows AS (
  -- Bucket 1: local_count_tokens fallback estimation
  SELECT
    'local_count_tokens' AS variance_bucket,
    pl.channel_id,
    COALESCE(NULLIF(pl.other_json->>'upstream_model_name', ''), pl.model_name) AS effective_upstream_model,
    pl.quota AS affected_quota
  FROM parsed_logs pl
  WHERE pl.type = 2
    AND COALESCE(pl.other_json #>> '{admin_info,local_count_tokens}', 'false') = 'true'

  UNION ALL

  -- Bucket 2: abnormal stream_status (SSE incomplete / error)
  -- Normal end_reason values from relay/common/stream_status.go IsNormalEnd(): '', 'done', 'eof', 'handler_stop'
  SELECT
    'stream_status_abnormal' AS variance_bucket,
    pl.channel_id,
    COALESCE(NULLIF(pl.other_json->>'upstream_model_name', ''), pl.model_name) AS effective_upstream_model,
    pl.quota AS affected_quota
  FROM parsed_logs pl
  WHERE pl.type = 2
    AND jsonb_typeof(pl.other_json->'stream_status') = 'object'
    AND (
      COALESCE(pl.other_json #>> '{stream_status,status}', 'ok') <> 'ok'
      OR COALESCE(pl.other_json #>> '{stream_status,end_reason}', '') NOT IN ('', 'done', 'eof', 'handler_stop')
    )

  UNION ALL

  -- Bucket 3: multi-hop retry (`admin_info.use_channel` length > 1)
  SELECT
    'retry_multi_hop_use_channel' AS variance_bucket,
    pl.channel_id,
    COALESCE(NULLIF(pl.other_json->>'upstream_model_name', ''), pl.model_name) AS effective_upstream_model,
    pl.quota AS affected_quota
  FROM parsed_logs pl
  WHERE pl.type = 2
    AND CASE
          WHEN jsonb_typeof(pl.other_json #> '{admin_info,use_channel}') = 'array'
          THEN jsonb_array_length(pl.other_json #> '{admin_info,use_channel}')
          ELSE 0
        END > 1

  UNION ALL

  -- Bucket 4: Type=5 error logs (potential unbilled upstream retry/timeout exposure)
  SELECT
    'error_log_type5' AS variance_bucket,
    pl.channel_id,
    COALESCE(NULLIF(pl.other_json->>'upstream_model_name', ''), pl.model_name) AS effective_upstream_model,
    0 AS affected_quota
  FROM parsed_logs pl
  WHERE pl.type = 5

  UNION ALL

  -- Bucket 5: quota saturation audit events
  SELECT
    'quota_saturation_clamped' AS variance_bucket,
    pl.channel_id,
    COALESCE(NULLIF(pl.other_json->>'upstream_model_name', ''), pl.model_name) AS effective_upstream_model,
    pl.quota AS affected_quota
  FROM parsed_logs pl
  WHERE pl.type = 2
    AND (pl.other_json #> '{admin_info,quota_saturation}') IS NOT NULL
    AND jsonb_typeof(pl.other_json #> '{admin_info,quota_saturation}') <> 'null'

  UNION ALL

  -- Bucket 6: task terminal usage_facts drifted from full-lifecycle latest log usage_facts.
  -- Deduplicated per task_id from the reporting window and joined against ALL Type IN (2, 6)
  -- logs without clipping at `p.end_ts` (matching Bucket 7), preventing cross-UTC-midnight
  -- false positives when a task submits at 23:59 UTC Day 1 and settles at 00:02 UTC Day 2.
  SELECT
    'task_facts_drift' AS variance_bucket,
    t.channel_id,
    COALESCE(
      NULLIF(
        CASE WHEN t.properties IS NOT NULL AND left(btrim(t.properties::text), 1) = '{'
             THEN (t.properties::jsonb)->>'upstream_model_name'
             ELSE NULL
        END,
        ''
      ),
      NULLIF(
        CASE WHEN t.properties IS NOT NULL AND left(btrim(t.properties::text), 1) = '{'
             THEN (t.properties::jsonb)->>'origin_model_name'
             ELSE NULL
        END,
        ''
      ),
      td.log_model_name
    ) AS effective_upstream_model,
    COALESCE(lifecycle.net_quota, td.net_quota) AS affected_quota
  FROM (
    SELECT
      pl.user_id, pl.channel_id,
      pl.other_json->>'task_id' AS task_id,
      MAX(pl.model_name) AS log_model_name,
      SUM(CASE WHEN pl.type = 2 THEN pl.quota WHEN pl.type = 6 THEN -pl.quota ELSE 0 END) AS net_quota
    FROM parsed_logs pl
    WHERE pl.type IN (2, 6)
      AND COALESCE(pl.other_json->>'is_task', 'false') = 'true'
      AND NULLIF(pl.other_json->>'task_id', '') IS NOT NULL
    GROUP BY pl.other_json->>'task_id', pl.user_id, pl.channel_id
  ) td
  JOIN tasks t ON t.task_id = td.task_id AND t.user_id = td.user_id AND t.channel_id = td.channel_id
    AND NOT EXISTS (SELECT 1 FROM tasks other_task WHERE other_task.task_id = t.task_id AND other_task.id <> t.id)
  CROSS JOIN params p
  LEFT JOIN LATERAL (
    SELECT
      SUM(CASE WHEN l_all.type = 2 THEN l_all.quota WHEN l_all.type = 6 THEN -l_all.quota ELSE 0 END) AS net_quota,
      (ARRAY_AGG(
         CASE WHEN l_all.other IS NOT NULL AND left(btrim(l_all.other), 1) = '{'
              THEN l_all.other::jsonb->'usage_facts'
         END
         ORDER BY l_all.id DESC
       ) FILTER (
         WHERE CASE WHEN l_all.other IS NOT NULL AND left(btrim(l_all.other), 1) = '{'
                    THEN jsonb_typeof(l_all.other::jsonb->'usage_facts') = 'object'
                    ELSE FALSE
               END
       ))[1] AS latest_log_usage_facts
    FROM logs l_all
    WHERE l_all.user_id = td.user_id AND l_all.channel_id = td.channel_id
      AND l_all.type IN (2, 6)
      AND l_all.created_at >= COALESCE(NULLIF(t.submit_time, 0), NULLIF(t.created_at, 0), p.start_ts) - 60
      AND l_all.created_at < p.as_of
      AND COALESCE(
        CASE WHEN l_all.other IS NOT NULL AND left(btrim(l_all.other), 1) = '{'
             THEN (l_all.other::jsonb)->>'is_task'
        END,
        'false'
      ) = 'true'
      AND (
        CASE WHEN l_all.other IS NOT NULL AND left(btrim(l_all.other), 1) = '{'
             THEN (l_all.other::jsonb)->>'task_id'
        END
      ) = td.task_id
  ) lifecycle ON TRUE
  WHERE t.status = 'SUCCESS'
    AND (
      CASE WHEN t.private_data IS NOT NULL AND left(btrim(t.private_data::text), 1) = '{'
           THEN CASE WHEN jsonb_typeof(t.private_data::jsonb #> '{billing_context,tiered_snapshot,usage_facts}') = 'object'
                THEN t.private_data::jsonb #> '{billing_context,tiered_snapshot,usage_facts}' END
           ELSE NULL
      END
    ) IS NOT NULL
    AND (
      CASE WHEN t.private_data IS NOT NULL AND left(btrim(t.private_data::text), 1) = '{'
           THEN CASE WHEN jsonb_typeof(t.private_data::jsonb #> '{billing_context,tiered_snapshot,usage_facts}') = 'object'
                THEN t.private_data::jsonb #> '{billing_context,tiered_snapshot,usage_facts}' END
           ELSE NULL
      END
    ) IS DISTINCT FROM lifecycle.latest_log_usage_facts

  UNION ALL

  -- Bucket 6b: a task without visible events is a gap, not proof of a
  -- missed charge. There is no log amount to sum or retry.
  SELECT 'task_missing_logs' AS variance_bucket, t.channel_id,
    COALESCE(
      NULLIF(
        CASE WHEN t.properties IS NOT NULL AND left(btrim(t.properties::text), 1) = '{'
             THEN (t.properties::jsonb)->>'upstream_model_name'
             ELSE NULL
        END,
        ''
      ),
      NULLIF(
        CASE WHEN t.properties IS NOT NULL AND left(btrim(t.properties::text), 1) = '{'
             THEN (t.properties::jsonb)->>'origin_model_name'
             ELSE NULL
        END,
        ''
      ),
      ''
    ) AS effective_upstream_model,
    NULL AS affected_quota
  FROM tasks t CROSS JOIN params p
  WHERE t.submit_time >= p.start_ts AND t.submit_time < p.end_ts
    AND t.status IN ('SUCCESS', 'FAILURE')
    AND CASE WHEN left(btrim(t.private_data::text), 1) = '{'
             THEN jsonb_typeof(t.private_data::jsonb #> '{billing_context,tiered_snapshot}') = 'object' END
    AND NOT EXISTS (
      SELECT 1 FROM parsed_logs pl
      WHERE pl.type IN (2, 6) AND pl.user_id = t.user_id AND pl.channel_id = t.channel_id
        AND pl.other_json->>'is_task' = 'true' AND NULLIF(pl.other_json->>'task_id', '') = t.task_id
    )

  UNION ALL

  -- Bucket 7: failed task whose FULL-LIFECYCLE net_quota across Type=2/6 is still > 0.
  -- Joins ALL Type IN (2, 6) logs for each failed task_id WITHOUT clipping to the submit-day
  -- `[start_ts, end_ts)` upper bound, preventing cross-UTC-midnight false positives (e.g. task
  -- submitted at 23:59 UTC Day 1 and refunded at 00:02 UTC Day 2).
  SELECT
    'failed_task_unrefunded' AS variance_bucket,
    t.channel_id,
    COALESCE(
      NULLIF(
        CASE WHEN t.properties IS NOT NULL AND left(btrim(t.properties::text), 1) = '{'
             THEN (t.properties::jsonb)->>'upstream_model_name'
             ELSE NULL
        END,
        ''
      ),
      NULLIF(
        CASE WHEN t.properties IS NOT NULL AND left(btrim(t.properties::text), 1) = '{'
             THEN (t.properties::jsonb)->>'origin_model_name'
             ELSE NULL
        END,
        ''
      ),
      ''
    ) AS effective_upstream_model,
    lifecycle.net_quota AS affected_quota
  FROM (
    SELECT DISTINCT pl.user_id, pl.channel_id, pl.other_json->>'task_id' AS task_id
    FROM parsed_logs pl
    WHERE pl.type = 2
      AND COALESCE(pl.other_json->>'is_task', 'false') = 'true'
      AND NULLIF(pl.other_json->>'task_id', '') IS NOT NULL
  ) window_tasks
  JOIN tasks t ON t.task_id = window_tasks.task_id
    AND t.user_id = window_tasks.user_id AND t.channel_id = window_tasks.channel_id
    AND NOT EXISTS (SELECT 1 FROM tasks other_task WHERE other_task.task_id = t.task_id AND other_task.id <> t.id)
  CROSS JOIN params p
  JOIN LATERAL (
    SELECT
      SUM(CASE WHEN l_all.type = 2 THEN l_all.quota WHEN l_all.type = 6 THEN -l_all.quota ELSE 0 END) AS net_quota
    FROM logs l_all
    WHERE l_all.user_id = t.user_id AND l_all.channel_id = t.channel_id
      AND l_all.type IN (2, 6)
      AND l_all.created_at >= COALESCE(NULLIF(t.submit_time, 0), NULLIF(t.created_at, 0), p.start_ts) - 60
      AND l_all.created_at < p.as_of
      AND COALESCE(
        CASE WHEN l_all.other IS NOT NULL AND left(btrim(l_all.other), 1) = '{'
             THEN (l_all.other::jsonb)->>'is_task'
        END,
        'false'
      ) = 'true'
      AND (
        CASE WHEN l_all.other IS NOT NULL AND left(btrim(l_all.other), 1) = '{'
             THEN (l_all.other::jsonb)->>'task_id'
        END
      ) = window_tasks.task_id
  ) lifecycle ON TRUE
  WHERE t.status = 'FAILURE'
    AND COALESCE(lifecycle.net_quota, 0) > 0
)
SELECT
  b.variance_bucket,
  b.channel_id,
  c.name AS channel_name,
  b.effective_upstream_model,
  COUNT(*) AS event_count,
  SUM(b.affected_quota) AS affected_quota,
  ROUND(SUM(b.affected_quota) / p.quota_per_unit, 6) AS affected_usd
FROM bucket_rows b
CROSS JOIN params p
LEFT JOIN channels c ON c.id = b.channel_id
GROUP BY b.variance_bucket, b.channel_id, c.name, b.effective_upstream_model, p.quota_per_unit
ORDER BY b.variance_bucket, event_count DESC;


-- =============================================================================
-- SECTION 4 (MySQL >= 8.0 Compatible Counterpart — Reference Implementation)
--   Differences vs PostgreSQL:
--     1. Guard JSON strings with `JSON_VALID(l.other)` instead of `::jsonb`.
--     2. Replace `other_json->>'k'` with `JSON_UNQUOTE(JSON_EXTRACT(l.other, '$.k'))`.
--     3. Replace `other_json #>> '{a,b}'` with `JSON_UNQUOTE(JSON_EXTRACT(l.other, '$.a.b'))`.
--     4. Replace `jsonb_array_length(...)` with `JSON_LENGTH(...)`.
--     5. Replace `COUNT(*) FILTER (WHERE ...)` with `SUM(CASE WHEN ... THEN 1 ELSE 0 END)`.
--     6. Quote reserved column names if needed (`logs`.`group`, `channels`.`group`).
-- =============================================================================
/*
-- MySQL 8.0+ Relay Reconciliation
WITH params AS (
  SELECT
    TIMESTAMPDIFF(SECOND, '1970-01-01 00:00:00', DATE_SUB(UTC_DATE(), INTERVAL 1 DAY)) AS start_ts,
    TIMESTAMPDIFF(SECOND, '1970-01-01 00:00:00', UTC_DATE())                           AS end_ts,
    500000.0                                                                           AS quota_per_unit,
    7.3                                                                                AS fx_usd_cny
),
relay_norm AS (
  SELECT
    l.id,
    l.type,
    l.channel_id,
    c.name AS channel_name,
    COALESCE(c.tag, '') AS channel_tag,
    COALESCE(
      CAST(
        NULLIF(
          IF(JSON_VALID(c.setting), IF(JSON_TYPE(JSON_EXTRACT(c.setting, '$.cost_multiplier')) <> 'NULL', JSON_UNQUOTE(JSON_EXTRACT(c.setting, '$.cost_multiplier')), NULL), NULL),
          ''
        ) AS DECIMAL(10,4)
      ),
      1.0000
    ) AS channel_cost_multiplier,
    l.model_name AS client_model_name,
    COALESCE(
      NULLIF(
        IF(JSON_VALID(l.other), IF(JSON_TYPE(JSON_EXTRACT(l.other, '$.upstream_model_name')) <> 'NULL', JSON_UNQUOTE(JSON_EXTRACT(l.other, '$.upstream_model_name')), NULL), NULL),
        ''
      ),
      l.model_name
    ) AS effective_upstream_model,
    CASE
      WHEN IF(JSON_VALID(l.other), IF(JSON_TYPE(JSON_EXTRACT(l.other, '$.usage_semantic')) <> 'NULL', JSON_UNQUOTE(JSON_EXTRACT(l.other, '$.usage_semantic')), ''), '') = 'anthropic'
        OR IF(JSON_VALID(l.other), IF(JSON_TYPE(JSON_EXTRACT(l.other, '$.claude')) <> 'NULL', JSON_UNQUOTE(JSON_EXTRACT(l.other, '$.claude')), 'false'), 'false') = 'true'
      THEN 'anthropic'
      ELSE 'openai_compatible'
    END AS usage_semantic,
    CASE WHEN l.type = 2 THEN l.quota WHEN l.type = 6 THEN -l.quota ELSE 0 END AS net_quota,
    CASE WHEN l.type = 2 THEN l.prompt_tokens ELSE 0 END AS raw_prompt_tokens,
    CASE WHEN l.type = 2 THEN l.completion_tokens ELSE 0 END AS completion_tokens,
    CASE
      WHEN l.type <> 2 OR NOT JSON_VALID(l.other) THEN 0
      WHEN JSON_TYPE(JSON_EXTRACT(l.other, '$.cache_tokens')) <> 'NULL'
        THEN COALESCE(CAST(NULLIF(JSON_UNQUOTE(JSON_EXTRACT(l.other, '$.cache_tokens')), '') AS SIGNED), 0)
      ELSE 0
    END AS cache_read_tokens,
    CASE
      WHEN l.type <> 2 OR NOT JSON_VALID(l.other) THEN 0
      WHEN JSON_TYPE(JSON_EXTRACT(l.other, '$.cache_creation_tokens_5m')) <> 'NULL'
           AND NULLIF(JSON_UNQUOTE(JSON_EXTRACT(l.other, '$.cache_creation_tokens_5m')), '') IS NOT NULL
        THEN CAST(JSON_UNQUOTE(JSON_EXTRACT(l.other, '$.cache_creation_tokens_5m')) AS SIGNED)
      ELSE GREATEST(
        COALESCE(CAST(NULLIF(IF(JSON_TYPE(JSON_EXTRACT(l.other, '$.cache_creation_tokens')) <> 'NULL', JSON_UNQUOTE(JSON_EXTRACT(l.other, '$.cache_creation_tokens')), NULL), '') AS SIGNED), 0)
        - COALESCE(CAST(NULLIF(IF(JSON_TYPE(JSON_EXTRACT(l.other, '$.cache_creation_tokens_1h')) <> 'NULL', JSON_UNQUOTE(JSON_EXTRACT(l.other, '$.cache_creation_tokens_1h')), NULL), '') AS SIGNED), 0)
        - COALESCE(CAST(NULLIF(IF(JSON_TYPE(JSON_EXTRACT(l.other, '$.cache_creation_tokens_12h')) <> 'NULL', JSON_UNQUOTE(JSON_EXTRACT(l.other, '$.cache_creation_tokens_12h')), NULL), '') AS SIGNED), 0),
        0
      )
    END AS cache_write_5m_tokens,
    CASE
      WHEN l.type <> 2 OR NOT JSON_VALID(l.other) THEN 0
      WHEN JSON_TYPE(JSON_EXTRACT(l.other, '$.cache_creation_tokens_1h')) <> 'NULL'
        THEN COALESCE(CAST(NULLIF(JSON_UNQUOTE(JSON_EXTRACT(l.other, '$.cache_creation_tokens_1h')), '') AS SIGNED), 0)
      ELSE 0
    END AS cache_write_1h_tokens,
    CASE
      WHEN l.type <> 2 OR NOT JSON_VALID(l.other) THEN 0
      WHEN JSON_TYPE(JSON_EXTRACT(l.other, '$.cache_creation_tokens_12h')) <> 'NULL'
        THEN COALESCE(CAST(NULLIF(JSON_UNQUOTE(JSON_EXTRACT(l.other, '$.cache_creation_tokens_12h')), '') AS SIGNED), 0)
      ELSE 0
    END AS cache_write_12h_tokens,
    CASE
      WHEN NOT JSON_VALID(l.other) THEN 0
      WHEN JSON_TYPE(JSON_EXTRACT(l.other, '$.admin_info.local_count_tokens')) <> 'NULL'
           AND JSON_UNQUOTE(JSON_EXTRACT(l.other, '$.admin_info.local_count_tokens')) = 'true'
        THEN 1
      ELSE 0
    END AS is_local_count_tokens,
    CASE
      WHEN NOT JSON_VALID(l.other) THEN 0
      WHEN JSON_TYPE(JSON_EXTRACT(l.other, '$.stream_status')) = 'OBJECT'
           AND (
             COALESCE(IF(JSON_TYPE(JSON_EXTRACT(l.other, '$.stream_status.status')) <> 'NULL', JSON_UNQUOTE(JSON_EXTRACT(l.other, '$.stream_status.status')), NULL), 'ok') <> 'ok'
             OR COALESCE(IF(JSON_TYPE(JSON_EXTRACT(l.other, '$.stream_status.end_reason')) <> 'NULL', JSON_UNQUOTE(JSON_EXTRACT(l.other, '$.stream_status.end_reason')), NULL), '') NOT IN ('', 'done', 'eof', 'handler_stop')
           )
        THEN 1
      ELSE 0
    END AS is_stream_abnormal,
    CASE
      WHEN NOT JSON_VALID(l.other) THEN 0
      WHEN JSON_TYPE(JSON_EXTRACT(l.other, '$.admin_info.use_channel')) = 'ARRAY'
           AND JSON_LENGTH(JSON_EXTRACT(l.other, '$.admin_info.use_channel')) > 1
        THEN 1
      ELSE 0
    END AS is_retried_request
  FROM logs l
  CROSS JOIN params p
  LEFT JOIN channels c ON c.id = l.channel_id
  WHERE l.created_at >= p.start_ts
    AND l.created_at <  p.end_ts
    AND l.type IN (2, 6)
    AND COALESCE(
      IF(JSON_VALID(l.other), IF(JSON_TYPE(JSON_EXTRACT(l.other, '$.is_task')) <> 'NULL', JSON_UNQUOTE(JSON_EXTRACT(l.other, '$.is_task')), 'false'), 'false'),
      'false'
    ) <> 'true'
)
SELECT
  rn.channel_id,
  rn.channel_name,
  rn.channel_tag,
  rn.client_model_name,
  rn.effective_upstream_model,
  rn.usage_semantic,
  SUM(CASE WHEN rn.usage_semantic = 'anthropic' THEN rn.raw_prompt_tokens
           ELSE GREATEST(rn.raw_prompt_tokens - rn.cache_read_tokens - rn.cache_write_5m_tokens - rn.cache_write_1h_tokens - rn.cache_write_12h_tokens, 0) END) AS total_net_input_tokens,
  SUM(rn.completion_tokens)       AS total_completion_tokens,
  SUM(rn.cache_read_tokens)       AS total_cache_read_tokens,
  SUM(rn.cache_write_5m_tokens)   AS total_cache_write_5m_tokens,
  SUM(rn.cache_write_1h_tokens)   AS total_cache_write_1h_tokens,
  SUM(rn.cache_write_12h_tokens)  AS total_cache_write_12h_tokens,
  SUM(rn.net_quota)               AS net_revenue_quota,
  ROUND(SUM(rn.net_quota) / p.quota_per_unit, 6) AS net_revenue_usd,
  ROUND((SUM(rn.net_quota) / p.quota_per_unit) * p.fx_usd_cny, 4) AS net_revenue_cny,
  SUM(rn.is_local_count_tokens)   AS anomaly_local_count_cnt,
  SUM(rn.is_stream_abnormal)      AS anomaly_stream_abnormal_cnt,
  SUM(rn.is_retried_request)      AS anomaly_retried_cnt
FROM relay_norm rn
CROSS JOIN params p
GROUP BY rn.channel_id, rn.channel_name, rn.channel_tag, rn.client_model_name, rn.effective_upstream_model, rn.usage_semantic, p.quota_per_unit, p.fx_usd_cny
ORDER BY net_revenue_usd DESC;

-- MySQL 8.0+ Task Deduplicated Reconciliation (same evidence rules as Section 2)
WITH params AS (
  SELECT
    TIMESTAMPDIFF(SECOND, '1970-01-01 00:00:00', DATE_SUB(UTC_DATE(), INTERVAL 1 DAY)) AS start_ts,
    TIMESTAMPDIFF(SECOND, '1970-01-01 00:00:00', UTC_DATE())                           AS end_ts,
    500000.0                                                                           AS quota_per_unit,
    7.3                                                                                AS fx_usd_cny
),
task_log_rows AS (
  SELECT l.id, l.created_at, l.type, l.user_id, l.channel_id, l.model_name, l.quota,
    IF(JSON_VALID(l.other), l.other, '{}') AS meta
  FROM logs l CROSS JOIN params p
  WHERE l.created_at >= p.start_ts AND l.created_at < p.end_ts AND l.type IN (2, 6)
),
events AS (
  SELECT id, created_at, type, user_id, channel_id, model_name, quota,
    NULLIF(NULLIF(JSON_UNQUOTE(JSON_EXTRACT(meta, '$.task_id')), 'null'), '') AS task_id,
    CASE WHEN NULLIF(NULLIF(JSON_UNQUOTE(JSON_EXTRACT(meta, '$.task_id')), 'null'), '') IS NULL THEN id ELSE 0 END AS orphan_id,
    NULLIF(NULLIF(JSON_UNQUOTE(JSON_EXTRACT(meta, '$.upstream_model_name')), 'null'), '') AS upstream_model,
    NULLIF(NULLIF(JSON_UNQUOTE(JSON_EXTRACT(meta, '$.root_info.upstream_task_id')), 'null'), '') AS upstream_id,
    NULLIF(NULLIF(JSON_UNQUOTE(JSON_EXTRACT(meta, '$.billing_source')), 'null'), '') AS funding,
    CASE WHEN type = 2 AND NOT (JSON_CONTAINS_PATH(meta, 'one', '$.pre_consumed_quota', '$.actual_quota', '$.reason')) THEN 1 ELSE 0 END AS is_submit,
    CASE WHEN JSON_TYPE(JSON_EXTRACT(meta, '$.pre_consumed_quota')) = 'INTEGER' THEN CAST(JSON_EXTRACT(meta, '$.pre_consumed_quota') AS DECIMAL(20,0)) END AS pre_quota,
    CASE WHEN JSON_TYPE(JSON_EXTRACT(meta, '$.actual_quota')) = 'INTEGER' THEN CAST(JSON_EXTRACT(meta, '$.actual_quota') AS DECIMAL(20,0)) END AS actual_quota,
    NULLIF(NULLIF(JSON_UNQUOTE(JSON_EXTRACT(meta, '$.reason')), 'null'), '') AS reason,
    CASE WHEN JSON_TYPE(JSON_EXTRACT(meta, '$.usage_facts')) = 'OBJECT' THEN JSON_EXTRACT(meta, '$.usage_facts') END AS log_facts,
    NULLIF(JSON_UNQUOTE(JSON_EXTRACT(meta, '$.matched_tier')), 'null') AS log_tier
  FROM task_log_rows WHERE JSON_TYPE(JSON_EXTRACT(meta, '$.is_task')) = 'BOOLEAN' AND JSON_EXTRACT(meta, '$.is_task') = TRUE
),
task_logs_dedup AS (
  SELECT tl.user_id, tl.channel_id, tl.task_id, tl.orphan_id,
    MIN(tl.created_at) AS first_ts, MAX(tl.created_at) AS last_ts,
    MAX(tl.model_name) AS log_model_name, MAX(tl.upstream_model) AS log_upstream_model,
    MAX(tl.upstream_id) AS log_upstream_id, MAX(tl.funding) AS log_source,
    COUNT(*) AS log_rows,
    COUNT(tl.model_name) AS nn_models, COUNT(tl.upstream_model) AS nn_upstream_models,
    COUNT(tl.upstream_id) AS nn_upstream_ids, COUNT(tl.funding) AS nn_sources,
    COUNT(DISTINCT tl.model_name) AS models, COUNT(DISTINCT tl.upstream_model) AS upstream_models,
    COUNT(DISTINCT tl.upstream_id) AS upstream_ids, COUNT(DISTINCT tl.funding) AS sources,
    SUM(CASE WHEN tl.type = 2 THEN tl.quota WHEN tl.type = 6 THEN -tl.quota ELSE 0 END) AS net_quota,
    SUM(CASE WHEN tl.type = 2 THEN 1 ELSE 0 END) AS consume_log_rows,
    SUM(CASE WHEN tl.type = 6 THEN 1 ELSE 0 END) AS refund_log_rows,
    SUM(tl.is_submit) AS submits, MAX(CASE WHEN tl.is_submit = 1 THEN tl.quota END) AS submitted,
    MAX(CASE WHEN tl.is_submit = 1 THEN tl.id END) AS submit_id, MAX(tl.id) AS last_id
  FROM events tl
  GROUP BY tl.user_id, tl.channel_id, tl.task_id, tl.orphan_id
),
task_matches AS (
  SELECT d.*, e.type AS last_type, e.quota AS last_quota, e.pre_quota, e.actual_quota, e.reason,
    e.log_facts, e.log_tier, t.id AS task_pk, t.quota AS task_quota,
    t.submit_time, t.finish_time, t.platform, COALESCE(t.status, 'LOG_ONLY') AS task_status,
    IF(JSON_VALID(t.properties), t.properties, '{}') AS props,
    IF(JSON_VALID(t.private_data), t.private_data, '{}') AS snapshot
  FROM task_logs_dedup d JOIN events e ON e.id = d.last_id
  LEFT JOIN tasks t ON t.task_id = d.task_id AND t.user_id = d.user_id AND t.channel_id = d.channel_id
    AND NOT EXISTS (SELECT 1 FROM tasks other_task WHERE other_task.task_id = t.task_id AND other_task.id <> t.id)
),
evidence AS (
  SELECT m.*,
    NULLIF(NULLIF(JSON_UNQUOTE(JSON_EXTRACT(props, '$.origin_model_name')), 'null'), '') AS origin_model,
    NULLIF(NULLIF(JSON_UNQUOTE(JSON_EXTRACT(props, '$.upstream_model_name')), 'null'), '') AS upstream_model,
    NULLIF(NULLIF(JSON_UNQUOTE(JSON_EXTRACT(snapshot, '$.upstream_task_id')), 'null'), '') AS upstream_id,
    NULLIF(NULLIF(JSON_UNQUOTE(JSON_EXTRACT(snapshot, '$.billing_source')), 'null'), '') AS task_source,
    CASE WHEN JSON_TYPE(JSON_EXTRACT(snapshot, '$.billing_context.tiered_snapshot.usage_facts')) = 'OBJECT' THEN JSON_EXTRACT(snapshot, '$.billing_context.tiered_snapshot.usage_facts') END AS task_facts,
    NULLIF(JSON_UNQUOTE(JSON_EXTRACT(snapshot, '$.billing_context.tiered_snapshot.estimated_tier')), 'null') AS task_tier,
    NULLIF(JSON_UNQUOTE(JSON_EXTRACT(snapshot, '$.final_billing.state')), 'null') AS final_state,
    CASE WHEN JSON_TYPE(JSON_EXTRACT(snapshot, '$.final_billing.pre_consumed_quota')) = 'INTEGER' THEN CAST(JSON_EXTRACT(snapshot, '$.final_billing.pre_consumed_quota') AS DECIMAL(20,0)) END AS final_pre,
    CASE WHEN JSON_TYPE(JSON_EXTRACT(snapshot, '$.final_billing.target_quota')) = 'INTEGER' THEN CAST(JSON_EXTRACT(snapshot, '$.final_billing.target_quota') AS DECIMAL(20,0)) END AS final_target,
    CASE WHEN JSON_TYPE(JSON_EXTRACT(snapshot, '$.final_billing.updated_at')) = 'INTEGER' THEN CAST(JSON_EXTRACT(snapshot, '$.final_billing.updated_at') AS DECIMAL(20,0)) END AS final_ts,
    NULLIF(JSON_UNQUOTE(JSON_EXTRACT(snapshot, '$.submit_billing.state')), 'null') AS submit_state,
    CASE WHEN JSON_TYPE(JSON_EXTRACT(snapshot, '$.submit_billing.updated_at')) = 'INTEGER' THEN CAST(JSON_EXTRACT(snapshot, '$.submit_billing.updated_at') AS DECIMAL(20,0)) END AS submit_ts,
    CASE WHEN JSON_TYPE(JSON_EXTRACT(snapshot, '$.submit_billing.accounting_errors')) = 'ARRAY'
      THEN JSON_LENGTH(JSON_EXTRACT(snapshot, '$.submit_billing.accounting_errors')) ELSE 0 END AS submit_errors,
    CASE WHEN JSON_TYPE(JSON_EXTRACT(snapshot, '$.submit_billing.confirmed_quota')) = 'INTEGER' THEN CAST(JSON_EXTRACT(snapshot, '$.submit_billing.confirmed_quota') AS DECIMAL(20,0)) END AS confirmed
  FROM task_matches m
),
classified AS (
  SELECT v.*,
    CASE WHEN sources > 1 OR (sources = 1 AND log_rows > nn_sources) OR NOT (log_source <=> task_source) THEN 'conflict'
         ELSE COALESCE(task_source, log_source, 'unknown') END AS billing_source,
    CASE
      WHEN task_pk IS NULL OR models <> 1 OR log_rows > nn_models
        OR upstream_ids > 1 OR (upstream_ids = 1 AND log_rows > nn_upstream_ids)
        OR upstream_models > 1 OR (upstream_models = 1 AND log_rows > nn_upstream_models)
        OR NOT (origin_model <=> log_model_name)
        OR NOT (upstream_model <=> log_upstream_model)
        OR NOT (upstream_id <=> log_upstream_id)
        THEN 'identity_unknown'
      WHEN submit_time < p.start_ts OR finish_time >= p.end_ts OR submit_ts >= p.end_ts OR final_ts >= p.end_ts THEN 'outside_window'
      -- An unconfirmed queued submission can have a terminal failure.
      WHEN final_state IN ('funding_error', 'unconfirmed_submit_error') THEN final_state
      WHEN final_state LIKE '%!_error' ESCAPE '!' THEN 'accounting_error'
      WHEN submit_state = 'pending' THEN 'submit_pending'
      WHEN submit_state = 'queued' THEN 'submit_queued'
      WHEN submit_state = 'funding_error' THEN 'submit_funding_error'
      WHEN submit_state = 'token_error' THEN 'submit_token_error'
      WHEN submit_errors > 0 THEN 'accounting_error'
      WHEN final_state = 'pending' THEN 'final_pending'
      WHEN final_state = 'queued' THEN 'final_queued'
      WHEN final_state = 'retained' THEN final_state
      WHEN submit_time IS NULL OR first_ts < submit_time - 60 OR submits <> 1 OR submitted IS NULL OR submitted < 0
        OR (submit_state IS NOT NULL AND (submit_state <> 'settled' OR confirmed IS NULL OR confirmed <> submitted))
        THEN 'missing_evidence'
      WHEN final_state IS NOT NULL AND (final_state <> 'settled' OR final_ts IS NULL OR final_ts < submit_time
        OR final_pre IS NULL OR final_pre <> submitted OR final_target IS NULL OR final_target <> net_quota
        OR task_quota <> net_quota) THEN 'write_conflict'
      WHEN task_status = 'FAILURE' AND task_quota = 0 AND net_quota = 0 AND last_type = 6
        AND reason IS NOT NULL AND submit_id < last_id AND pre_quota IS NULL AND actual_quota IS NULL AND last_quota = submitted
        AND consume_log_rows = 1 AND refund_log_rows = 1 THEN 'failed_refunded'
      WHEN task_status <> 'SUCCESS' OR finish_time IS NULL OR finish_time < submit_time THEN 'unresolved'
      WHEN consume_log_rows = 1 AND refund_log_rows = 0 THEN
        CASE WHEN final_state = 'settled' AND task_quota = submitted AND task_facts IS NOT NULL AND NOT (JSON_LENGTH(task_facts) = 0)
               AND task_tier IS NOT NULL THEN 'zero_delta'
             ELSE 'unverified_submit' END
      WHEN consume_log_rows + refund_log_rows = 2 AND submit_id < last_id AND reason IS NULL
        AND last_quota > 0 AND pre_quota = submitted AND actual_quota = net_quota AND net_quota >= 0
        AND log_facts IS NOT NULL AND NOT (JSON_LENGTH(log_facts) = 0) AND log_tier IS NOT NULL THEN
        CASE WHEN task_quota = net_quota AND CAST(task_facts AS JSON) = CAST(log_facts AS JSON) AND task_tier = log_tier
               THEN CASE WHEN last_type = 6 THEN 'reduction' ELSE 'supplement' END
             WHEN final_state IS NULL THEN 'historical_conflict'
             ELSE 'write_conflict' END
      ELSE 'missing_evidence'
    END AS facts_source
  FROM evidence v CROSS JOIN params p
),
task_resolved AS (
  SELECT v.channel_id,
    v.platform, v.task_status, COALESCE(v.origin_model, v.log_model_name) AS client_model_name,
    COALESCE(v.upstream_model, v.log_upstream_model, v.origin_model, v.log_model_name) AS effective_upstream_model,
    v.billing_source, v.net_quota, v.consume_log_rows, v.refund_log_rows, v.facts_source,
    CASE WHEN v.facts_source NOT IN ('outside_window', 'identity_unknown')
              AND v.submit_state IN ('settled', 'queued', 'pending', 'funding_error', 'token_error')
         THEN v.submit_state END AS submit_state,
    CASE WHEN v.facts_source = 'zero_delta' THEN v.task_tier
         WHEN v.facts_source IN ('supplement','reduction','historical_conflict') THEN v.log_tier END AS matched_tier,
    CASE WHEN v.facts_source = 'zero_delta' THEN v.task_facts
         WHEN v.facts_source IN ('supplement','reduction','historical_conflict') THEN v.log_facts
         WHEN v.facts_source = 'failed_refunded' THEN JSON_OBJECT() END AS terminal_usage_facts
  FROM classified v
)
SELECT
  tr.channel_id,
  tr.effective_upstream_model,
  tr.billing_source, tr.facts_source, tr.submit_state, tr.matched_tier,
  SUM(CASE WHEN tr.consume_log_rows > 0 THEN 1 ELSE 0 END) AS total_tasks,
  SUM(CASE WHEN tr.terminal_usage_facts IS NULL THEN NULL
           WHEN tr.consume_log_rows > 0 AND (tr.task_status <> 'FAILURE' OR tr.net_quota > 0)
           THEN COALESCE(CAST(NULLIF(IF(JSON_TYPE(JSON_EXTRACT(tr.terminal_usage_facts, '$.seconds')) <> 'NULL', JSON_UNQUOTE(JSON_EXTRACT(tr.terminal_usage_facts, '$.seconds')), NULL), '') AS DECIMAL(12,4)), 0)
           ELSE 0 END) AS total_video_seconds,
  SUM(CASE WHEN tr.terminal_usage_facts IS NULL THEN NULL
           WHEN tr.consume_log_rows > 0 AND (tr.task_status <> 'FAILURE' OR tr.net_quota > 0)
           THEN COALESCE(CAST(NULLIF(IF(JSON_TYPE(JSON_EXTRACT(tr.terminal_usage_facts, '$.tokens')) <> 'NULL', JSON_UNQUOTE(JSON_EXTRACT(tr.terminal_usage_facts, '$.tokens')), NULL), '') AS DECIMAL(18,4)), 0)
           ELSE 0 END) AS total_seedance_tokens,
  SUM(CASE WHEN tr.consume_log_rows > 0 AND (tr.task_status <> 'FAILURE' OR tr.net_quota > 0)
                AND JSON_TYPE(JSON_EXTRACT(tr.terminal_usage_facts, '$.input_tokens')) IN ('INTEGER','DOUBLE')
                AND JSON_EXTRACT(tr.terminal_usage_facts, '$.input_tokens') >= 0
           THEN CAST(JSON_EXTRACT(tr.terminal_usage_facts, '$.input_tokens') AS DECIMAL(24,4)) END) AS total_input_tokens,
  SUM(CASE WHEN tr.consume_log_rows > 0 AND (tr.task_status <> 'FAILURE' OR tr.net_quota > 0)
                AND JSON_TYPE(JSON_EXTRACT(tr.terminal_usage_facts, '$.output_tokens')) IN ('INTEGER','DOUBLE')
                AND JSON_EXTRACT(tr.terminal_usage_facts, '$.output_tokens') >= 0
           THEN CAST(JSON_EXTRACT(tr.terminal_usage_facts, '$.output_tokens') AS DECIMAL(24,4)) END) AS total_output_tokens,
  SUM(CASE WHEN tr.consume_log_rows > 0 AND (tr.task_status <> 'FAILURE' OR tr.net_quota > 0)
                AND JSON_TYPE(JSON_EXTRACT(tr.terminal_usage_facts, '$.video_tokens')) IN ('INTEGER','DOUBLE')
                AND JSON_EXTRACT(tr.terminal_usage_facts, '$.video_tokens') >= 0
           THEN CAST(JSON_EXTRACT(tr.terminal_usage_facts, '$.video_tokens') AS DECIMAL(24,4)) END) AS total_video_tokens,
  SUM(CASE WHEN tr.terminal_usage_facts IS NULL THEN NULL
           WHEN tr.consume_log_rows > 0 AND (tr.task_status <> 'FAILURE' OR tr.net_quota > 0)
           THEN COALESCE(CAST(NULLIF(IF(JSON_TYPE(JSON_EXTRACT(tr.terminal_usage_facts, '$.image_count')) <> 'NULL', JSON_UNQUOTE(JSON_EXTRACT(tr.terminal_usage_facts, '$.image_count')), NULL), '') AS DECIMAL(12,4)), 0)
              + COALESCE(CAST(NULLIF(IF(JSON_TYPE(JSON_EXTRACT(tr.terminal_usage_facts, '$.images_up_to_1_5k')) <> 'NULL', JSON_UNQUOTE(JSON_EXTRACT(tr.terminal_usage_facts, '$.images_up_to_1_5k')), NULL), '') AS DECIMAL(12,4)), 0)
              + COALESCE(CAST(NULLIF(IF(JSON_TYPE(JSON_EXTRACT(tr.terminal_usage_facts, '$.images_above_1_5k')) <> 'NULL', JSON_UNQUOTE(JSON_EXTRACT(tr.terminal_usage_facts, '$.images_above_1_5k')), NULL), '') AS DECIMAL(12,4)), 0)
           ELSE 0 END) AS total_task_images,
  SUM(CASE WHEN tr.terminal_usage_facts IS NULL THEN NULL
           WHEN tr.consume_log_rows > 0 AND (tr.task_status <> 'FAILURE' OR tr.net_quota > 0)
           THEN COALESCE(CAST(NULLIF(IF(JSON_TYPE(JSON_EXTRACT(tr.terminal_usage_facts, '$.count')) <> 'NULL', JSON_UNQUOTE(JSON_EXTRACT(tr.terminal_usage_facts, '$.count')), NULL), '') AS DECIMAL(12,4)), 0)
           ELSE 0 END) AS total_task_count_units,
  SUM(tr.net_quota) AS net_revenue_quota,
  ROUND(SUM(tr.net_quota) / p.quota_per_unit, 6) AS net_revenue_usd,
  ROUND((SUM(tr.net_quota) / p.quota_per_unit) * p.fx_usd_cny, 4) AS net_revenue_cny
FROM task_resolved tr
CROSS JOIN params p
GROUP BY tr.channel_id, tr.billing_source, tr.facts_source, tr.submit_state, tr.matched_tier, tr.effective_upstream_model, p.quota_per_unit, p.fx_usd_cny
ORDER BY net_revenue_usd DESC;

-- MySQL 8.0+ Section 3: Anomaly & Variance Buckets (all 7 buckets, full-lifecycle Buckets 6 & 7)
WITH params AS (
  SELECT
    TIMESTAMPDIFF(SECOND, '1970-01-01 00:00:00', DATE_SUB(UTC_DATE(), INTERVAL 1 DAY)) AS start_ts,
    TIMESTAMPDIFF(SECOND, '1970-01-01 00:00:00', UTC_DATE())                           AS end_ts,
    UNIX_TIMESTAMP() AS as_of,
    500000.0                                                                           AS quota_per_unit
),
parsed_logs AS (
  SELECT
    l.id, l.user_id,
    l.type,
    l.channel_id,
    l.model_name,
    l.quota,
    l.other,
    JSON_VALID(l.other) AS other_valid
  FROM logs l
  CROSS JOIN params p
  WHERE l.created_at >= p.start_ts
    AND l.created_at <  p.end_ts
    AND l.type IN (2, 5, 6)
),
bucket_rows AS (
  -- Bucket 1: local_count_tokens
  SELECT
    'local_count_tokens' AS variance_bucket,
    pl.channel_id,
    COALESCE(NULLIF(IF(pl.other_valid, IF(JSON_TYPE(JSON_EXTRACT(pl.other, '$.upstream_model_name')) <> 'NULL', JSON_UNQUOTE(JSON_EXTRACT(pl.other, '$.upstream_model_name')), NULL), NULL), ''), pl.model_name) AS effective_upstream_model,
    pl.quota AS affected_quota
  FROM parsed_logs pl
  WHERE pl.type = 2
    AND IF(pl.other_valid, IF(JSON_TYPE(JSON_EXTRACT(pl.other, '$.admin_info.local_count_tokens')) <> 'NULL', JSON_UNQUOTE(JSON_EXTRACT(pl.other, '$.admin_info.local_count_tokens')), 'false'), 'false') = 'true'

  UNION ALL

  -- Bucket 2: stream_status_abnormal (normal end_reason whitelist: '', 'done', 'eof', 'handler_stop')
  SELECT
    'stream_status_abnormal' AS variance_bucket,
    pl.channel_id,
    COALESCE(NULLIF(IF(pl.other_valid, IF(JSON_TYPE(JSON_EXTRACT(pl.other, '$.upstream_model_name')) <> 'NULL', JSON_UNQUOTE(JSON_EXTRACT(pl.other, '$.upstream_model_name')), NULL), NULL), ''), pl.model_name) AS effective_upstream_model,
    pl.quota AS affected_quota
  FROM parsed_logs pl
  WHERE pl.type = 2
    AND IF(pl.other_valid, JSON_TYPE(JSON_EXTRACT(pl.other, '$.stream_status')) = 'OBJECT', FALSE)
    AND (
      COALESCE(IF(pl.other_valid, IF(JSON_TYPE(JSON_EXTRACT(pl.other, '$.stream_status.status')) <> 'NULL', JSON_UNQUOTE(JSON_EXTRACT(pl.other, '$.stream_status.status')), NULL), NULL), 'ok') <> 'ok'
      OR COALESCE(IF(pl.other_valid, IF(JSON_TYPE(JSON_EXTRACT(pl.other, '$.stream_status.end_reason')) <> 'NULL', JSON_UNQUOTE(JSON_EXTRACT(pl.other, '$.stream_status.end_reason')), NULL), NULL), '') NOT IN ('', 'done', 'eof', 'handler_stop')
    )

  UNION ALL

  -- Bucket 3: retry_multi_hop_use_channel
  SELECT
    'retry_multi_hop_use_channel' AS variance_bucket,
    pl.channel_id,
    COALESCE(NULLIF(IF(pl.other_valid, IF(JSON_TYPE(JSON_EXTRACT(pl.other, '$.upstream_model_name')) <> 'NULL', JSON_UNQUOTE(JSON_EXTRACT(pl.other, '$.upstream_model_name')), NULL), NULL), ''), pl.model_name) AS effective_upstream_model,
    pl.quota AS affected_quota
  FROM parsed_logs pl
  WHERE pl.type = 2
    AND IF(pl.other_valid, JSON_TYPE(JSON_EXTRACT(pl.other, '$.admin_info.use_channel')) = 'ARRAY', FALSE)
    AND IF(pl.other_valid, JSON_LENGTH(JSON_EXTRACT(pl.other, '$.admin_info.use_channel')), 0) > 1

  UNION ALL

  -- Bucket 4: error_log_type5
  SELECT
    'error_log_type5' AS variance_bucket,
    pl.channel_id,
    COALESCE(NULLIF(IF(pl.other_valid, IF(JSON_TYPE(JSON_EXTRACT(pl.other, '$.upstream_model_name')) <> 'NULL', JSON_UNQUOTE(JSON_EXTRACT(pl.other, '$.upstream_model_name')), NULL), NULL), ''), pl.model_name) AS effective_upstream_model,
    0 AS affected_quota
  FROM parsed_logs pl
  WHERE pl.type = 5

  UNION ALL

  -- Bucket 5: quota_saturation_clamped
  SELECT
    'quota_saturation_clamped' AS variance_bucket,
    pl.channel_id,
    COALESCE(NULLIF(IF(pl.other_valid, IF(JSON_TYPE(JSON_EXTRACT(pl.other, '$.upstream_model_name')) <> 'NULL', JSON_UNQUOTE(JSON_EXTRACT(pl.other, '$.upstream_model_name')), NULL), NULL), ''), pl.model_name) AS effective_upstream_model,
    pl.quota AS affected_quota
  FROM parsed_logs pl
  WHERE pl.type = 2
    AND IF(pl.other_valid, JSON_EXTRACT(pl.other, '$.admin_info.quota_saturation') IS NOT NULL AND JSON_TYPE(JSON_EXTRACT(pl.other, '$.admin_info.quota_saturation')) <> 'NULL', FALSE)

  UNION ALL

  -- Bucket 6: task_facts_drift (deduplicated per task_id comparing full-lifecycle
  -- latest_log_usage_facts without clipping at p.end_ts against guarded tasks.private_data usage_facts,
  -- preventing false positives across UTC midnight and on multi-row reserve+settle tasks)
  SELECT
    'task_facts_drift' AS variance_bucket,
    t.channel_id,
    COALESCE(
      NULLIF(IF(JSON_VALID(t.properties), IF(JSON_TYPE(JSON_EXTRACT(t.properties, '$.upstream_model_name')) <> 'NULL', JSON_UNQUOTE(JSON_EXTRACT(t.properties, '$.upstream_model_name')), NULL), NULL), ''),
      NULLIF(IF(JSON_VALID(t.properties), IF(JSON_TYPE(JSON_EXTRACT(t.properties, '$.origin_model_name')) <> 'NULL', JSON_UNQUOTE(JSON_EXTRACT(t.properties, '$.origin_model_name')), NULL), NULL), ''),
      td.log_model_name
    ) AS effective_upstream_model,
    COALESCE(lifecycle.net_quota, td.net_quota) AS affected_quota
  FROM (
    SELECT
      pl.user_id, pl.channel_id,
      IF(pl.other_valid, IF(JSON_TYPE(JSON_EXTRACT(pl.other, '$.task_id')) <> 'NULL', JSON_UNQUOTE(JSON_EXTRACT(pl.other, '$.task_id')), NULL), NULL) AS task_id,
      MAX(pl.model_name) AS log_model_name,
      SUM(CASE WHEN pl.type = 2 THEN pl.quota WHEN pl.type = 6 THEN -pl.quota ELSE 0 END) AS net_quota
    FROM parsed_logs pl
    WHERE pl.type IN (2, 6)
      AND IF(pl.other_valid, IF(JSON_TYPE(JSON_EXTRACT(pl.other, '$.is_task')) <> 'NULL', JSON_UNQUOTE(JSON_EXTRACT(pl.other, '$.is_task')), 'false'), 'false') = 'true'
      AND NULLIF(IF(pl.other_valid, IF(JSON_TYPE(JSON_EXTRACT(pl.other, '$.task_id')) <> 'NULL', JSON_UNQUOTE(JSON_EXTRACT(pl.other, '$.task_id')), NULL), NULL), '') IS NOT NULL
    GROUP BY pl.user_id, pl.channel_id, IF(pl.other_valid, IF(JSON_TYPE(JSON_EXTRACT(pl.other, '$.task_id')) <> 'NULL', JSON_UNQUOTE(JSON_EXTRACT(pl.other, '$.task_id')), NULL), NULL)
  ) td
  JOIN tasks t ON t.task_id = td.task_id AND t.user_id = td.user_id AND t.channel_id = td.channel_id
    AND NOT EXISTS (SELECT 1 FROM tasks other_task WHERE other_task.task_id = t.task_id AND other_task.id <> t.id)
  LEFT JOIN (
    SELECT
      l_all.user_id, l_all.channel_id,
      IF(JSON_VALID(l_all.other), IF(JSON_TYPE(JSON_EXTRACT(l_all.other, '$.task_id')) <> 'NULL', JSON_UNQUOTE(JSON_EXTRACT(l_all.other, '$.task_id')), NULL), NULL) AS task_id,
      SUM(CASE WHEN l_all.type = 2 THEN l_all.quota WHEN l_all.type = 6 THEN -l_all.quota ELSE 0 END) AS net_quota
    FROM logs l_all
    JOIN tasks origin ON origin.user_id = l_all.user_id AND origin.channel_id = l_all.channel_id
      AND origin.task_id = IF(JSON_VALID(l_all.other), JSON_UNQUOTE(JSON_EXTRACT(l_all.other, '$.task_id')), NULL)
    CROSS JOIN params p2
    WHERE l_all.type IN (2, 6)
      AND l_all.created_at >= COALESCE(NULLIF(origin.submit_time, 0), NULLIF(origin.created_at, 0), p2.start_ts) - 60
      AND l_all.created_at < p2.as_of
      AND IF(JSON_VALID(l_all.other), IF(JSON_TYPE(JSON_EXTRACT(l_all.other, '$.is_task')) <> 'NULL', JSON_UNQUOTE(JSON_EXTRACT(l_all.other, '$.is_task')), 'false'), 'false') = 'true'
      AND NULLIF(IF(JSON_VALID(l_all.other), IF(JSON_TYPE(JSON_EXTRACT(l_all.other, '$.task_id')) <> 'NULL', JSON_UNQUOTE(JSON_EXTRACT(l_all.other, '$.task_id')), NULL), NULL), '') IS NOT NULL
    GROUP BY l_all.user_id, l_all.channel_id, IF(JSON_VALID(l_all.other), IF(JSON_TYPE(JSON_EXTRACT(l_all.other, '$.task_id')) <> 'NULL', JSON_UNQUOTE(JSON_EXTRACT(l_all.other, '$.task_id')), NULL), NULL)
  ) lifecycle ON lifecycle.task_id = td.task_id AND lifecycle.user_id = td.user_id AND lifecycle.channel_id = td.channel_id
  LEFT JOIN (
    SELECT
      user_id, channel_id, task_id,
      log_usage_facts AS latest_log_usage_facts
    FROM (
      SELECT
        l_all.user_id, l_all.channel_id,
        IF(JSON_VALID(l_all.other), IF(JSON_TYPE(JSON_EXTRACT(l_all.other, '$.task_id')) <> 'NULL', JSON_UNQUOTE(JSON_EXTRACT(l_all.other, '$.task_id')), NULL), NULL) AS task_id,
        IF(JSON_VALID(l_all.other), IF(JSON_TYPE(JSON_EXTRACT(l_all.other, '$.usage_facts')) = 'OBJECT', JSON_EXTRACT(l_all.other, '$.usage_facts'), NULL), NULL) AS log_usage_facts,
        ROW_NUMBER() OVER (
          PARTITION BY l_all.user_id, l_all.channel_id, IF(JSON_VALID(l_all.other), IF(JSON_TYPE(JSON_EXTRACT(l_all.other, '$.task_id')) <> 'NULL', JSON_UNQUOTE(JSON_EXTRACT(l_all.other, '$.task_id')), NULL), NULL)
          ORDER BY l_all.id DESC
        ) AS rn
      FROM logs l_all
      JOIN tasks origin ON origin.user_id = l_all.user_id AND origin.channel_id = l_all.channel_id
        AND origin.task_id = IF(JSON_VALID(l_all.other), JSON_UNQUOTE(JSON_EXTRACT(l_all.other, '$.task_id')), NULL)
      CROSS JOIN params p2
      WHERE l_all.type IN (2, 6)
        AND l_all.created_at >= COALESCE(NULLIF(origin.submit_time, 0), NULLIF(origin.created_at, 0), p2.start_ts) - 60
        AND l_all.created_at < p2.as_of
        AND IF(JSON_VALID(l_all.other), IF(JSON_TYPE(JSON_EXTRACT(l_all.other, '$.is_task')) <> 'NULL', JSON_UNQUOTE(JSON_EXTRACT(l_all.other, '$.is_task')), 'false'), 'false') = 'true'
        AND NULLIF(IF(JSON_VALID(l_all.other), IF(JSON_TYPE(JSON_EXTRACT(l_all.other, '$.task_id')) <> 'NULL', JSON_UNQUOTE(JSON_EXTRACT(l_all.other, '$.task_id')), NULL), NULL), '') IS NOT NULL
        AND IF(JSON_VALID(l_all.other), JSON_TYPE(JSON_EXTRACT(l_all.other, '$.usage_facts')) = 'OBJECT', FALSE)
    ) ranked
    WHERE rn = 1
  ) ltf ON ltf.task_id = td.task_id AND ltf.user_id = td.user_id AND ltf.channel_id = td.channel_id
  WHERE t.status = 'SUCCESS'
    AND IF(JSON_VALID(t.private_data), IF(JSON_TYPE(JSON_EXTRACT(t.private_data, '$.billing_context.tiered_snapshot.usage_facts')) = 'OBJECT', JSON_EXTRACT(t.private_data, '$.billing_context.tiered_snapshot.usage_facts'), NULL), NULL) IS NOT NULL
    AND NOT (
      IF(JSON_VALID(t.private_data), IF(JSON_TYPE(JSON_EXTRACT(t.private_data, '$.billing_context.tiered_snapshot.usage_facts')) = 'OBJECT', JSON_EXTRACT(t.private_data, '$.billing_context.tiered_snapshot.usage_facts'), NULL), NULL)
      <=> ltf.latest_log_usage_facts
    )

  UNION ALL

  -- Bucket 6b: a task without visible events is a gap, not proof of a
  -- missed charge. There is no log amount to sum or retry.
  SELECT 'task_missing_logs' AS variance_bucket, t.channel_id,
    COALESCE(
      NULLIF(IF(JSON_VALID(t.properties), IF(JSON_TYPE(JSON_EXTRACT(t.properties, '$.upstream_model_name')) <> 'NULL', JSON_UNQUOTE(JSON_EXTRACT(t.properties, '$.upstream_model_name')), NULL), NULL), ''),
      NULLIF(IF(JSON_VALID(t.properties), IF(JSON_TYPE(JSON_EXTRACT(t.properties, '$.origin_model_name')) <> 'NULL', JSON_UNQUOTE(JSON_EXTRACT(t.properties, '$.origin_model_name')), NULL), NULL), ''),
      ''
    ) AS effective_upstream_model,
    NULL AS affected_quota
  FROM tasks t CROSS JOIN params p
  WHERE t.submit_time >= p.start_ts AND t.submit_time < p.end_ts
    AND t.status IN ('SUCCESS', 'FAILURE')
    AND IF(JSON_VALID(t.private_data), JSON_TYPE(JSON_EXTRACT(t.private_data, '$.billing_context.tiered_snapshot')) = 'OBJECT', FALSE)
    AND NOT EXISTS (
      SELECT 1 FROM parsed_logs pl
      WHERE pl.type IN (2, 6) AND pl.user_id = t.user_id AND pl.channel_id = t.channel_id
        AND IF(pl.other_valid, JSON_UNQUOTE(JSON_EXTRACT(pl.other, '$.is_task')) = 'true'
          AND NULLIF(JSON_UNQUOTE(JSON_EXTRACT(pl.other, '$.task_id')), '') = t.task_id, FALSE)
    )

  UNION ALL

  -- Bucket 7: failed_task_unrefunded (full-lifecycle Type IN (2, 6) net_quota across UTC midnight)
  SELECT
    'failed_task_unrefunded' AS variance_bucket,
    t.channel_id,
    COALESCE(
      NULLIF(IF(JSON_VALID(t.properties), IF(JSON_TYPE(JSON_EXTRACT(t.properties, '$.upstream_model_name')) <> 'NULL', JSON_UNQUOTE(JSON_EXTRACT(t.properties, '$.upstream_model_name')), NULL), NULL), ''),
      NULLIF(IF(JSON_VALID(t.properties), IF(JSON_TYPE(JSON_EXTRACT(t.properties, '$.origin_model_name')) <> 'NULL', JSON_UNQUOTE(JSON_EXTRACT(t.properties, '$.origin_model_name')), NULL), NULL), ''),
      ''
    ) AS effective_upstream_model,
    lifecycle.net_quota AS affected_quota
  FROM (
    SELECT DISTINCT pl.user_id, pl.channel_id, IF(pl.other_valid, IF(JSON_TYPE(JSON_EXTRACT(pl.other, '$.task_id')) <> 'NULL', JSON_UNQUOTE(JSON_EXTRACT(pl.other, '$.task_id')), NULL), NULL) AS task_id
    FROM parsed_logs pl
    WHERE pl.type = 2
      AND IF(pl.other_valid, IF(JSON_TYPE(JSON_EXTRACT(pl.other, '$.is_task')) <> 'NULL', JSON_UNQUOTE(JSON_EXTRACT(pl.other, '$.is_task')), 'false'), 'false') = 'true'
      AND NULLIF(IF(pl.other_valid, IF(JSON_TYPE(JSON_EXTRACT(pl.other, '$.task_id')) <> 'NULL', JSON_UNQUOTE(JSON_EXTRACT(pl.other, '$.task_id')), NULL), NULL), '') IS NOT NULL
  ) window_tasks
  JOIN tasks t ON t.task_id = window_tasks.task_id
    AND t.user_id = window_tasks.user_id AND t.channel_id = window_tasks.channel_id
    AND NOT EXISTS (SELECT 1 FROM tasks other_task WHERE other_task.task_id = t.task_id AND other_task.id <> t.id)
  CROSS JOIN params p
  JOIN (
    SELECT
      l_all.user_id, l_all.channel_id,
      IF(JSON_VALID(l_all.other), IF(JSON_TYPE(JSON_EXTRACT(l_all.other, '$.task_id')) <> 'NULL', JSON_UNQUOTE(JSON_EXTRACT(l_all.other, '$.task_id')), NULL), NULL) AS task_id,
      SUM(CASE WHEN l_all.type = 2 THEN l_all.quota WHEN l_all.type = 6 THEN -l_all.quota ELSE 0 END) AS net_quota
    FROM logs l_all
    JOIN tasks origin ON origin.user_id = l_all.user_id AND origin.channel_id = l_all.channel_id
      AND origin.task_id = IF(JSON_VALID(l_all.other), JSON_UNQUOTE(JSON_EXTRACT(l_all.other, '$.task_id')), NULL)
    CROSS JOIN params p2
    WHERE l_all.type IN (2, 6)
      AND l_all.created_at >= COALESCE(NULLIF(origin.submit_time, 0), NULLIF(origin.created_at, 0), p2.start_ts) - 60
      AND l_all.created_at < p2.as_of
      AND IF(JSON_VALID(l_all.other), IF(JSON_TYPE(JSON_EXTRACT(l_all.other, '$.is_task')) <> 'NULL', JSON_UNQUOTE(JSON_EXTRACT(l_all.other, '$.is_task')), 'false'), 'false') = 'true'
      AND NULLIF(IF(JSON_VALID(l_all.other), IF(JSON_TYPE(JSON_EXTRACT(l_all.other, '$.task_id')) <> 'NULL', JSON_UNQUOTE(JSON_EXTRACT(l_all.other, '$.task_id')), NULL), NULL), '') IS NOT NULL
    GROUP BY l_all.user_id, l_all.channel_id, IF(JSON_VALID(l_all.other), IF(JSON_TYPE(JSON_EXTRACT(l_all.other, '$.task_id')) <> 'NULL', JSON_UNQUOTE(JSON_EXTRACT(l_all.other, '$.task_id')), NULL), NULL)
  ) lifecycle ON lifecycle.task_id = window_tasks.task_id
    AND lifecycle.user_id = t.user_id AND lifecycle.channel_id = t.channel_id
  WHERE t.status = 'FAILURE'
    AND lifecycle.net_quota > 0
)
SELECT
  b.variance_bucket,
  b.channel_id,
  c.name AS channel_name,
  b.effective_upstream_model,
  COUNT(*) AS event_count,
  SUM(b.affected_quota) AS affected_quota,
  ROUND(SUM(b.affected_quota) / p.quota_per_unit, 6) AS affected_usd
FROM bucket_rows b
CROSS JOIN params p
LEFT JOIN channels c ON c.id = b.channel_id
GROUP BY b.variance_bucket, b.channel_id, c.name, b.effective_upstream_model, p.quota_per_unit
ORDER BY b.variance_bucket, event_count DESC;
*/


-- =============================================================================
-- SECTION 5 (SQLite >= 3.38 JSON1 Adaptation Notes)
--   To run Sections 1–3 on SQLite (single-node / dev / staging deployments):
--     1. Time window params:
--          CAST(strftime('%s', date('now', '-1 day')) AS INTEGER) AS start_ts
--          CAST(strftime('%s', date('now')) AS INTEGER)           AS end_ts
--     2. JSON extraction & validation:
--          Replace `l.other::jsonb` with `json_valid(l.other)` guards +
--          `json_extract(l.other, '$.upstream_model_name')` and nested paths
--          `json_extract(t.private_data, '$.billing_context.tiered_snapshot.usage_facts.seconds')`.
--     3. JSON array length:
--          Replace `jsonb_array_length(other_json #> '{admin_info,use_channel}')`
--          with `CASE WHEN json_type(l.other, '$.admin_info.use_channel') = 'array'
--                     THEN json_array_length(l.other, '$.admin_info.use_channel') ELSE 0 END`.
--     4. Scalar `GREATEST(expr, 0)` -> `MAX(expr, 0)` (2-argument scalar `MAX` in SQLite).
--     5. `COUNT(*) FILTER (WHERE cond)` is supported on SQLite >= 3.30; for maximum
--        compatibility use `SUM(CASE WHEN cond THEN 1 ELSE 0 END)`.
--     6. Replace `JOIN LATERAL (...)` in Buckets 6 and 7 with a correlated subquery or grouped
--        CTE matching `json_extract(l_all.other, '$.task_id')` across `COALESCE(NULLIF(t.submit_time,0), NULLIF(t.created_at,0), start_ts)-60 <= l_all.created_at AND l_all.created_at < as_of`
--        (no `< end_ts` upper bound).
--     7. SQLite stores JSON booleans as 1/0 via `json_extract`; check
--        `json_extract(l.other, '$.is_task') IN (1, 'true')`.
-- =============================================================================
