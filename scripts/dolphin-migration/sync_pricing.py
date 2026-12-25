#!/usr/bin/env python3
"""Production-DB-snapshot pricing synchronizer for DolphinLitePark -> new-api.

Key guarantees:
- NEVER defaults to stale `价格.md`; requires a standard JSON snapshot exported live
  from DolphinLitePark's production PostgreSQL database (use `--export-sql` to print
  the authoritative export query).
- 100% coverage & non-zero fail-fast gate: every canonical model in `canonical_models.yaml`
  must exist in the snapshot and have a positive (> 0) effective price.
- Exact Decimal CNY -> USD FX conversion (`--fx-rate`, default `7.3`).
- Strict dual-mode expression contract (verified against `model/model_pricing_config.go`
  and `pkg/billingexpr/expr.md`):
  * Go Relay / ProviderPlugin `meta.relay`: sets `billing_setting.billing_mode = "tiered_expr"`
    and model-level `billing_setting.billing_expr` (USD/1M tokens, or `fixed(usd) * image_count`;
    NEVER uses `u()`). Character-billed TTS uses `p`-only (NEVER `c`/`ao`); ASR converts
    `usd_per_second * 60000` into `p`.
  * TaskPlugin models: sets `billing_setting.billing_mode = "tiered_expr"` and per-plugin
    nested `billing_setting.plugin_billing_expr[<pluginKey>]` (direct USD using `u(...)`,
    NEVER `fixed()`, NEVER chat variables `p`/`c`/`image_count`). Preserves untouched
    pricing keys on each model during merge.
- Exact new-api RootAuth API contract (`GET /api/option/model_pricing` -> per-model
  `entries[].version` / `empty_version` -> `PATCH /api/option/model_pricing` with
  automatic HTTP 409 optimistic-lock refresh & retry up to 3 times).
"""

from __future__ import annotations

import argparse
import copy
import json
import os
import re
import sys
import urllib.error
import urllib.parse
import urllib.request
from dataclasses import dataclass
from decimal import Decimal, InvalidOperation, ROUND_HALF_UP
from pathlib import Path
from typing import Any, Callable, Mapping

import yaml

# Allow standalone execution (`python3 scripts/dolphin-migration/sync_pricing.py`)
# as well as package/test import.
SCRIPT_DIR = Path(__file__).resolve().parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

from import_channels import HTTPTransport, load_ssot, mask_secret, sanitize_for_log

DEFAULT_FX_RATE = Decimal("7.3")
DEFAULT_MAX_RETRIES = 3
PRICE_QUANT = Decimal("0.000001")
PER_MILLION_SCALE = Decimal("1000000")
MIN_PER_1M_CNY = Decimal("0.001")
MIN_PER_1M_USD = Decimal("0.0001")
ASR_SECONDS_PER_MILLION_TOKENS = Decimal("60000")  # ceil(sec)/60*1000 => 1M tokens = 60,000s

UNIFIED_IMAGE_QUALITIES = ("1K", "2K", "4K")
CONTEXT_TIER_KEY_RE = re.compile(r"^(\d+)_(\d+|inf|\+|max)$", re.IGNORECASE)
NON_TIER_METADATA_KEYS = frozenset({"time_of_day", "cache_billing", "metadata", "meta"})

SEEDANCE_PROFILE_RESOLUTIONS: dict[str, list[str]] = {
    "doubao-seedance-1.0-pro": ["480p", "720p", "1080p"],
    "doubao-seedance-1.0-pro-fast": ["480p", "720p", "1080p"],
    "doubao-seedance-2.0": ["480p", "720p", "1080p", "4k"],
    "doubao-seedance-2.0-fast": ["480p", "720p"],
    "doubao-seedance-2.0-mini": ["480p", "720p"],
    "doubao-seedance-2.5": ["480p", "720p", "1080p"],
    "doubao-seedance-2.5-flash": ["480p", "720p"],
}
SEEDANCE_NO_VIDEO_INPUT_PREFIXES = (
    "doubao-seedance-1.0-",
    "doubao-seedance-1-0-",
    "doubao-seedance-1.5-",
    "doubao-seedance-1-5-",
)
SEEDANCE_AUDIO_PREFIXES = ("doubao-seedance-1.5-", "doubao-seedance-1-5-")
SEEDREAM_LAYERS_MODELS = frozenset(
    {"doubao-seedream-5.5", "doubao-seedream-5.0-pro", "doubao-seedream-5.0-flash"}
)
SEEDREAM_NO_LOWER_TIER_MODELS = frozenset({"doubao-seedream-5.0", "doubao-seedream-4.5"})
ALIBABA_QWEN_IMAGE3_MODELS = frozenset({"qwen-image-3.0", "qwen-image-3.0-pro"})
ALIBABA_Z_IMAGE_MODELS = frozenset({"z-image-turbo"})
ALIBABA_AUDIO_VIDEO_MODELS = frozenset({"wan2.6-i2v-flash"})
ALIBABA_INPUT_VIDEO_MODELS = frozenset({"happywan-prime"})

BILLING_MODE_KEY = "billing_setting.billing_mode"
BILLING_EXPR_KEY = "billing_setting.billing_expr"
PLUGIN_BILLING_EXPR_KEY = "billing_setting.plugin_billing_expr"

CHAT_QUANTITY_VARS = frozenset(
    {"p", "c", "len", "cr", "cc", "cc1h", "cc12h", "img", "img_cr", "img_o", "ai", "ao", "image_count"}
)

# Authoritative DolphinLitePark production PostgreSQL pricing snapshot export query.
DOLPHIN_EXPORT_PRICING_SQL = """-- DolphinLitePark Production Pricing Snapshot Export SQL (PostgreSQL)
-- Run against production DB with `psql -Atq -f ... > pricing_snapshot.json`
-- Sources: pricing.public_price_publications (published), pricing.public_price_items,
--          pricing.pricing_plans, pricing.pricing_rules, pricing.sell_price_versions, catalog.models.
-- Unit contract (verified against prisma/schema.prisma & packages/pricing-engine/src/sell-unit-display.ts):
--   * token / video_token / hybrid / character: sell_price_versions.*_unit_price stores CNY per SINGLE
--     token/character; this query multiplies by 1,000,000 so *_per_1m columns are CNY per 1M units.
--   * image / video_second / audio_second / request: image_unit_price is CNY per single unit (1:1).
--   * pricing_tiers & modality_prices are exported raw and normalized natively by sync_pricing.py.
-- Note: Output prices are in CNY with `fx_usd_cny` captured from active pricing.public_price_publications.
--       Pass the exported JSON to `sync_pricing.py --pricing-json pricing_snapshot.json` (auto-reads fx_usd_cny).

WITH active_pub AS (
  SELECT id, version, fx_usd_cny, published_at
  FROM pricing.public_price_publications
  WHERE status = 'published'
  ORDER BY published_at DESC NULLS LAST, effective_from DESC
  LIMIT 1
),
active_models AS (
  SELECT DISTINCT ON (m.id)
    m.id AS model_id,
    m.public_model_name,
    m.pricing_mode,
    m.input_modality,
    m.output_modality,
    pr.id AS pricing_rule_id,
    COALESCE(pp.plan_code, 'default') AS plan_code,
    spv.pricing_unit,
    spv.input_unit_price,
    spv.output_unit_price,
    spv.cached_input_unit_price,
    spv.cached_write_unit_price,
    spv.thinking_output_unit_price,
    spv.image_unit_price,
    spv.modality_prices,
    spv.pricing_tiers,
    ppi.standard_price_snapshot,
    ppi.headline_discount_bps
  FROM catalog.models m
  JOIN pricing.pricing_rules pr
    ON pr.model_id = m.id
   AND pr.status = 'active'
   AND pr.effective_from <= now()
   AND (pr.effective_to IS NULL OR pr.effective_to > now())
  LEFT JOIN pricing.pricing_plans pp
    ON pp.id = pr.plan_id
   AND pp.status = 'active'
  JOIN pricing.sell_price_versions spv
    ON spv.id = pr.current_sell_price_version_id
  LEFT JOIN active_pub pub ON TRUE
  LEFT JOIN pricing.public_price_items ppi
    ON ppi.publication_id = pub.id
   AND ppi.model_id = m.id
  WHERE m.status IN ('active', 'preview')
    AND (pr.plan_id IS NULL OR pp.plan_code = 'payg')
  ORDER BY
    m.id,
    CASE
      WHEN pp.plan_code = 'payg' THEN 0
      WHEN pr.plan_id IS NULL THEN 1
      ELSE 2
    END,
    CASE WHEN pr.model_version_id IS NULL THEN 0 ELSE 1 END,
    pr.priority ASC,
    pr.effective_from DESC,
    pr.updated_at DESC
)
SELECT jsonb_pretty(
  jsonb_build_object(
    'exported_at', to_char(now() AT TIME ZONE 'UTC', 'YYYY-MM-DD"T"HH24:MI:SS"Z"'),
    'source', 'dolphinlitepark_production_pg',
    'currency', 'CNY',
    'publication_version', (SELECT version FROM active_pub),
    'fx_usd_cny', COALESCE((SELECT fx_usd_cny FROM active_pub), 7.3),
    'models', COALESCE(
      (
        SELECT jsonb_object_agg(
          am.public_model_name,
          jsonb_build_object(
            'currency', 'CNY',
            'plan_code', am.plan_code,
            'pricing_unit', am.pricing_unit,
            'input_per_1m', CASE
              WHEN am.pricing_unit IN ('token', 'video_token', 'hybrid', 'character')
              THEN am.input_unit_price * 1000000
              ELSE am.input_unit_price
            END,
            'output_per_1m', CASE
              WHEN am.pricing_unit IN ('token', 'video_token', 'hybrid', 'character')
              THEN am.output_unit_price * 1000000
              ELSE am.output_unit_price
            END,
            'cache_read_per_1m', CASE
              WHEN am.pricing_unit IN ('token', 'video_token', 'hybrid', 'character')
              THEN am.cached_input_unit_price * 1000000
              ELSE am.cached_input_unit_price
            END,
            'cache_write_per_1m', CASE
              WHEN am.pricing_unit IN ('token', 'video_token', 'hybrid', 'character')
              THEN am.cached_write_unit_price * 1000000
              ELSE am.cached_write_unit_price
            END,
            'thinking_output_per_1m', CASE
              WHEN am.pricing_unit IN ('token', 'video_token', 'hybrid', 'character')
              THEN am.thinking_output_unit_price * 1000000
              ELSE am.thinking_output_unit_price
            END,
            'image_unit_price', am.image_unit_price,
            'modality_prices', am.modality_prices,
            'pricing_tiers', am.pricing_tiers,
            'standard_price_snapshot', am.standard_price_snapshot,
            'headline_discount_bps', am.headline_discount_bps
          )
          ORDER BY am.public_model_name
        )
        FROM active_models am
      ),
      '{}'::jsonb
    )
  )
) AS pricing_snapshot_json;
"""


class PricingValidationError(ValueError):
    """Raised when pricing snapshot fails coverage, non-zero, or expression invariants."""


class PricingCoverageError(PricingValidationError):
    """Raised when one or more canonical models are missing from the pricing snapshot."""


class PricingAPIError(RuntimeError):
    """Raised when GET/PATCH /api/option/model_pricing fails."""

    def __init__(self, message: str, status_code: int | None = None, body: Any = None):
        super().__init__(message)
        self.status_code = status_code
        self.body = body


@dataclass
class ModelPricingPlan:
    model_name: str
    topology: str
    modality: str
    billing_expr: str
    plugin_billing_expr: dict[str, str]


def _to_decimal(value: Any, field_name: str, *, allow_zero: bool = False) -> Decimal:
    if isinstance(value, bool) or value is None:
        raise PricingValidationError(f"{field_name}: numeric price is required, got {value!r}")
    try:
        dec = Decimal(str(value))
    except (InvalidOperation, ValueError) as exc:
        raise PricingValidationError(f"{field_name}: invalid numeric value {value!r}") from exc
    if not dec.is_finite():
        raise PricingValidationError(f"{field_name}: price must be finite, got {value!r}")
    if allow_zero:
        if dec < 0:
            raise PricingValidationError(f"{field_name}: price must be >= 0, got {value!r}")
    else:
        if dec <= 0:
            raise PricingValidationError(f"{field_name}: price must be > 0, got {value!r}")
    return dec


def convert_to_usd(amount: Decimal, currency: str, fx_rate: Decimal) -> Decimal:
    """Convert CNY amount to USD via exact Decimal division, or pass USD straight through."""
    curr = currency.strip().upper()
    if curr == "USD":
        return amount
    if curr == "CNY":
        if fx_rate <= 0 or not fx_rate.is_finite():
            raise PricingValidationError(f"fx_rate must be finite and > 0, got {fx_rate}")
        return amount / fx_rate
    raise PricingValidationError(f"unsupported currency {currency!r} (expected CNY or USD)")


def format_price_decimal(value: Decimal) -> str:
    """Format a non-negative Decimal price cleanly without scientific notation."""
    if value < 0 or not value.is_finite():
        raise PricingValidationError(f"invalid formatted price: {value}")
    quantized = value.quantize(PRICE_QUANT, rounding=ROUND_HALF_UP)
    if value > 0 and quantized == 0:
        # Preserve tiny positive prices (e.g. sub-microdollar per token/image) with 9 digits.
        quantized = value.quantize(Decimal("0.000000001"), rounding=ROUND_HALF_UP)
    text = format(quantized, "f")
    if "." in text:
        text = text.rstrip("0").rstrip(".")
    return text or "0"


def _check_per_1m_sanity(
    amount: Decimal,
    currency: str,
    fx_rate: Decimal,
    field_name: str,
    *,
    allow_sub_milli: bool = False,
) -> None:
    """Reject likely unscaled per-token prices (< 0.001 CNY or < 0.0001 USD per 1M)."""
    if allow_sub_milli or amount == 0:
        return
    curr = currency.strip().upper()
    if curr == "CNY" and amount < MIN_PER_1M_CNY:
        raise PricingValidationError(
            f"{field_name}: per-1M price {amount} CNY is below sanity lower bound {MIN_PER_1M_CNY} CNY "
            "(likely an unscaled per-token unit_price; multiply by 1,000,000 or pass --allow-sub-milli)"
        )
    usd = convert_to_usd(amount, curr, fx_rate)
    if usd < MIN_PER_1M_USD:
        raise PricingValidationError(
            f"{field_name}: per-1M price {usd} USD (from {amount} {curr}) is below sanity lower bound "
            f"{MIN_PER_1M_USD} USD (likely an unscaled per-token unit_price; multiply by 1,000,000 or pass --allow-sub-milli)"
        )


def allowed_plugin_usage_keys(
    plugin_key: str,
    modality: str,
    model_meta: Mapping[str, Any],
    model_name: str = "",
) -> frozenset[str]:
    """Return exact allowed `u("<key>")` literal keys matching the plugin's actual `usageProfiles`."""
    canon = model_name.strip()
    lower = canon.lower()

    if plugin_key == "doubao":
        if modality == "image":
            keys = {"images_above_1_5k", "input_images"}
            if "doubao_has_lower_image_tier" in model_meta:
                has_lower = bool(model_meta["doubao_has_lower_image_tier"])
            else:
                has_lower = canon not in SEEDREAM_NO_LOWER_TIER_MODELS
            if has_lower:
                keys.add("images_up_to_1_5k")
            if "doubao_has_layer_decomposition" in model_meta:
                has_layers = bool(model_meta["doubao_has_layer_decomposition"])
            else:
                has_layers = canon in SEEDREAM_LAYERS_MODELS if canon else False
            if has_layers:
                keys.add("layer_decomposition")
            return frozenset(keys)
        keys = {"tokens", "resolution"}
        if "doubao_has_video_input" in model_meta:
            has_video_input = bool(model_meta["doubao_has_video_input"])
        else:
            has_video_input = not lower.startswith(SEEDANCE_NO_VIDEO_INPUT_PREFIXES)
        if has_video_input:
            keys.add("video_input")
        if "doubao_has_audio" in model_meta:
            has_audio = bool(model_meta["doubao_has_audio"])
        else:
            has_audio = lower.startswith(SEEDANCE_AUDIO_PREFIXES)
        if has_audio:
            keys.add("generate_audio")
        return frozenset(keys)
    if plugin_key == "hailuo":
        return frozenset({"seconds", "resolution", "input_images", "input_video_seconds"})
    if plugin_key == "alibaba":
        if modality == "image":
            if canon in ALIBABA_QWEN_IMAGE3_MODELS:
                return frozenset({"image_count", "output_image_type", "input_image_count"})
            if canon in ALIBABA_Z_IMAGE_MODELS:
                return frozenset({"image_count", "prompt_extend"})
            return frozenset({"image_count"})
        keys = {"seconds", "resolution"}
        if bool(model_meta.get("has_input_video_seconds")) or canon in ALIBABA_INPUT_VIDEO_MODELS:
            keys.add("input_video_seconds")
        if bool(model_meta.get("alibaba_has_audio")) or canon in ALIBABA_AUDIO_VIDEO_MODELS:
            keys.add("audio")
        return frozenset(keys)
    if plugin_key in ("linkmodel", "visionular"):
        if modality == "video":
            return frozenset({"seconds", "resolution"})
        return frozenset({"image_count", "quality"})
    if plugin_key == "qihu360-media":
        if modality == "image":
            return frozenset({"image_count", "quality"})
        return frozenset({"seconds", "resolution"})
    if plugin_key in ("shanhai-wan", "chemcloud-video"):
        return frozenset({"seconds", "resolution"})
    if plugin_key == "h100-cluster":
        if modality == "video":
            return frozenset({"seconds"})
        return frozenset({"count"})
    if plugin_key == "dashscope-extra":
        return frozenset({"count"})
    raise PricingValidationError(f"unknown task plugin key {plugin_key!r}")


def _strip_quoted_strings(expr: str) -> str:
    return re.sub(r'"(?:\\.|[^"\\])*"', '""', expr)


def validate_billing_expression(
    expr: str,
    *,
    is_task: bool,
    model_name: str,
    plugin_key: str | None = None,
    allowed_usage_keys: frozenset[str] | None = None,
) -> None:
    """Validate billing expression syntax and dual-mode invariants.

    - Relay expressions (`is_task=False`) MUST NOT call `u()`.
    - Task expressions (`is_task=True`) MUST call `u()`, MUST NOT call `fixed()`,
      MUST NOT reference bare chat variables (`p`, `c`, `len`, `image_count`, etc.),
      and every `u("<key>")` must belong to `allowed_usage_keys`.
    """
    if not isinstance(expr, str) or not expr.strip():
        raise PricingValidationError(f"model {model_name}: empty billing expression")

    depth = 0
    in_str = False
    escaped = False
    for ch in expr:
        if escaped:
            escaped = False
            continue
        if ch == "\\" and in_str:
            escaped = True
            continue
        if ch == '"':
            in_str = not in_str
            continue
        if not in_str:
            if ch == "(":
                depth += 1
            elif ch == ")":
                depth -= 1
                if depth < 0:
                    raise PricingValidationError(f"model {model_name}: unbalanced parentheses in {expr!r}")
    if in_str or depth != 0:
        raise PricingValidationError(f"model {model_name}: unbalanced quotes or parentheses in {expr!r}")

    if "tier(" not in expr:
        raise PricingValidationError(f"model {model_name}: billing expression must wrap leaves in tier(...): {expr!r}")

    stripped = _strip_quoted_strings(expr)
    uses_u = bool(re.search(r"\bu\s*\(", stripped))
    uses_fixed = bool(re.search(r"\bfixed\s*\(", stripped))

    # Extract identifier tokens outside string literals (excluding function names followed by `(`).
    bare_identifiers = set(re.findall(r"\b([A-Za-z_][A-Za-z0-9_]*)\b(?!\s*\()", stripped))
    used_chat_vars = bare_identifiers & CHAT_QUANTITY_VARS

    if not is_task:
        if uses_u:
            raise PricingValidationError(
                f"model {model_name}: Go Relay billing_expr MUST NOT use u(): {expr!r}"
            )
        return

    label = f"model {model_name} (plugin {plugin_key})" if plugin_key else f"model {model_name}"
    if not uses_u:
        raise PricingValidationError(f"{label}: task plugin expression MUST use u(...): {expr!r}")
    if uses_fixed:
        raise PricingValidationError(f"{label}: task plugin expression MUST NOT use fixed(): {expr!r}")
    if used_chat_vars:
        raise PricingValidationError(
            f"{label}: task plugin expression MUST NOT read chat variables {sorted(used_chat_vars)}: {expr!r}"
        )

    u_keys = re.findall(r'\bu\s*\(\s*"([^"]+)"\s*\)', expr)
    if not u_keys:
        raise PricingValidationError(f"{label}: u() must use literal string keys: {expr!r}")
    if allowed_usage_keys is not None:
        unknown = sorted(set(u_keys) - set(allowed_usage_keys))
        if unknown:
            raise PricingValidationError(
                f"{label}: expression references undeclared u() keys {unknown}; allowed={sorted(allowed_usage_keys)}"
            )


def _scale_per_unit_to_1m(value: Any, field_name: str, *, allow_zero: bool = True) -> Decimal:
    return _to_decimal(value, field_name, allow_zero=allow_zero) * PER_MILLION_SCALE


def _extract_scalar_price(raw_val: Any, keys: tuple[str, ...]) -> Any:
    if isinstance(raw_val, Mapping):
        for key in keys:
            if raw_val.get(key) is not None:
                return raw_val[key]
        return None
    return raw_val


def _adapt_pg_price_entry(
    model_name: str,
    model_meta: Mapping[str, Any],
    price_entry: Mapping[str, Any],
) -> dict[str, Any]:
    """Normalize raw DolphinLitePark PG export JSON into the canonical sync_pricing shape.

    Preserves clean normalized snapshots unchanged while natively adapting:
    - Raw PG `pricing_unit` modes (`character`, `video_token`, `video_second`, `hybrid`, `request`).
    - Raw PG per-single-token `*_unit_price` fields (multiplied by 1e6 ONLY for `*_unit_price` keys;
      unscaled `*_per_1m` mistakes are NOT auto-scaled so the sub-milli sanity guard rejects them!).
    - Raw PG `pricing_tiers` JSONB for token context bands (`0_32768`), video_second resolutions
      (`{"768P": {"platform_cny_per_sec": ...}}`), video_token resolutions
      (`{"720P": {"video_token_price_1m": ...}}`), and image quality/resolution tiers.
    - Raw PG `modality_prices` (`audio_input_unit_price` / `audio_output_unit_price` × 1e6).
    - `image_unit_price` fallbacks for `video_second`, `audio_second`, and `request` (`3d`, `document`).
    """
    entry: dict[str, Any] = dict(price_entry)
    modality = str(model_meta.get("modality") or "")
    task_plugins = set(model_meta.get("task_plugins") or [])
    ssot_unit = str(model_meta.get("pricing_unit") or "").strip().lower()
    raw_unit = str(entry.get("pricing_unit") or "").strip().lower()
    if not raw_unit and ssot_unit:
        raw_unit = ssot_unit
        entry["pricing_unit"] = ssot_unit
    elif raw_unit and ssot_unit and raw_unit != ssot_unit:
        compatible_aliases = {("character", "audio_char"), ("audio_char", "character")}
        is_hybrid_token = raw_unit == "hybrid" and ssot_unit == "token" and modality in ("text", "embedding", "rerank")
        if (raw_unit, ssot_unit) not in compatible_aliases and not is_hybrid_token:
            raise PricingValidationError(
                f"model {model_name}: snapshot pricing_unit {raw_unit!r} conflicts with SSOT pricing_unit {ssot_unit!r}"
            )

    # 1. Scale raw PG per-single-unit columns (`*_unit_price`) when `*_per_1m` is absent.
    if raw_unit in ("token", "video_token", "hybrid", "character"):
        unit_to_1m_pairs = (
            ("input_unit_price", "input_per_1m"),
            ("output_unit_price", "output_per_1m"),
            ("cached_input_unit_price", "cache_read_per_1m"),
            ("cached_write_unit_price", "cache_write_per_1m"),
        )
        for src_key, dst_key in unit_to_1m_pairs:
            if entry.get(dst_key) is None and entry.get(src_key) is not None:
                entry[dst_key] = _scale_per_unit_to_1m(entry[src_key], f"{model_name}.{src_key}", allow_zero=True)

    # 2. Adapt `modality_prices` (omni audio per-token rates -> per-1M).
    mod_prices = entry.get("modality_prices")
    if isinstance(mod_prices, Mapping):
        if entry.get("audio_input_per_1m") is None:
            if mod_prices.get("audio_input_per_1m") is not None:
                entry["audio_input_per_1m"] = mod_prices["audio_input_per_1m"]
            elif mod_prices.get("audio_input_price_1m") is not None:
                entry["audio_input_per_1m"] = mod_prices["audio_input_price_1m"]
            elif mod_prices.get("audio_input_unit_price") is not None:
                entry["audio_input_per_1m"] = _scale_per_unit_to_1m(
                    mod_prices["audio_input_unit_price"], f"{model_name}.modality_prices.audio_input_unit_price"
                )
        if entry.get("audio_output_per_1m") is None:
            if mod_prices.get("audio_output_per_1m") is not None:
                entry["audio_output_per_1m"] = mod_prices["audio_output_per_1m"]
            elif mod_prices.get("audio_output_price_1m") is not None:
                entry["audio_output_per_1m"] = mod_prices["audio_output_price_1m"]
            elif mod_prices.get("audio_output_unit_price") is not None:
                entry["audio_output_per_1m"] = _scale_per_unit_to_1m(
                    mod_prices["audio_output_unit_price"], f"{model_name}.modality_prices.audio_output_unit_price"
                )
        if modality == "video" and "hailuo" in task_plugins:
            if entry.get("input_image_price") is None:
                for img_key in ("input_image_price", "input_image_unit_price", "image_input_price", "image_unit_price", "input_image"):
                    if mod_prices.get(img_key) is not None:
                        img_val = _extract_scalar_price(
                            mod_prices[img_key], ("platform_cny_per_image", "cny_per_image", "unit_price", "price")
                        )
                        if img_val is not None:
                            entry["input_image_price"] = img_val
                            break
            if entry.get("input_video_per_second") is None:
                for vid_key in ("input_video_per_second", "input_video_price_per_sec", "input_video_unit_price", "video_input_per_second", "input_video"):
                    if mod_prices.get(vid_key) is not None:
                        vid_val = _extract_scalar_price(
                            mod_prices[vid_key], ("platform_cny_per_sec", "unit_price", "per_second", "price")
                        )
                        if vid_val is not None:
                            entry["input_video_per_second"] = vid_val
                            break

    # 3. Character TTS (`pricing_unit == "character"`).
    if raw_unit == "character" or (modality == "audio_tts" and raw_unit in ("", "character", "audio_char")):
        if raw_unit == "character":
            entry["pricing_unit"] = "audio_char"
        if (
            entry.get("per_1m_chars") is None
            and entry.get("per_10k_chars") is None
            and entry.get("unit_price") is None
            and entry.get("input_per_1m") is not None
        ):
            in_dec = _to_decimal(entry["input_per_1m"], f"{model_name}.input_per_1m", allow_zero=True)
            if in_dec > 0:
                entry["per_1m_chars"] = entry["input_per_1m"]

    # 4. Hybrid text/embedding/rerank relay mode -> token relay pricing.
    if raw_unit == "hybrid" and modality in ("text", "embedding", "rerank"):
        entry["pricing_unit"] = "token"

    # 5. Flat `image_unit_price` fallbacks for `audio_second`, `video_second`, and `request` (`3d`, `document`).
    img_unit = entry.get("image_unit_price")
    if img_unit is not None:
        if (modality == "audio_asr" and raw_unit != "token") or raw_unit == "audio_second":
            if entry.get("per_second") is None and entry.get("unit_price") is None:
                entry["per_second"] = img_unit
        elif modality == "video" and "doubao" not in task_plugins:
            if entry.get("per_second") is None and entry.get("unit_price") is None:
                entry["per_second"] = img_unit
        elif modality in ("3d", "document") or raw_unit == "request":
            if entry.get("unit_price") is None and entry.get("per_request") is None:
                entry["unit_price"] = img_unit

    # 6. Video token flat fallback (`output_per_1m` / `input_per_1m` -> `per_1m_tokens`).
    if modality == "video" and ("doubao" in task_plugins or raw_unit == "video_token"):
        if entry.get("per_1m_tokens") is None:
            for candidate_key in ("output_per_1m", "input_per_1m"):
                cand = entry.get(candidate_key)
                if cand is not None:
                    cand_dec = _to_decimal(cand, f"{model_name}.{candidate_key}", allow_zero=True)
                    if cand_dec > 0:
                        entry["per_1m_tokens"] = cand
                        break

    # 7. Adapt raw PG `pricing_tiers` JSONB.
    pricing_tiers = entry.get("pricing_tiers")
    if isinstance(pricing_tiers, Mapping) and pricing_tiers:
        if modality in ("text", "embedding", "rerank") and not entry.get("tiers"):
            parsed_bands: list[tuple[int, float, int | None, str, Mapping[str, Any]]] = []
            for key, band_val in pricing_tiers.items():
                key_str = str(key).strip()
                if key_str.lower() in NON_TIER_METADATA_KEYS or not isinstance(band_val, Mapping):
                    continue
                m = CONTEXT_TIER_KEY_RE.match(key_str)
                if not m:
                    continue
                min_tok = int(m.group(1))
                max_raw = m.group(2).lower()
                max_tok = None if max_raw in ("inf", "+", "max") else int(max_raw)
                sort_max = float("inf") if max_tok is None else float(max_tok)
                parsed_bands.append((min_tok, sort_max, max_tok, key_str, band_val))
            if parsed_bands:
                parsed_bands.sort(key=lambda item: (item[0], item[1]))
                adapted_tiers: list[dict[str, Any]] = []
                for _, _, max_tok, key_str, band_val in parsed_bands:
                    tier_obj: dict[str, Any] = {"name": f"ctx_{key_str}"}
                    if max_tok is not None:
                        tier_obj["max_len"] = max_tok

                    if band_val.get("input_per_1m") is not None:
                        tier_obj["input_per_1m"] = band_val["input_per_1m"]
                    elif band_val.get("input_price_1m") is not None:
                        tier_obj["input_per_1m"] = band_val["input_price_1m"]
                    elif band_val.get("input_unit_price") is not None:
                        tier_obj["input_per_1m"] = _scale_per_unit_to_1m(
                            band_val["input_unit_price"], f"{model_name}.pricing_tiers.{key_str}.input_unit_price"
                        )

                    if band_val.get("output_per_1m") is not None:
                        tier_obj["output_per_1m"] = band_val["output_per_1m"]
                    elif band_val.get("output_price_1m") is not None:
                        tier_obj["output_per_1m"] = band_val["output_price_1m"]
                    elif band_val.get("output_unit_price") is not None:
                        tier_obj["output_per_1m"] = _scale_per_unit_to_1m(
                            band_val["output_unit_price"], f"{model_name}.pricing_tiers.{key_str}.output_unit_price"
                        )
                    elif modality in ("embedding", "rerank"):
                        tier_obj["output_per_1m"] = 0

                    if band_val.get("cache_read_per_1m") is not None:
                        tier_obj["cache_read_per_1m"] = band_val["cache_read_per_1m"]
                    elif band_val.get("cached_input_price_1m") is not None:
                        tier_obj["cache_read_per_1m"] = band_val["cached_input_price_1m"]
                    elif band_val.get("cached_input_unit_price") is not None:
                        tier_obj["cache_read_per_1m"] = _scale_per_unit_to_1m(
                            band_val["cached_input_unit_price"],
                            f"{model_name}.pricing_tiers.{key_str}.cached_input_unit_price",
                        )

                    if band_val.get("cache_write_per_1m") is not None:
                        tier_obj["cache_write_per_1m"] = band_val["cache_write_per_1m"]
                    elif band_val.get("cached_write_price_1m") is not None:
                        tier_obj["cache_write_per_1m"] = band_val["cached_write_price_1m"]
                    elif band_val.get("cached_write_unit_price") is not None:
                        tier_obj["cache_write_per_1m"] = _scale_per_unit_to_1m(
                            band_val["cached_write_unit_price"],
                            f"{model_name}.pricing_tiers.{key_str}.cached_write_unit_price",
                        )

                    band_mod = band_val.get("modality_prices") if isinstance(band_val.get("modality_prices"), Mapping) else {}
                    for opt_key in ("cache_write_1h_per_1m", "cache_write_12h_per_1m"):
                        if band_val.get(opt_key) is not None:
                            tier_obj[opt_key] = band_val[opt_key]
                    for dst_key, p1m_alias, unit_alias in (
                        ("image_input_per_1m", "image_input_price_1m", "image_input_unit_price"),
                        ("audio_input_per_1m", "audio_input_price_1m", "audio_input_unit_price"),
                        ("audio_output_per_1m", "audio_output_price_1m", "audio_output_unit_price"),
                    ):
                        if band_val.get(dst_key) is not None:
                            tier_obj[dst_key] = band_val[dst_key]
                        elif band_val.get(p1m_alias) is not None:
                            tier_obj[dst_key] = band_val[p1m_alias]
                        elif band_val.get(unit_alias) is not None:
                            tier_obj[dst_key] = _scale_per_unit_to_1m(
                                band_val[unit_alias],
                                f"{model_name}.pricing_tiers.{key_str}.{unit_alias}",
                                allow_zero=True,
                            )
                        elif band_mod.get(dst_key) is not None:
                            tier_obj[dst_key] = band_mod[dst_key]
                        elif band_mod.get(p1m_alias) is not None:
                            tier_obj[dst_key] = band_mod[p1m_alias]
                        elif band_mod.get(unit_alias) is not None:
                            tier_obj[dst_key] = _scale_per_unit_to_1m(
                                band_mod[unit_alias],
                                f"{model_name}.pricing_tiers.{key_str}.modality_prices.{unit_alias}",
                                allow_zero=True,
                            )

                    for inherit_key in (
                        "cache_read_per_1m",
                        "cache_write_per_1m",
                        "cache_write_1h_per_1m",
                        "cache_write_12h_per_1m",
                        "image_input_per_1m",
                        "audio_input_per_1m",
                        "audio_output_per_1m",
                    ):
                        if tier_obj.get(inherit_key) is None and entry.get(inherit_key) is not None:
                            tier_obj[inherit_key] = entry[inherit_key]

                    adapted_tiers.append(tier_obj)
                entry["tiers"] = adapted_tiers

        elif modality == "video" and ("doubao" in task_plugins or raw_unit == "video_token"):
            if not entry.get("resolution_token_prices_per_1m"):
                res_tok: dict[str, Any] = {}
                res_vid_in: dict[str, Any] = {}
                for key, band_val in pricing_tiers.items():
                    key_str = str(key).strip()
                    if key_str.lower() in NON_TIER_METADATA_KEYS:
                        continue
                    res_lower = key_str.lower()
                    if isinstance(band_val, Mapping):
                        base_p = None
                        for k_cand in ("video_token_price_1m", "per_1m_tokens", "output_per_1m", "input_per_1m"):
                            if band_val.get(k_cand) is not None:
                                base_p = band_val[k_cand]
                                break
                        if base_p is None:
                            for k_unit in ("output_unit_price", "input_unit_price"):
                                if band_val.get(k_unit) is not None:
                                    base_p = _scale_per_unit_to_1m(
                                        band_val[k_unit], f"{model_name}.pricing_tiers.{key_str}.{k_unit}"
                                    )
                                    break
                        if base_p is not None:
                            res_tok[res_lower] = base_p
                        vid_p = band_val.get("video_token_price_1m_input_video")
                        if vid_p is not None:
                            res_vid_in[res_lower] = vid_p
                    elif band_val is not None and not isinstance(band_val, bool):
                        res_tok[res_lower] = band_val
                if res_tok:
                    entry["resolution_token_prices_per_1m"] = res_tok
                if res_vid_in and not entry.get("resolution_video_input_prices_per_1m"):
                    entry["resolution_video_input_prices_per_1m"] = res_vid_in

        elif modality == "video":
            hailuo_input_img_keys = ("input_image_price", "input_image_unit_price", "image_input_price", "input_image")
            hailuo_input_vid_keys = ("input_video_per_second", "input_video_price_per_sec", "input_video_unit_price", "video_input_per_second", "input_video")
            hailuo_extra_keys = frozenset(hailuo_input_img_keys + hailuo_input_vid_keys)
            res_sec: dict[str, Any] = {}
            for key, band_val in pricing_tiers.items():
                key_str = str(key).strip()
                key_lower = key_str.lower()
                if key_lower in NON_TIER_METADATA_KEYS:
                    continue
                if key_lower in hailuo_extra_keys:
                    if "hailuo" in task_plugins:
                        if key_lower in hailuo_input_img_keys and entry.get("input_image_price") is None:
                            img_val = _extract_scalar_price(
                                band_val, ("platform_cny_per_image", "cny_per_image", "unit_price", "price")
                            )
                            if img_val is not None:
                                entry["input_image_price"] = img_val
                        elif key_lower in hailuo_input_vid_keys and entry.get("input_video_per_second") is None:
                            vid_val = _extract_scalar_price(
                                band_val, ("platform_cny_per_sec", "unit_price", "per_second", "price")
                            )
                            if vid_val is not None:
                                entry["input_video_per_second"] = vid_val
                    continue
                if isinstance(band_val, Mapping) and "hailuo" in task_plugins:
                    if entry.get("input_image_price") is None:
                        for img_key in hailuo_input_img_keys:
                            if band_val.get(img_key) is not None:
                                img_val = _extract_scalar_price(
                                    band_val[img_key], ("platform_cny_per_image", "cny_per_image", "unit_price", "price")
                                )
                                if img_val is not None:
                                    entry["input_image_price"] = img_val
                                    break
                    if entry.get("input_video_per_second") is None:
                        for vid_key in hailuo_input_vid_keys:
                            if band_val.get(vid_key) is not None:
                                vid_val = _extract_scalar_price(
                                    band_val[vid_key], ("platform_cny_per_sec", "unit_price", "per_second", "price")
                                )
                                if vid_val is not None:
                                    entry["input_video_per_second"] = vid_val
                                    break
                if not entry.get("resolution_prices"):
                    val = _extract_scalar_price(band_val, ("platform_cny_per_sec", "unit_price", "per_second", "price"))
                    if val is not None:
                        res_sec[key_str] = val
            if res_sec and not entry.get("resolution_prices"):
                entry["resolution_prices"] = res_sec

        elif modality == "image":
            img_tiers: dict[str, Any] = {}
            for key, band_val in pricing_tiers.items():
                key_str = str(key).strip()
                if key_str.lower() in NON_TIER_METADATA_KEYS:
                    continue
                val = _extract_scalar_price(
                    band_val, ("platform_cny_per_image", "cny_per_image", "unit_price", "price")
                )
                if val is not None:
                    img_tiers[key_str] = val
            if img_tiers:
                upper_map = {k.upper(): v for k, v in img_tiers.items()}
                if not entry.get("quality_prices"):
                    q_prices = {q: upper_map[q] for q in UNIFIED_IMAGE_QUALITIES if q in upper_map}
                    if q_prices:
                        entry["quality_prices"] = q_prices
                if "doubao" in task_plugins:
                    if entry.get("unit_price_up_to_1_5k") is None:
                        for low_key in ("UP_TO_1_5K", "1.5K", "1K"):
                            if low_key in upper_map:
                                entry["unit_price_up_to_1_5k"] = upper_map[low_key]
                                break
                    if entry.get("unit_price_above_1_5k") is None:
                        for high_key in ("ABOVE_1_5K", "2K", "4K"):
                            if high_key in upper_map:
                                entry["unit_price_above_1_5k"] = upper_map[high_key]
                                break

    return entry


def _build_token_leaf_terms(
    tier_cfg: Mapping[str, Any],
    currency: str,
    fx_rate: Decimal,
    model_name: str,
    *,
    allow_zero_output: bool = False,
    allow_sub_milli: bool = False,
) -> str:
    in_raw = tier_cfg.get("input_per_1m")
    out_raw = tier_cfg.get("output_per_1m", 0)

    in_dec = _to_decimal(in_raw, f"{model_name}.input_per_1m", allow_zero=True)
    out_dec = _to_decimal(out_raw, f"{model_name}.output_per_1m", allow_zero=True)
    _check_per_1m_sanity(in_dec, currency, fx_rate, f"{model_name}.input_per_1m", allow_sub_milli=allow_sub_milli)
    _check_per_1m_sanity(out_dec, currency, fx_rate, f"{model_name}.output_per_1m", allow_sub_milli=allow_sub_milli)

    in_usd = convert_to_usd(in_dec, currency, fx_rate)
    out_usd = convert_to_usd(out_dec, currency, fx_rate)

    if allow_zero_output:
        if in_usd <= 0:
            raise PricingValidationError(f"model {model_name}: input_per_1m must be > 0 for input-only token model")
    else:
        if in_usd <= 0 or out_usd <= 0:
            raise PricingValidationError(
                f"model {model_name}: both input_per_1m and output_per_1m must be > 0 (got in={in_raw!r}, out={out_raw!r})"
            )

    terms = [f"p * {format_price_decimal(in_usd)}"]
    if out_usd > 0 or not allow_zero_output:
        terms.append(f"c * {format_price_decimal(out_usd)}")

    optional_fields = (
        ("cache_read_per_1m", "cr"),
        ("cache_write_per_1m", "cc"),
        ("cache_write_1h_per_1m", "cc1h"),
        ("cache_write_12h_per_1m", "cc12h"),
        ("image_input_per_1m", "img"),
        ("audio_input_per_1m", "ai"),
        ("audio_output_per_1m", "ao"),
    )
    seen_vars: set[str] = set()
    for field_key, var_name in optional_fields:
        if var_name in seen_vars:
            continue
        raw_val = tier_cfg.get(field_key)
        if raw_val is None:
            continue
        val_dec = _to_decimal(raw_val, f"{model_name}.{field_key}", allow_zero=True)
        if val_dec == 0:
            continue
        _check_per_1m_sanity(
            val_dec, currency, fx_rate, f"{model_name}.{field_key}", allow_sub_milli=allow_sub_milli
        )
        val_usd = convert_to_usd(val_dec, currency, fx_rate)
        terms.append(f"{var_name} * {format_price_decimal(val_usd)}")
        seen_vars.add(var_name)

    return " + ".join(terms)


def build_relay_expression(
    model_name: str,
    model_meta: Mapping[str, Any],
    price_entry: Mapping[str, Any],
    default_currency: str,
    fx_rate: Decimal,
    *,
    allow_sub_milli: bool = False,
) -> str:
    """Build Go Relay / ProviderPlugin `meta.relay` billing_expr (NEVER `u()`)."""
    entry = _adapt_pg_price_entry(model_name, model_meta, price_entry)
    currency = str(entry.get("currency") or default_currency or "CNY")
    modality = str(model_meta.get("modality") or "text")
    pricing_unit = str(entry.get("pricing_unit") or "").strip().lower()

    if not pricing_unit:
        if modality == "image":
            pricing_unit = "image"
        elif modality == "audio_tts":
            pricing_unit = "audio_char"
        elif modality == "audio_asr":
            pricing_unit = "audio_second"
        else:
            pricing_unit = "token"

    if pricing_unit == "token":
        tiers = entry.get("tiers")
        allow_zero_out = modality in ("embedding", "rerank")
        if isinstance(tiers, list) and tiers:
            # Build chained ternary over `len <= max_len`.
            expr_parts: list[str] = []
            for idx, tier_cfg in enumerate(tiers):
                t_name = str(tier_cfg.get("name") or f"tier_{idx + 1}")
                leaf = (
                    f'tier("{t_name}", '
                    f"{_build_token_leaf_terms(tier_cfg, currency, fx_rate, model_name, allow_zero_output=allow_zero_out, allow_sub_milli=allow_sub_milli)})"
                )
                max_len = tier_cfg.get("max_len")
                if idx < len(tiers) - 1:
                    if max_len is None or int(max_len) <= 0:
                        raise PricingValidationError(
                            f"model {model_name}: non-final tier {t_name!r} requires positive max_len"
                        )
                    expr_parts.append(f"len <= {int(max_len)} ? {leaf} : ")
                else:
                    expr_parts.append(leaf)
            expr = "".join(expr_parts)
        else:
            terms = _build_token_leaf_terms(
                entry,
                currency,
                fx_rate,
                model_name,
                allow_zero_output=allow_zero_out,
                allow_sub_milli=allow_sub_milli,
            )
            expr = f'tier("base", {terms})'
    elif pricing_unit == "image":
        quality_prices = entry.get("quality_prices")
        if isinstance(quality_prices, Mapping) and quality_prices:
            priced_tiers = [
                (
                    str(q_label),
                    convert_to_usd(
                        _to_decimal(q_price, f"{model_name}.quality_prices.{q_label}"),
                        currency,
                        fx_rate,
                    ),
                )
                for q_label, q_price in quality_prices.items()
            ]
            priced_tiers.sort(key=lambda item: (item[1], item[0]))
            parts: list[str] = []
            for idx, (q_label, usd) in enumerate(priced_tiers):
                leaf = f'tier("{q_label}", fixed({format_price_decimal(usd)}))'
                if idx < len(priced_tiers) - 1:
                    parts.append(f'param("quality") == "{q_label}" ? {leaf} : ')
                else:
                    parts.append(leaf)
            expr = f"({''.join(parts)}) * image_count"
        else:
            raw_unit = entry.get("unit_price", entry.get("image_unit_price"))
            usd = convert_to_usd(_to_decimal(raw_unit, f"{model_name}.unit_price"), currency, fx_rate)
            expr = f'tier("image", fixed({format_price_decimal(usd)})) * image_count'
    elif pricing_unit == "audio_char":
        # OpenaiTTSHandler sets `p` = input characters and `c`/`ao` = response audio duration.
        # Character-billed TTS MUST ONLY reference `p` to avoid double-billing!
        if entry.get("per_1m_chars") is not None:
            per_1m = _to_decimal(entry["per_1m_chars"], f"{model_name}.per_1m_chars")
            _check_per_1m_sanity(
                per_1m, currency, fx_rate, f"{model_name}.per_1m_chars", allow_sub_milli=allow_sub_milli
            )
        elif entry.get("per_10k_chars") is not None:
            per_1m = _to_decimal(entry["per_10k_chars"], f"{model_name}.per_10k_chars") * Decimal("100")
            _check_per_1m_sanity(
                per_1m, currency, fx_rate, f"{model_name}.per_10k_chars", allow_sub_milli=allow_sub_milli
            )
        elif entry.get("unit_price") is not None:
            per_1m = _to_decimal(entry["unit_price"], f"{model_name}.unit_price")
            _check_per_1m_sanity(
                per_1m, currency, fx_rate, f"{model_name}.unit_price", allow_sub_milli=allow_sub_milli
            )
        else:
            raise PricingValidationError(
                f"model {model_name}: audio_char requires per_1m_chars, per_10k_chars, input_per_1m, or unit_price"
            )
        usd_per_1m = convert_to_usd(per_1m, currency, fx_rate)
        expr = f'tier("base", p * {format_price_decimal(usd_per_1m)})'
    elif pricing_unit == "audio_second":
        # OpenaiSTTHandler scales duration to tokens via ceil(seconds)/60*1000 => 1M tokens = 60,000s.
        raw_sec = entry.get("per_second", entry.get("unit_price", entry.get("image_unit_price")))
        usd_per_sec = convert_to_usd(_to_decimal(raw_sec, f"{model_name}.per_second"), currency, fx_rate)
        usd_per_1m = usd_per_sec * ASR_SECONDS_PER_MILLION_TOKENS
        expr = f'tier("base", p * {format_price_decimal(usd_per_1m)})'
    elif pricing_unit == "request":
        raw_req = entry.get("unit_price", entry.get("per_request", entry.get("image_unit_price")))
        usd = convert_to_usd(_to_decimal(raw_req, f"{model_name}.unit_price"), currency, fx_rate)
        expr = f'tier("request", fixed({format_price_decimal(usd)}))'
    else:
        raise PricingValidationError(f"model {model_name}: unsupported relay pricing_unit {pricing_unit!r}")

    validate_billing_expression(expr, is_task=False, model_name=model_name)
    return expr


_RESOLUTION_TOKEN_RE = re.compile(r"^(\d+(?:\.\d+)?)(p|k)$", re.IGNORECASE)


def _resolution_sort_key(res: str) -> tuple[float, str]:
    """Sort video resolutions ascending (e.g. 480P < 720P < 768P < 1080P < 2K < 4K) so fallback is highest."""
    text = str(res).strip().lower()
    m = _RESOLUTION_TOKEN_RE.match(text)
    if m:
        val = float(m.group(1))
        unit = m.group(2).lower()
        return (val * 1000.0 if unit == "k" else val, text)
    return (float("inf"), text)


def _build_resolution_video_expr(
    price_entry: Mapping[str, Any],
    currency: str,
    fx_rate: Decimal,
    model_name: str,
    *,
    allowed_resolutions: list[str] | None = None,
    quantity_expr: str = 'u("seconds")',
    extra_suffix: str = "",
) -> str:
    res_prices = price_entry.get("resolution_prices")
    if isinstance(res_prices, Mapping) and res_prices:
        filtered: list[tuple[str, Any]] = []
        seen_res: set[str] = set()
        if allowed_resolutions:
            lower_to_canonical = {r.lower(): r for r in allowed_resolutions}
            for r_key, r_val in res_prices.items():
                canon_r = lower_to_canonical.get(str(r_key).lower())
                if canon_r and canon_r not in seen_res:
                    seen_res.add(canon_r)
                    filtered.append((canon_r, r_val))
        else:
            for k, v in res_prices.items():
                canon_r = str(k)
                if canon_r not in seen_res:
                    seen_res.add(canon_r)
                    filtered.append((canon_r, v))
        if not filtered:
            raise PricingValidationError(
                f"model {model_name}: resolution_prices has no overlap with allowed resolutions {allowed_resolutions}"
            )
        filtered.sort(key=lambda item: _resolution_sort_key(item[0]))
        parts: list[str] = []
        for idx, (res_label, raw_p) in enumerate(filtered):
            usd = convert_to_usd(_to_decimal(raw_p, f"{model_name}.resolution_prices.{res_label}"), currency, fx_rate)
            body = f"{quantity_expr} * {format_price_decimal(usd)}{extra_suffix}"
            leaf = f'tier("{res_label}", {body})'
            if idx < len(filtered) - 1:
                parts.append(f'u("resolution") == "{res_label}" ? {leaf} : ')
            else:
                parts.append(leaf)
        return "".join(parts)

    raw_sec = price_entry.get("per_second", price_entry.get("unit_price", price_entry.get("image_unit_price")))
    usd_sec = convert_to_usd(_to_decimal(raw_sec, f"{model_name}.per_second"), currency, fx_rate)
    return f'tier("base", {quantity_expr} * {format_price_decimal(usd_sec)}{extra_suffix})'


def build_task_plugin_expression(
    model_name: str,
    plugin_key: str,
    model_meta: Mapping[str, Any],
    price_entry: Mapping[str, Any],
    default_currency: str,
    fx_rate: Decimal,
    *,
    allow_sub_milli: bool = False,
) -> str:
    """Build a direct-USD task usage expression (`u(...)`, NEVER `fixed()`) for one plugin."""
    entry = _adapt_pg_price_entry(model_name, model_meta, price_entry)
    currency = str(entry.get("currency") or default_currency or "CNY")
    modality = str(model_meta.get("modality") or "video")
    allowed_keys = allowed_plugin_usage_keys(plugin_key, modality, model_meta, model_name=model_name)

    # Optional explicit plugin override in snapshot (still strictly validated!).
    plugin_overrides = entry.get("plugin_overrides")
    if isinstance(plugin_overrides, Mapping) and plugin_key in plugin_overrides:
        override_val = plugin_overrides[plugin_key]
        if isinstance(override_val, str):
            validate_billing_expression(
                override_val,
                is_task=True,
                model_name=model_name,
                plugin_key=plugin_key,
                allowed_usage_keys=allowed_keys,
            )
            return override_val
        if isinstance(override_val, Mapping):
            entry = _adapt_pg_price_entry(model_name, model_meta, {**entry, **override_val})
            currency = str(entry.get("currency") or default_currency or "CNY")

    if plugin_key == "doubao" and modality == "image":
        has_lower = "images_up_to_1_5k" in allowed_keys
        high_raw = entry.get(
            "unit_price_above_1_5k",
            entry.get("unit_price", entry.get("image_unit_price")),
        )
        high_usd = convert_to_usd(_to_decimal(high_raw, f"{model_name}.unit_price"), currency, fx_rate)
        terms: list[str] = []
        if has_lower:
            low_raw = entry.get("unit_price_up_to_1_5k", high_raw)
            low_usd = convert_to_usd(_to_decimal(low_raw, f"{model_name}.unit_price_up_to_1_5k"), currency, fx_rate)
            terms.append(f'u("images_up_to_1_5k") * {format_price_decimal(low_usd)}')
        terms.append(f'u("images_above_1_5k") * {format_price_decimal(high_usd)}')
        if entry.get("input_image_price") is not None:
            in_img_dec = _to_decimal(entry["input_image_price"], f"{model_name}.input_image_price", allow_zero=True)
            if in_img_dec > 0:
                in_img_usd = convert_to_usd(in_img_dec, currency, fx_rate)
                terms.append(f'u("input_images") * {format_price_decimal(in_img_usd)}')
        expr = f'tier("base", {" + ".join(terms)})'

    elif plugin_key == "doubao" and modality == "video":
        # Seedance upstream token overlay: `u("tokens") * <usd_per_1m> / 1000000` (returns direct USD).
        # `doubao/plugin.js` declares lowercase resolutions ("480p"/"720p"/"1080p"/"4k").
        allowed_res = [
            str(r).strip().lower()
            for r in (model_meta.get("resolutions") or SEEDANCE_PROFILE_RESOLUTIONS.get(model_name) or [])
        ]
        res_token_prices = entry.get("resolution_token_prices_per_1m")
        res_vid_in_prices = entry.get("resolution_video_input_prices_per_1m")
        if isinstance(res_token_prices, Mapping) and res_token_prices:
            normalized_res: list[tuple[str, Any]] = []
            seen_res: set[str] = set()
            for raw_label, raw_p in res_token_prices.items():
                res_label = str(raw_label).strip().lower()
                if allowed_res and res_label not in allowed_res:
                    continue
                if res_label in seen_res:
                    continue
                seen_res.add(res_label)
                normalized_res.append((res_label, raw_p))
            if not normalized_res:
                raise PricingValidationError(
                    f"model {model_name}: resolution_token_prices_per_1m has no overlap with allowed resolutions {allowed_res}"
                )
            normalized_res.sort(key=lambda item: _resolution_sort_key(item[0]))

            vid_in_map: dict[str, Any] = {}
            if "video_input" in allowed_keys and isinstance(res_vid_in_prices, Mapping):
                for rk, rv in res_vid_in_prices.items():
                    vid_in_map[str(rk).strip().lower()] = rv

            branches: list[tuple[str | None, str]] = []
            for idx, (res_label, raw_p) in enumerate(normalized_res):
                p_dec = _to_decimal(raw_p, f"{model_name}.resolution_token_prices_per_1m.{res_label}")
                _check_per_1m_sanity(
                    p_dec,
                    currency,
                    fx_rate,
                    f"{model_name}.resolution_token_prices_per_1m.{res_label}",
                    allow_sub_milli=allow_sub_milli,
                )
                usd_1m = convert_to_usd(p_dec, currency, fx_rate)
                is_last_res = idx == len(normalized_res) - 1

                if res_label in vid_in_map and vid_in_map[res_label] is not None:
                    vp_dec = _to_decimal(
                        vid_in_map[res_label],
                        f"{model_name}.resolution_video_input_prices_per_1m.{res_label}",
                    )
                    _check_per_1m_sanity(
                        vp_dec,
                        currency,
                        fx_rate,
                        f"{model_name}.resolution_video_input_prices_per_1m.{res_label}",
                        allow_sub_milli=allow_sub_milli,
                    )
                    vid_usd_1m = convert_to_usd(vp_dec, currency, fx_rate)
                    vid_leaf = f'tier("{res_label}_video_input", u("tokens") * {format_price_decimal(vid_usd_1m)} / 1000000)'
                    cond = (
                        'u("video_input") == "video"'
                        if is_last_res
                        else f'u("resolution") == "{res_label}" && u("video_input") == "video"'
                    )
                    branches.append((cond, vid_leaf))

                std_leaf = f'tier("{res_label}", u("tokens") * {format_price_decimal(usd_1m)} / 1000000)'
                branches.append((None if is_last_res else f'u("resolution") == "{res_label}"', std_leaf))

            parts: list[str] = []
            for idx, (cond, leaf) in enumerate(branches):
                if cond is not None and idx < len(branches) - 1:
                    parts.append(f"{cond} ? {leaf} : ")
                else:
                    parts.append(leaf)
            expr = "".join(parts)
        else:
            raw_1m = entry.get("per_1m_tokens")
            if raw_1m is None:
                raw_1m = entry.get("output_per_1m")
            if raw_1m is None:
                raw_1m = entry.get("input_per_1m", entry.get("unit_price"))
            base_dec = _to_decimal(raw_1m, f"{model_name}.per_1m_tokens")
            _check_per_1m_sanity(
                base_dec, currency, fx_rate, f"{model_name}.per_1m_tokens", allow_sub_milli=allow_sub_milli
            )
            usd_1m = convert_to_usd(base_dec, currency, fx_rate)
            vid_in_raw = entry.get("video_input_per_1m_tokens")
            if vid_in_raw is not None and "video_input" in allowed_keys:
                vid_dec = _to_decimal(vid_in_raw, f"{model_name}.video_input_per_1m_tokens")
                _check_per_1m_sanity(
                    vid_dec,
                    currency,
                    fx_rate,
                    f"{model_name}.video_input_per_1m_tokens",
                    allow_sub_milli=allow_sub_milli,
                )
                vid_usd_1m = convert_to_usd(vid_dec, currency, fx_rate)
                expr = (
                    f'u("video_input") == "video" '
                    f'? tier("video_input", u("tokens") * {format_price_decimal(vid_usd_1m)} / 1000000) '
                    f': tier("base", u("tokens") * {format_price_decimal(usd_1m)} / 1000000)'
                )
            else:
                expr = f'tier("base", u("tokens") * {format_price_decimal(usd_1m)} / 1000000)'

    elif modality == "image":
        # linkmodel / visionular / qihu360-media / alibaba image
        quality_prices = entry.get("quality_prices")
        if isinstance(quality_prices, Mapping) and quality_prices and "quality" in allowed_keys:
            normalized_q: dict[str, Any] = {}
            for raw_q, q_raw in quality_prices.items():
                q_up = str(raw_q).strip().upper()
                if q_up not in UNIFIED_IMAGE_QUALITIES:
                    raise PricingValidationError(
                        f"model {model_name} (plugin {plugin_key}): invalid quality key {raw_q!r}; "
                        f"expected subset of {list(UNIFIED_IMAGE_QUALITIES)}"
                    )
                normalized_q[q_up] = q_raw
            ordered = [(q, normalized_q[q]) for q in UNIFIED_IMAGE_QUALITIES if q in normalized_q]
            parts = []
            for idx, (q_label, q_raw) in enumerate(ordered):
                usd = convert_to_usd(_to_decimal(q_raw, f"{model_name}.quality_prices.{q_label}"), currency, fx_rate)
                leaf = f'tier("{q_label}", u("image_count") * {format_price_decimal(usd)})'
                if idx < len(ordered) - 1:
                    parts.append(f'u("quality") == "{q_label}" ? {leaf} : ')
                else:
                    parts.append(leaf)
            expr = "".join(parts)
        elif (
            "quality" in allowed_keys
            and entry.get("unit_price_up_to_1_5k") is not None
            and entry.get("unit_price_above_1_5k") is not None
        ):
            # Shared doubao-seedream-5.0-pro / 5.5 on qihu360-media: map <=1.5K tier to quality=="1K",
            # and >1.5K tier to 2K/4K fallback without requiring a duplicate `unit_price`.
            low_usd = convert_to_usd(
                _to_decimal(entry["unit_price_up_to_1_5k"], f"{model_name}.unit_price_up_to_1_5k"),
                currency,
                fx_rate,
            )
            high_usd = convert_to_usd(
                _to_decimal(entry["unit_price_above_1_5k"], f"{model_name}.unit_price_above_1_5k"),
                currency,
                fx_rate,
            )
            expr = (
                f'u("quality") == "1K" '
                f'? tier("1K", u("image_count") * {format_price_decimal(low_usd)}) '
                f': tier("above_1_5k", u("image_count") * {format_price_decimal(high_usd)})'
            )
        else:
            raw_unit = entry.get(
                "unit_price",
                entry.get(
                    "image_unit_price",
                    entry.get("unit_price_above_1_5k", entry.get("unit_price_up_to_1_5k")),
                ),
            )
            usd = convert_to_usd(_to_decimal(raw_unit, f"{model_name}.unit_price"), currency, fx_rate)
            expr = f'tier("base", u("image_count") * {format_price_decimal(usd)})'

    elif modality == "video":
        extra_terms: list[str] = []
        quantity_expr = 'u("seconds")'
        if plugin_key == "alibaba" and "input_video_seconds" in allowed_keys:
            # happywan-prime bills output seconds + 0.6x input video seconds (DolphinLitePark parity).
            quantity_expr = '(u("seconds") + u("input_video_seconds") * 0.6)'
        if plugin_key == "hailuo":
            if entry.get("input_image_price") is not None:
                in_img = _to_decimal(entry["input_image_price"], f"{model_name}.input_image_price", allow_zero=True)
                if in_img > 0:
                    extra_terms.append(
                        f'u("input_images") * {format_price_decimal(convert_to_usd(in_img, currency, fx_rate))}'
                    )
            if entry.get("input_video_per_second") is not None:
                in_vid = _to_decimal(
                    entry["input_video_per_second"], f"{model_name}.input_video_per_second", allow_zero=True
                )
                if in_vid > 0:
                    extra_terms.append(
                        f'u("input_video_seconds") * {format_price_decimal(convert_to_usd(in_vid, currency, fx_rate))}'
                    )
        extra_suffix = (" + " + " + ".join(extra_terms)) if extra_terms else ""
        if "resolution" in allowed_keys:
            expr = _build_resolution_video_expr(
                entry,
                currency,
                fx_rate,
                model_name,
                allowed_resolutions=model_meta.get("resolutions"),
                quantity_expr=quantity_expr,
                extra_suffix=extra_suffix,
            )
        else:
            raw_sec = entry.get("per_second", entry.get("unit_price", entry.get("image_unit_price")))
            usd_sec = convert_to_usd(_to_decimal(raw_sec, f"{model_name}.per_second"), currency, fx_rate)
            expr = f'tier("base", {quantity_expr} * {format_price_decimal(usd_sec)})'

    elif modality in ("3d", "document"):
        raw_unit = entry.get("unit_price", entry.get("per_request", entry.get("image_unit_price")))
        usd = convert_to_usd(_to_decimal(raw_unit, f"{model_name}.unit_price"), currency, fx_rate)
        expr = f'tier("base", u("count") * {format_price_decimal(usd)})'
    else:
        raise PricingValidationError(
            f"model {model_name} (plugin {plugin_key}): unsupported task modality {modality!r}"
        )

    validate_billing_expression(
        expr,
        is_task=True,
        model_name=model_name,
        plugin_key=plugin_key,
        allowed_usage_keys=allowed_keys,
    )
    return expr


def load_pricing_snapshot(snapshot_path: Path | str) -> dict[str, Any]:
    """Load standard pricing JSON snapshot (rejects stale Markdown files like 价格.md)."""
    path = Path(snapshot_path)
    if path.suffix.lower() in (".md", ".markdown"):
        raise PricingValidationError(
            f"refusing to read stale Markdown file {path.name!r}; export a live JSON snapshot via --export-sql"
        )
    with path.open("r", encoding="utf-8") as fh:
        data = json.load(fh)
    if not isinstance(data, dict):
        raise PricingValidationError("pricing snapshot JSON root must be an object")
    return data


_ALIAS_COMPARE_IGNORED_KEYS = frozenset(
    {"model_name", "public_model_name", "plan_code", "standard_price_snapshot", "headline_discount_bps"}
)


def _canonicalize_for_alias_diff(value: Any) -> Any:
    if isinstance(value, Mapping):
        return {
            str(k): _canonicalize_for_alias_diff(v)
            for k, v in sorted(value.items(), key=lambda kv: str(kv[0]))
            if str(k) not in _ALIAS_COMPARE_IGNORED_KEYS
        }
    if isinstance(value, list):
        return [_canonicalize_for_alias_diff(item) for item in value]
    if isinstance(value, bool) or value is None:
        return value
    if isinstance(value, (int, float, Decimal)):
        try:
            d = Decimal(str(value)).normalize()
            return format(d, "f")
        except InvalidOperation:
            return str(value)
    if isinstance(value, str):
        stripped = value.strip()
        try:
            d = Decimal(stripped).normalize()
            if d.is_finite():
                return format(d, "f")
        except InvalidOperation:
            pass
        return stripped
    return value


def _index_snapshot_models(
    snapshot: Mapping[str, Any],
    ssot_models: Mapping[str, Mapping[str, Any]],
) -> tuple[str, dict[str, Mapping[str, Any]], list[str]]:
    default_currency = str(snapshot.get("currency") or "CNY")
    raw_models = snapshot.get("models")
    if isinstance(raw_models, list):
        entries_map: dict[str, Mapping[str, Any]] = {}
        for item in raw_models:
            if not isinstance(item, Mapping):
                raise PricingValidationError("pricing snapshot models list entries must be objects")
            key = str(item.get("model_name") or item.get("public_model_name") or "").strip()
            if not key:
                raise PricingValidationError("pricing snapshot entry missing model_name / public_model_name")
            entries_map[key] = item
    elif isinstance(raw_models, Mapping):
        entries_map = {str(k).strip(): v for k, v in raw_models.items() if isinstance(v, Mapping)}
    else:
        raise PricingValidationError("pricing snapshot must contain a 'models' object or list")

    # Map canonical name, declared legacy `lf/*` aliases, or `lf/<canonical>` to the snapshot entry.
    # Warn loudly when multiple aliases for the same canonical model carry different prices.
    indexed: dict[str, Mapping[str, Any]] = {}
    warnings: list[str] = []
    for canon_name, meta in ssot_models.items():
        candidate_keys: list[str] = [canon_name]
        for legacy_name in meta.get("legacy_lf_names") or []:
            if legacy_name not in candidate_keys:
                candidate_keys.append(legacy_name)
        lf_default = f"lf/{canon_name}"
        if lf_default not in candidate_keys:
            candidate_keys.append(lf_default)

        matched_pairs: list[tuple[str, Mapping[str, Any]]] = [
            (cand, entries_map[cand]) for cand in candidate_keys if cand in entries_map
        ]
        if not matched_pairs:
            continue

        chosen_key, chosen_entry = matched_pairs[0]
        indexed[canon_name] = chosen_entry

        if len(matched_pairs) > 1:
            chosen_fp = _canonicalize_for_alias_diff(chosen_entry)
            differing = [
                other_key
                for other_key, other_entry in matched_pairs[1:]
                if _canonicalize_for_alias_diff(other_entry) != chosen_fp
            ]
            if differing:
                warnings.append(
                    f"model {canon_name!r}: merged snapshot aliases {differing} carry different prices from "
                    f"selected key {chosen_key!r}; using {chosen_key!r}"
                )

    return default_currency, indexed, warnings


def resolve_effective_fx_rate(
    snapshot: Mapping[str, Any],
    fx_rate: Decimal | float | str | None = None,
) -> Decimal:
    """Resolve FX rate: explicit `--fx-rate` > snapshot top-level `fx_usd_cny` > DEFAULT_FX_RATE (7.3)."""
    if fx_rate is not None:
        return _to_decimal(fx_rate, "fx_rate")
    snap_fx = snapshot.get("fx_usd_cny")
    if snap_fx is not None:
        return _to_decimal(snap_fx, "snapshot.fx_usd_cny")
    return DEFAULT_FX_RATE


def build_pricing_plans(
    ssot: Mapping[str, Any],
    snapshot: Mapping[str, Any],
    *,
    fx_rate: Decimal | float | str | None = None,
    model_filter: set[str] | None = None,
    allow_sub_milli: bool = False,
    warnings_out: list[str] | None = None,
) -> list[ModelPricingPlan]:
    """Build and fail-fast validate pricing expressions for SSOT canonical models."""
    fx_dec = resolve_effective_fx_rate(snapshot, fx_rate)
    ssot_models = ssot.get("models")
    if not isinstance(ssot_models, Mapping) or not ssot_models:
        raise PricingValidationError("SSOT must contain a non-empty 'models' mapping")

    if model_filter:
        unknown_models = sorted(set(model_filter) - set(ssot_models.keys()))
        if unknown_models:
            raise PricingValidationError(f"--model filter contains unknown canonical model(s): {unknown_models}")
        target_models: Mapping[str, Mapping[str, Any]] = {
            k: v for k, v in ssot_models.items() if k in model_filter
        }
    else:
        target_models = ssot_models

    default_currency, indexed, alias_warnings = _index_snapshot_models(snapshot, target_models)
    for warn in alias_warnings:
        print(f"WARNING: {warn}", file=sys.stderr)
        if warnings_out is not None:
            warnings_out.append(warn)

    # Hard gate: 100% coverage fail-fast over all target models.
    missing = sorted(set(target_models.keys()) - set(indexed.keys()))
    if missing:
        raise PricingCoverageError(
            f"pricing snapshot missing {len(missing)} canonical model(s) (100% coverage required): {missing}"
        )

    plans: list[ModelPricingPlan] = []
    for model_name in sorted(target_models.keys()):
        meta = target_models[model_name]
        price_entry = indexed[model_name]
        topology = str(meta.get("topology") or "")
        modality = str(meta.get("modality") or "")

        if topology == "relay":
            expr = build_relay_expression(
                model_name,
                meta,
                price_entry,
                default_currency,
                fx_dec,
                allow_sub_milli=allow_sub_milli,
            )
            plans.append(
                ModelPricingPlan(
                    model_name=model_name,
                    topology=topology,
                    modality=modality,
                    billing_expr=expr,
                    plugin_billing_expr={},
                )
            )
        elif topology == "task_plugin":
            task_plugins = list(meta.get("task_plugins") or [])
            if not task_plugins:
                raise PricingValidationError(f"task_plugin model {model_name!r} has empty task_plugins")
            plugin_exprs: dict[str, str] = {}
            for plugin_key in task_plugins:
                plugin_exprs[plugin_key] = build_task_plugin_expression(
                    model_name,
                    plugin_key,
                    meta,
                    price_entry,
                    default_currency,
                    fx_dec,
                    allow_sub_milli=allow_sub_milli,
                )
            # `model/model_pricing_config.go:620-626` requires `billing_setting.billing_expr`
            # when `billing_mode == "tiered_expr"` and no built-in expression exists.
            # Using the first plugin's valid task `u(...)` expression satisfies compile validation
            # while every plugin's own nested `plugin_billing_expr[pluginKey]` takes precedence.
            primary_expr = plugin_exprs[task_plugins[0]]
            plans.append(
                ModelPricingPlan(
                    model_name=model_name,
                    topology=topology,
                    modality=modality,
                    billing_expr=primary_expr,
                    plugin_billing_expr=plugin_exprs,
                )
            )
        else:
            raise PricingValidationError(f"model {model_name!r}: invalid topology {topology!r}")

    return plans


class ModelPricingClient:
    """Client for RootAuth `GET/PATCH /api/option/model_pricing`."""

    def __init__(
        self,
        base_url: str,
        root_token: str,
        *,
        user_id: int | None = None,
        transport: HTTPTransport | Callable[[str, str, dict[str, str], bytes | None], tuple[int, bytes]] | None = None,
    ):
        self.base_url = base_url.rstrip("/")
        self.root_token = root_token
        self.user_id = user_id
        self._transport = transport or HTTPTransport()

    def _headers(self) -> dict[str, str]:
        headers = {
            "Authorization": f"Bearer {self.root_token}",
            "Content-Type": "application/json",
            "Accept": "application/json",
        }
        if self.user_id is not None:
            headers["New-Api-User"] = str(self.user_id)
        return headers

    def _call(self, method: str, path: str, payload: Any | None = None) -> tuple[int, dict[str, Any]]:
        url = f"{self.base_url}{path}"
        body = (
            json.dumps(payload, ensure_ascii=False, separators=(",", ":")).encode("utf-8")
            if payload is not None
            else None
        )
        if callable(self._transport):
            status_code, raw_bytes = self._transport(method, url, self._headers(), body)
        else:
            status_code, raw_bytes = self._transport.request(method, url, self._headers(), body)

        try:
            data = json.loads(raw_bytes.decode("utf-8")) if raw_bytes else {}
        except (UnicodeDecodeError, json.JSONDecodeError) as exc:
            raise PricingAPIError(
                f"{method} {path} returned non-JSON (HTTP {status_code})",
                status_code=status_code,
            ) from exc
        return status_code, data

    def get_snapshot(self, models: list[str] | None = None) -> dict[str, Any]:
        path = "/api/option/model_pricing"
        if models:
            qs = "&".join(f"model={urllib.parse.quote(m)}" for m in models)
            path = f"{path}?{qs}"
        status_code, data = self._call("GET", path)
        if status_code >= 400 or data.get("success") is False:
            raise PricingAPIError(
                f"GET {path} failed (HTTP {status_code}): {data.get('message')}",
                status_code=status_code,
                body=data,
            )
        return data.get("data") or {}

    def patch_changes(self, changes: list[dict[str, Any]]) -> tuple[int, dict[str, Any]]:
        return self._call("PATCH", "/api/option/model_pricing", {"changes": changes})

    def get_issues(self) -> list[dict[str, Any]]:
        path = "/api/option/model_pricing/issues"
        status_code, data = self._call("GET", path)
        if status_code >= 400 or data.get("success") is False:
            raise PricingAPIError(
                f"GET {path} failed (HTTP {status_code}): {data.get('message')}",
                status_code=status_code,
                body=data,
            )
        raw = data.get("data")
        return list(raw) if isinstance(raw, list) else []


def merge_model_pricing(existing_configured: Mapping[str, Any] | None, plan: ModelPricingPlan) -> dict[str, Any]:
    """Merge planned billing fields onto existing configured model pricing without dropping untouched keys."""
    merged: dict[str, Any] = copy.deepcopy(dict(existing_configured or {}))
    merged[BILLING_MODE_KEY] = "tiered_expr"
    merged[BILLING_EXPR_KEY] = plan.billing_expr

    if plan.plugin_billing_expr:
        existing_plugins = merged.get(PLUGIN_BILLING_EXPR_KEY)
        plugin_map: dict[str, Any] = dict(existing_plugins) if isinstance(existing_plugins, Mapping) else {}
        for p_key, p_expr in plan.plugin_billing_expr.items():
            plugin_map[p_key] = p_expr
        merged[PLUGIN_BILLING_EXPR_KEY] = plugin_map

    return merged


def compute_changes_and_diff(
    plans: list[ModelPricingPlan],
    remote_snapshot: Mapping[str, Any],
) -> tuple[list[dict[str, Any]], list[dict[str, Any]]]:
    """Assemble PATCH `changes` payload and human-auditable old-vs-new Diff list."""
    empty_version = str(remote_snapshot.get("empty_version") or "")
    entries_by_model: dict[str, Mapping[str, Any]] = {}
    for entry in remote_snapshot.get("entries") or []:
        if isinstance(entry, Mapping) and entry.get("model_name"):
            entries_by_model[str(entry["model_name"])] = entry

    changes: list[dict[str, Any]] = []
    diffs: list[dict[str, Any]] = []

    for plan in plans:
        existing_entry = entries_by_model.get(plan.model_name)
        existing_configured = dict(existing_entry.get("configured") or {}) if existing_entry else {}
        expected_version = str(existing_entry.get("version") or empty_version) if existing_entry else empty_version
        merged = merge_model_pricing(existing_configured, plan)

        changed = merged != existing_configured
        diffs.append(
            {
                "model_name": plan.model_name,
                "topology": plan.topology,
                "changed": changed,
                "expected_version": expected_version,
                "old": {
                    BILLING_MODE_KEY: existing_configured.get(BILLING_MODE_KEY),
                    BILLING_EXPR_KEY: existing_configured.get(BILLING_EXPR_KEY),
                    PLUGIN_BILLING_EXPR_KEY: existing_configured.get(PLUGIN_BILLING_EXPR_KEY),
                },
                "new": {
                    BILLING_MODE_KEY: merged.get(BILLING_MODE_KEY),
                    BILLING_EXPR_KEY: merged.get(BILLING_EXPR_KEY),
                    PLUGIN_BILLING_EXPR_KEY: merged.get(PLUGIN_BILLING_EXPR_KEY),
                },
            }
        )
        if changed:
            changes.append(
                {
                    "model_name": plan.model_name,
                    "expected_version": expected_version,
                    "pricing": merged,
                }
            )

    return changes, diffs


def sync_pricing_to_server(
    plans: list[ModelPricingPlan],
    client: ModelPricingClient | None,
    *,
    dry_run: bool = False,
    max_retries: int = DEFAULT_MAX_RETRIES,
    check_issues: bool = False,
) -> dict[str, Any]:
    """Execute GET -> Diff -> PATCH with automatic HTTP 409 optimistic-lock retry."""
    if max_retries < 0:
        raise PricingValidationError("max_retries must be >= 0")

    def _attach_issues(res: dict[str, Any]) -> dict[str, Any]:
        if check_issues and client is not None:
            issues = client.get_issues()
            res["pricing_issues"] = issues
            res["pricing_issues_count"] = len(issues)
            if issues:
                print(
                    f"WARNING: GET /api/option/model_pricing/issues reported {len(issues)} pricing issue(s)",
                    file=sys.stderr,
                )
        return res

    if dry_run:
        remote_snapshot = client.get_snapshot() if client is not None else {"entries": [], "empty_version": "dry-run-empty"}
        changes, diffs = compute_changes_and_diff(plans, remote_snapshot)
        return _attach_issues(
            {
                "dry_run": True,
                "total_models": len(plans),
                "pending_changes": len(changes),
                "attempts": 0,
                "diffs": diffs,
            }
        )

    if client is None:
        raise PricingValidationError("ModelPricingClient is required when dry_run is False")

    last_conflict_msg = ""
    for attempt in range(1, max_retries + 2):
        remote_snapshot = client.get_snapshot()
        changes, diffs = compute_changes_and_diff(plans, remote_snapshot)
        if not changes:
            return _attach_issues(
                {
                    "dry_run": False,
                    "total_models": len(plans),
                    "updated_models": [],
                    "attempts": attempt,
                    "diffs": diffs,
                }
            )

        status_code, resp_data = client.patch_changes(changes)
        if status_code == 409:
            last_conflict_msg = str(resp_data.get("message") or "model pricing conflict")
            if attempt <= max_retries:
                continue
            raise PricingAPIError(
                f"PATCH /api/option/model_pricing exhausted {max_retries} optimistic-lock retries (HTTP 409): {last_conflict_msg}",
                status_code=409,
                body=resp_data,
            )

        if status_code >= 400 or resp_data.get("success") is False:
            raise PricingAPIError(
                f"PATCH /api/option/model_pricing failed (HTTP {status_code}): {resp_data.get('message')}",
                status_code=status_code,
                body=resp_data,
            )

        updated_models = (resp_data.get("data") or {}).get("updated_models") or [c["model_name"] for c in changes]
        return _attach_issues(
            {
                "dry_run": False,
                "total_models": len(plans),
                "updated_models": updated_models,
                "attempts": attempt,
                "diffs": diffs,
            }
        )

    raise PricingAPIError(f"PATCH /api/option/model_pricing failed after retries: {last_conflict_msg}", status_code=409)


def _parse_positive_fx_rate(raw: str) -> Decimal:
    try:
        dec = Decimal(str(raw).strip())
    except (InvalidOperation, ValueError) as exc:
        raise argparse.ArgumentTypeError(f"invalid --fx-rate {raw!r}: must be a positive finite decimal") from exc
    if not dec.is_finite() or dec <= 0:
        raise argparse.ArgumentTypeError(f"invalid --fx-rate {raw!r}: must be a positive finite decimal")
    return dec


def build_arg_parser() -> argparse.ArgumentParser:
    default_ssot = Path(__file__).resolve().parent / "canonical_models.yaml"
    parser = argparse.ArgumentParser(
        description="Sync DolphinLitePark production DB pricing JSON snapshot into new-api tiered billing."
    )
    parser.add_argument("--export-sql", action="store_true", help="Print DolphinLitePark production PG pricing export SQL and exit")
    parser.add_argument("--ssot", type=Path, default=default_ssot, help="Path to canonical_models.yaml")
    parser.add_argument("--pricing-json", type=Path, help="Path to production-exported pricing JSON snapshot")
    parser.add_argument(
        "--fx-rate",
        type=_parse_positive_fx_rate,
        default=None,
        help="CNY per 1 USD exchange rate (defaults to snapshot top-level fx_usd_cny, else 7.3)",
    )
    parser.add_argument(
        "--model",
        action="append",
        default=[],
        help="Filter sync to specific canonical model name(s) (repeatable)",
    )
    parser.add_argument(
        "--allow-sub-milli",
        action="store_true",
        help="Allow non-zero per-1M prices < 0.001 CNY / < 0.0001 USD (overrides unit-mismatch sanity guard)",
    )
    parser.add_argument(
        "--check-issues",
        action="store_true",
        help="After sync, call GET /api/option/model_pricing/issues to verify server-side pricing health",
    )
    parser.add_argument(
        "--fail-on-issues",
        action="store_true",
        help="Exit non-zero if GET /api/option/model_pricing/issues reports any pricing issues (implies --check-issues)",
    )
    parser.add_argument("--base-url", default="", help="Target new-api base URL")
    parser.add_argument(
        "--root-token",
        default=os.environ.get("NEW_API_ROOT_TOKEN", ""),
        help="RootAuth PAT with option:read/option:write scope (or set NEW_API_ROOT_TOKEN)",
    )
    parser.add_argument(
        "--user-id",
        type=int,
        default=None,
        help="Optional legacy New-Api-User header (unused by modern PATs)",
    )
    parser.add_argument("--max-retries", type=int, default=DEFAULT_MAX_RETRIES, help="Max retries on HTTP 409 conflict (default: 3)")
    parser.add_argument("--dry-run", action="store_true", help="Compute expressions & old/new Diff without writing to server")
    return parser


def main(argv: list[str] | None = None) -> int:
    parser = build_arg_parser()
    args = parser.parse_args(argv)

    if args.export_sql:
        print(DOLPHIN_EXPORT_PRICING_SQL)
        return 0

    known_secrets = {args.root_token} if args.root_token and len(args.root_token) >= 6 else set()
    try:
        if not args.pricing_json:
            raise PricingValidationError(
                "--pricing-json is required (run --export-sql to export a fresh JSON snapshot from production DB)"
            )
        ssot = load_ssot(args.ssot)
        snapshot = load_pricing_snapshot(args.pricing_json)
        warnings_list: list[str] = []
        plans = build_pricing_plans(
            ssot,
            snapshot,
            fx_rate=args.fx_rate,
            model_filter=set(args.model) if args.model else None,
            allow_sub_milli=args.allow_sub_milli,
            warnings_out=warnings_list,
        )

        client: ModelPricingClient | None = None
        if args.base_url:
            if not args.root_token and not args.dry_run:
                raise PricingValidationError("--root-token (or NEW_API_ROOT_TOKEN) is required for live pricing sync")
            if args.root_token:
                client = ModelPricingClient(args.base_url, args.root_token, user_id=args.user_id)
        elif not args.dry_run:
            raise PricingValidationError("--base-url is required unless --dry-run is set")

        if args.fail_on_issues and client is None:
            raise PricingValidationError("--fail-on-issues requires --base-url and --root-token")

        result = sync_pricing_to_server(
            plans,
            client,
            dry_run=args.dry_run,
            max_retries=args.max_retries,
            check_issues=bool(args.check_issues or args.fail_on_issues),
        )
        result["fx_rate"] = format_price_decimal(resolve_effective_fx_rate(snapshot, args.fx_rate))
        if warnings_list:
            result["warnings"] = warnings_list
        print(json.dumps(sanitize_for_log(result, known_secrets), ensure_ascii=False, indent=2))
        if args.fail_on_issues and result.get("pricing_issues_count", 0) > 0:
            print(
                f"ERROR: pricing health check reported {result['pricing_issues_count']} issue(s)",
                file=sys.stderr,
            )
            return 1
        return 0
    except (PricingValidationError, PricingAPIError, OSError, yaml.YAMLError, json.JSONDecodeError) as exc:
        safe_msg = sanitize_for_log(str(exc), known_secrets)
        print(f"ERROR: {safe_msg}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    raise SystemExit(main())
