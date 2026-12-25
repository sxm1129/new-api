#!/usr/bin/env python3
"""Strong-validation idempotent channel importer for DolphinLitePark -> new-api.

Key guarantees:
- Zero plaintext secrets in repo files, logs, exceptions, or --dry-run output.
- Runtime-only credential loading via `--secrets-json` or in-memory `--parse-upstream-md`.
- Strict pre-validation:
  * Base URL normalization by channel type (`1`/`60` strip `/v1`, `45`/`54` strip `/api/v3`,
    `17` strip `/compatible-mode/v1`, `35`/`24`/`61` strip trailing `/`).
  * Exact Decimal discrete Priority ladder: `max(10, 1000 - floor(K / 0.05) * 50)`.
  * Weight >= 100 and `setting.cost_multiplier = K`.
  * Strict mutual exclusion of `models` across sub-channels sharing a provider_code or API key.
  * Automatic `settings.skip_balance_sync = true` on secondary sub-channels sharing a physical account.
  * Model name hygiene, visibility group isolation, reasoning-suffix blacklist check,
    cross-layer topology (`relay` vs `task_plugin`) pollution check, JSON & cycle check on
    `model_mapping`, and `remark <= 255`.
- Idempotent execution:
  * Paginated `GET /api/channel/?id_sort=true` lookup scoped strictly to target channel names.
  * `POST /api/channel/` (`mode: "single"`) for new channels.
  * Flat `PUT /api/channel/` for existing channels that merges ONLY script-managed keys onto
    remote `setting`/`settings` (preserving admin fields) and strips `status`; existing
    channel `status` is preserved by default unless `--force-status` is explicitly passed.
  * Separate `PUT /api/channel/{id}/volc-asset` (plus optional `--verify-volc-asset` via
    `POST /api/channel/{id}/volc-asset/test`) for VolcAsset credentials (never stored
    inside `channels.settings` or `channels.setting`).
  * Structured partial-failure progress summary (`PartialImportError`) on mid-run errors.
"""

from __future__ import annotations

import argparse
import json
import math
import os
import re
import sys
import urllib.error
import urllib.parse
import urllib.request
from dataclasses import dataclass, field
from decimal import Decimal, InvalidOperation
from pathlib import Path
from typing import Any, Callable, Mapping

import yaml

CHANNEL_TYPE_OPENAI = 1
CHANNEL_TYPE_ALI = 17
CHANNEL_TYPE_GEMINI = 24
CHANNEL_TYPE_MINIMAX = 35
CHANNEL_TYPE_VOLCENGINE = 45
CHANNEL_TYPE_DOUBAO_VIDEO = 54
CHANNEL_TYPE_NEWAPI = 60
CHANNEL_TYPE_TASK_PLUGIN = 61

SUPPORTED_CHANNEL_TYPES = frozenset(
    {
        CHANNEL_TYPE_OPENAI,
        CHANNEL_TYPE_ALI,
        CHANNEL_TYPE_GEMINI,
        CHANNEL_TYPE_MINIMAX,
        CHANNEL_TYPE_VOLCENGINE,
        CHANNEL_TYPE_DOUBAO_VIDEO,
        CHANNEL_TYPE_NEWAPI,
        CHANNEL_TYPE_TASK_PLUGIN,
    }
)

# Built-in task plugins natively bound by channel type (see plugins/tasks/*/plugin.js).
CHANNEL_TYPE_NATIVE_PLUGINS: dict[int, frozenset[str]] = {
    CHANNEL_TYPE_ALI: frozenset({"alibaba"}),
    CHANNEL_TYPE_GEMINI: frozenset({"google"}),
    CHANNEL_TYPE_MINIMAX: frozenset({"hailuo"}),
    CHANNEL_TYPE_VOLCENGINE: frozenset({"doubao"}),
    CHANNEL_TYPE_DOUBAO_VIDEO: frozenset({"doubao"}),
}

REASONING_TAILS = (
    "-max",
    "-xhigh",
    "-high",
    "-medium",
    "-low",
    "-minimal",
    "-none",
    "-thinking",
    "-nothinking",
)

VISIBILITY_ALLOWED_GROUPS: dict[str, frozenset[str]] = {
    "public_plaza": frozenset({"default", "authorized", "internal"}),
    "authorized_only": frozenset({"authorized", "internal"}),
    "internal_only": frozenset({"internal"}),
}

MAX_REMARK_LEN = 255
MIN_WEIGHT = 100
MAX_WEIGHT = 999999
PRIORITY_FLOOR = 10
PRIORITY_BASE = 1000
PRIORITY_STEP_K = Decimal("0.05")
PRIORITY_STEP_POINTS = 50

SAFE_MASK_PREFIXES = ("sk-api-", "sk-or-v1-", "sk-", "ark-", "nova_sk_", "AK", "fk")
SENSITIVE_FIELD_RE = re.compile(
    r"(?:^|[_-])(?:key|api_key|secret|secret_key|access_key_id|token|authorization|password)$",
    re.IGNORECASE,
)


class ValidationError(ValueError):
    """Raised when pre-validation detects a schema, routing, topology, or contract error."""


class APIError(RuntimeError):
    """Raised when a new-api HTTP call fails."""

    def __init__(self, message: str, status_code: int | None = None, body: Any = None):
        super().__init__(message)
        self.status_code = status_code
        self.body = body


class PartialImportError(APIError):
    """Raised when a multi-channel import fails mid-run, carrying structured progress of completed channels."""

    def __init__(
        self,
        message: str,
        *,
        completed: list[dict[str, Any]],
        failed_channel: str,
        failed_step: str,
        failed_channel_id: int | None = None,
        remaining_channels: list[str] | None = None,
        cause: Exception | None = None,
        status_code: int | None = None,
        body: Any = None,
    ):
        super().__init__(message, status_code=status_code, body=body)
        self.completed = completed
        self.failed_channel = failed_channel
        self.failed_step = failed_step
        self.failed_channel_id = failed_channel_id
        self.remaining_channels = list(remaining_channels or [])
        self.cause = cause

    def to_dict(self) -> dict[str, Any]:
        return {
            "partial_failure": True,
            "failed_channel": self.failed_channel,
            "failed_channel_id": self.failed_channel_id,
            "failed_step": self.failed_step,
            "error": str(self.cause) if self.cause is not None else str(self),
            "completed_count": len(self.completed),
            "completed_channel_ids": [
                item["channel_id"] for item in self.completed if item.get("channel_id") is not None
            ],
            "completed": self.completed,
            "remaining_channels": self.remaining_channels,
        }


def _parse_json_object_field(raw: Any, field_name: str) -> dict[str, Any]:
    """Parse a JSON object string (or mapping) from a remote channel's `setting`/`settings` column."""
    if raw is None or raw == "":
        return {}
    if isinstance(raw, Mapping):
        return dict(raw)
    if isinstance(raw, str):
        stripped = raw.strip()
        if not stripped:
            return {}
        try:
            parsed = json.loads(stripped)
        except json.JSONDecodeError as exc:
            raise ValidationError(f"{field_name}: remote value is invalid JSON: {exc}") from exc
        if not isinstance(parsed, dict):
            raise ValidationError(f"{field_name}: remote JSON must be an object")
        return parsed
    raise ValidationError(f"{field_name}: unsupported remote value type {type(raw).__name__}")


def merge_channel_setting_dicts(
    existing_raw: Any,
    managed_updates: Mapping[str, Any],
    field_name: str,
) -> dict[str, Any]:
    """Merge script-managed keys onto remote channel `setting`/`settings` without dropping admin keys."""
    merged = _parse_json_object_field(existing_raw, field_name)
    for key, val in managed_updates.items():
        merged[key] = val
    return merged


@dataclass
class ProviderSecret:
    api_key: str
    volc_asset_access_key_id: str = ""
    volc_asset_secret_key: str = ""


@dataclass
class ChannelPlan:
    name: str
    provider_code: str
    channel_type: int
    base_url: str
    tag: str
    group: str
    models: list[str]
    model_mapping: dict[str, str]
    priority: int
    weight: int
    cost_multiplier: float
    remark: str
    setting: dict[str, Any]
    settings: dict[str, Any]
    header_override: dict[str, str]
    param_override: dict[str, Any]
    api_key: str
    status: int = 1
    is_primary_balance_channel: bool = True
    raw_is_primary_balance_channel: bool | None = None
    volc_asset_payload: dict[str, Any] | None = None

    def to_channel_dict(self, *, include_status: bool = True, channel_id: int | None = None) -> dict[str, Any]:
        payload: dict[str, Any] = {
            "name": self.name,
            "type": self.channel_type,
            "key": self.api_key,
            "base_url": self.base_url,
            "models": ",".join(self.models),
            "group": self.group,
            "priority": self.priority,
            "weight": self.weight,
            "tag": self.tag,
            "remark": self.remark,
            "setting": json.dumps(self.setting, ensure_ascii=False, separators=(",", ":")),
            "settings": json.dumps(self.settings, ensure_ascii=False, separators=(",", ":")),
            "model_mapping": (
                json.dumps(self.model_mapping, ensure_ascii=False, separators=(",", ":"))
                if self.model_mapping
                else ""
            ),
            "header_override": (
                json.dumps(self.header_override, ensure_ascii=False, separators=(",", ":"))
                if self.header_override
                else ""
            ),
            "param_override": (
                json.dumps(self.param_override, ensure_ascii=False, separators=(",", ":"))
                if self.param_override
                else ""
            ),
        }
        if channel_id is not None:
            payload["id"] = channel_id
        if include_status:
            payload["status"] = self.status
        return payload


def mask_secret(value: str | None) -> str:
    """Mask a secret string without exposing secret body or trailing characters."""
    if not value:
        return ""
    stripped = str(value).strip()
    if not stripped:
        return ""
    for prefix in SAFE_MASK_PREFIXES:
        if stripped.startswith(prefix) and len(stripped) > len(prefix):
            return f"{prefix}***"
    return "***REDACTED***"


def sanitize_for_log(obj: Any, known_secrets: set[str] | None = None) -> Any:
    """Recursively mask sensitive fields and scrub any known secret values."""
    secrets = {s for s in (known_secrets or set()) if s and len(s) >= 6}

    def _scrub_str(text: str) -> str:
        out = text
        for sec in secrets:
            if sec in out:
                out = out.replace(sec, mask_secret(sec))
        return out

    if isinstance(obj, Mapping):
        cleaned: dict[str, Any] = {}
        for k, v in obj.items():
            key_str = str(k)
            if SENSITIVE_FIELD_RE.search(key_str):
                if isinstance(v, str):
                    cleaned[key_str] = mask_secret(v)
                elif v is None:
                    cleaned[key_str] = None
                else:
                    cleaned[key_str] = "***REDACTED***"
            else:
                cleaned[key_str] = sanitize_for_log(v, secrets)
        return cleaned
    if isinstance(obj, list):
        return [sanitize_for_log(item, secrets) for item in obj]
    if isinstance(obj, tuple):
        return [sanitize_for_log(item, secrets) for item in obj]
    if isinstance(obj, str):
        return _scrub_str(obj)
    return obj


def collect_secret_values(
    secrets: Mapping[str, ProviderSecret] | None,
    extra_tokens: list[str | None] | None = None,
) -> set[str]:
    values: set[str] = set()
    if secrets:
        for item in secrets.values():
            for s in (item.api_key, item.volc_asset_access_key_id, item.volc_asset_secret_key):
                if s and len(s) >= 6:
                    values.add(s)
    for tok in extra_tokens or ():
        if tok and len(tok) >= 6:
            values.add(tok)
    return values


def normalize_base_url(raw_url: str, channel_type: int) -> str:
    """Normalize channel base_url by stripping protocol suffixes per channel type.

    Rules:
    - Type 1 (OpenAI) / 60 (NewAPI): strip trailing `/v1`
    - Type 45 (VolcEngine) / 54 (DoubaoVideo): strip trailing `/api/v3`
    - Type 17 (Ali): strip trailing `/compatible-mode/v1`
    - Type 35 (MiniMax) / 24 (Gemini) / 61 (TaskPlugin): strip trailing `/`
    """
    if not isinstance(raw_url, str) or not raw_url.strip():
        raise ValidationError("base_url must be a non-empty string")
    cleaned = raw_url.strip()
    parsed = urllib.parse.urlparse(cleaned)
    if parsed.scheme not in ("http", "https") or not parsed.netloc:
        raise ValidationError(f"invalid base_url (must be http/https with host): {raw_url!r}")
    if parsed.username or parsed.password or parsed.query or parsed.fragment:
        raise ValidationError(f"base_url must not contain userinfo, query, or fragment: {raw_url!r}")

    path = parsed.path.rstrip("/")
    lower_path = path.lower()

    if channel_type in (CHANNEL_TYPE_OPENAI, CHANNEL_TYPE_NEWAPI):
        if lower_path.endswith("/v1"):
            path = path[:-3]
    elif channel_type in (CHANNEL_TYPE_VOLCENGINE, CHANNEL_TYPE_DOUBAO_VIDEO):
        if lower_path.endswith("/api/v3"):
            path = path[:-7]
    elif channel_type == CHANNEL_TYPE_ALI:
        if lower_path.endswith("/compatible-mode/v1"):
            path = path[:-19]
    elif channel_type in (CHANNEL_TYPE_MINIMAX, CHANNEL_TYPE_GEMINI, CHANNEL_TYPE_TASK_PLUGIN):
        pass
    else:
        raise ValidationError(f"unsupported channel type for base_url normalization: {channel_type}")

    path = path.rstrip("/")
    rebuilt = urllib.parse.urlunparse((parsed.scheme, parsed.netloc, path, "", "", ""))
    return rebuilt.rstrip("/")


def compute_discrete_priority(cost_multiplier: float | int | str | Decimal) -> int:
    """Compute exact discrete Priority ladder using Decimal arithmetic.

    Formula: `Priority = max(10, 1000 - floor(K / 0.05) * 50)`
    """
    if isinstance(cost_multiplier, bool):
        raise ValidationError("cost_multiplier cannot be boolean")
    try:
        k_dec = Decimal(str(cost_multiplier))
    except (InvalidOperation, ValueError) as exc:
        raise ValidationError(f"invalid cost_multiplier: {cost_multiplier!r}") from exc
    if not k_dec.is_finite() or k_dec <= 0:
        raise ValidationError(f"cost_multiplier must be finite and > 0, got {cost_multiplier!r}")

    step = int(k_dec // PRIORITY_STEP_K)
    return max(PRIORITY_FLOOR, PRIORITY_BASE - step * PRIORITY_STEP_POINTS)


def validate_model_mapping(
    raw_mapping: Any,
    channel_models: list[str],
    channel_name: str,
) -> dict[str, str]:
    """Validate model_mapping JSON/dict shape, key hygiene, membership, and acyclicity."""
    if raw_mapping is None or raw_mapping == "":
        return {}
    if isinstance(raw_mapping, str):
        try:
            parsed = json.loads(raw_mapping)
        except json.JSONDecodeError as exc:
            raise ValidationError(f"channel {channel_name}: model_mapping is invalid JSON: {exc}") from exc
    elif isinstance(raw_mapping, Mapping):
        parsed = dict(raw_mapping)
    else:
        raise ValidationError(f"channel {channel_name}: model_mapping must be a dict or JSON object string")

    if not isinstance(parsed, dict):
        raise ValidationError(f"channel {channel_name}: model_mapping JSON must be an object")

    model_set = set(channel_models)
    normalized: dict[str, str] = {}
    for k, v in parsed.items():
        if not isinstance(k, str) or not isinstance(v, str):
            raise ValidationError(f"channel {channel_name}: model_mapping entries must be string -> string")
        if not k or not v:
            raise ValidationError(f"channel {channel_name}: model_mapping contains empty key or value")
        if k != k.strip() or v != v.strip():
            raise ValidationError(
                f"channel {channel_name}: model_mapping key/value has leading or trailing whitespace: {k!r} -> {v!r}"
            )
        if k not in model_set:
            raise ValidationError(
                f"channel {channel_name}: model_mapping key {k!r} is not listed in channel models"
            )
        if k == v:
            raise ValidationError(
                f"channel {channel_name}: model_mapping contains self-loop cycle {k!r} -> {v!r}"
            )
        normalized[k] = v

    # Directed graph cycle detection (DFS 3-color).
    state: dict[str, int] = {}  # 0=unvisited, 1=visiting, 2=done

    for start in normalized:
        if state.get(start, 0) != 0:
            continue
        path: list[str] = []
        node: str | None = start
        while node is not None and node in normalized:
            node_state = state.get(node, 0)
            if node_state == 1:
                cycle_start = path.index(node)
                cycle = " -> ".join(path[cycle_start:] + [node])
                raise ValidationError(f"channel {channel_name}: model_mapping cycle detected: {cycle}")
            if node_state == 2:
                break
            state[node] = 1
            path.append(node)
            node = normalized[node]
        for visited in path:
            state[visited] = 2

    # Ensure clean JSON round-trip.
    json.dumps(normalized, ensure_ascii=False)
    return normalized


def _resolve_channel_bound_plugins(channel_type: int, setting: Mapping[str, Any]) -> set[str]:
    plugins: set[str] = set(CHANNEL_TYPE_NATIVE_PLUGINS.get(channel_type, frozenset()))
    task_plugin_key = str(setting.get("task_plugin_key") or "").strip()
    if task_plugin_key:
        plugins.add(task_plugin_key)
    ext_keys = setting.get("task_extend_plugin_keys")
    if isinstance(ext_keys, list):
        for key in ext_keys:
            if isinstance(key, str) and key.strip():
                plugins.add(key.strip())
    return plugins


def _has_reasoning_tail(model_name: str) -> bool:
    lower = model_name.lower()
    return any(lower.endswith(suffix) for suffix in REASONING_TAILS)


def load_ssot(ssot_path: Path | str) -> dict[str, Any]:
    path = Path(ssot_path)
    with path.open("r", encoding="utf-8") as fh:
        data = yaml.safe_load(fh)
    if not isinstance(data, dict):
        raise ValidationError(f"SSOT file must be a YAML mapping: {path}")
    return data


def load_secrets_json(secrets_path: Path | str) -> dict[str, ProviderSecret]:
    """Load runtime secrets from a local untracked JSON file (never written to repo)."""
    path = Path(secrets_path)
    with path.open("r", encoding="utf-8") as fh:
        raw = json.load(fh)
    if not isinstance(raw, dict):
        raise ValidationError("secrets JSON root must be an object keyed by provider_code")

    result: dict[str, ProviderSecret] = {}
    for code, entry in raw.items():
        if isinstance(entry, str):
            result[code] = ProviderSecret(api_key=entry.strip())
        elif isinstance(entry, dict):
            volc = entry.get("volc_asset") or {}
            if not isinstance(volc, dict):
                raise ValidationError(f"secrets JSON provider {code!r}: volc_asset must be an object")
            result[code] = ProviderSecret(
                api_key=str(entry.get("api_key") or "").strip(),
                volc_asset_access_key_id=str(
                    volc.get("access_key_id") or entry.get("volc_asset_access_key_id") or ""
                ).strip(),
                volc_asset_secret_key=str(
                    volc.get("secret_key") or entry.get("volc_asset_secret_key") or ""
                ).strip(),
            )
        else:
            raise ValidationError(f"secrets JSON provider {code!r}: invalid entry type")
    return result


def parse_upstream_markdown_secrets(md_path: Path | str) -> dict[str, ProviderSecret]:
    """Extract active provider secrets from local untracked upstream markdown in memory ONLY.

    Supports both:
    - Legacy `上游渠道信息.md` (`## 二、已启用渠道详情` ... `## 三、已停用...`, headings `### 1. Name（`code`）`)
    - Multi-vendor manual `重点上游渠道NewAPI接入信息.md` (`## 一、`..`## 七、`, headings `### Name（`code`）`)
    """
    text = Path(md_path).read_text(encoding="utf-8")
    secrets: dict[str, ProviderSecret] = {}
    current_code: str | None = None
    in_disabled_section = False

    section_re = re.compile(r"^##\s+")
    subheading_re = re.compile(r"^###\s+")
    heading_re = re.compile(r"^###\s+(?:\d+\.\s+)?.*?[（(]`([^`]+)`[）)]\s*$")
    api_key_re = re.compile(r"^\s*-\s+\*\*API Key\*\*[：:]\s*`([^`]*)`")
    ak_re = re.compile(r"^\s*-\s+\*\*素材库 Access Key ID\*\*[：:]\s*`([^`]*)`")
    sk_re = re.compile(r"^\s*-\s+\*\*素材库 Secret Key\*\*[：:]\s*`([^`]*)`")

    def _assign_secret(code: str, field_name: str, value: str) -> None:
        if not value:
            return
        entry = secrets[code]
        existing = getattr(entry, field_name)
        if existing and existing != value:
            raise ValidationError(f"conflicting duplicate {field_name} for provider {code!r} in upstream markdown")
        setattr(entry, field_name, value)

    for line in text.splitlines():
        if section_re.match(line):
            current_code = None
            in_disabled_section = "停用" in line
            continue
        if in_disabled_section:
            continue
        if subheading_re.match(line):
            m_head = heading_re.match(line)
            if not m_head or "停用" in line:
                current_code = None
                continue
            current_code = m_head.group(1).strip()
            secrets.setdefault(current_code, ProviderSecret(api_key=""))
            continue
        if not current_code:
            continue
        m_key = api_key_re.match(line)
        if m_key:
            _assign_secret(current_code, "api_key", m_key.group(1).strip())
            continue
        m_ak = ak_re.match(line)
        if m_ak:
            _assign_secret(current_code, "volc_asset_access_key_id", m_ak.group(1).strip())
            continue
        m_sk = sk_re.match(line)
        if m_sk:
            _assign_secret(current_code, "volc_asset_secret_key", m_sk.group(1).strip())
            continue

    return secrets


def build_and_validate_channel_plans(
    ssot: Mapping[str, Any],
    secrets: Mapping[str, ProviderSecret] | None = None,
    *,
    require_secrets: bool = False,
    desired_status: int = 1,
    provider_filter: set[str] | None = None,
    channel_filter: set[str] | None = None,
) -> list[ChannelPlan]:
    """Validate the full SSOT and construct strongly-validated ChannelPlan objects."""
    if desired_status not in (1, 2):
        raise ValidationError(f"desired_status must be 1 (enabled) or 2 (disabled), got {desired_status}")

    models_registry = ssot.get("models")
    channels_raw = ssot.get("channels")
    override_templates = ssot.get("override_templates") or {}
    blacklist_cfg = ssot.get("reasoning_suffix_blacklist") or {}

    if not isinstance(models_registry, Mapping) or not models_registry:
        raise ValidationError("SSOT must define a non-empty 'models' mapping")
    if not isinstance(channels_raw, list) or not channels_raw:
        raise ValidationError("SSOT must define a non-empty 'channels' list")

    thinking_blacklist = set(blacklist_cfg.get("thinking_model_blacklist") or [])
    effort_tail_ids = set(blacklist_cfg.get("effort_tail_model_ids") or [])
    protected_tail_models = thinking_blacklist | effort_tail_ids
    protected_tail_lower = {m.lower() for m in protected_tail_models}

    # Validate canonical model registry itself and collect task_plugin model set.
    task_plugin_models: set[str] = set()
    canonical_lower_map: dict[str, str] = {}
    for model_name, meta in models_registry.items():
        if not isinstance(model_name, str) or not model_name or model_name != model_name.strip():
            raise ValidationError(f"invalid canonical model name in SSOT: {model_name!r}")
        if model_name.startswith("lf/"):
            raise ValidationError(f"canonical model must not carry 'lf/' prefix: {model_name!r}")
        if "/" in model_name:
            raise ValidationError(f"canonical model must not contain '/': {model_name!r}")
        lower_name = model_name.lower()
        if lower_name in canonical_lower_map:
            raise ValidationError(
                f"case-insensitive canonical model collision: {canonical_lower_map[lower_name]!r} vs {model_name!r}"
            )
        canonical_lower_map[lower_name] = model_name

        if not isinstance(meta, Mapping):
            raise ValidationError(f"model {model_name!r} metadata must be a mapping")
        vis = meta.get("visibility")
        if vis not in VISIBILITY_ALLOWED_GROUPS:
            raise ValidationError(f"model {model_name!r} has invalid visibility: {vis!r}")
        topology = meta.get("topology")
        if topology not in ("relay", "task_plugin"):
            raise ValidationError(f"model {model_name!r} has invalid topology: {topology!r}")
        if topology == "task_plugin":
            plugins = meta.get("task_plugins") or []
            if not isinstance(plugins, list) or not plugins:
                raise ValidationError(f"task_plugin model {model_name!r} must declare non-empty task_plugins")
            task_plugin_models.add(model_name)

        if _has_reasoning_tail(model_name) and lower_name not in protected_tail_lower:
            raise ValidationError(
                f"canonical model {model_name!r} ends with reasoning suffix and must be listed in reasoning_suffix_blacklist"
            )

    # First pass: validate ALL channels in SSOT (so mutual exclusion across sub-channels
    # is always enforced even if the user filters CLI execution to one channel!).
    seen_names: set[str] = set()
    plans: list[ChannelPlan] = []
    subchannels_by_provider: dict[str, list[ChannelPlan]] = {}
    subchannels_by_key: dict[str, list[ChannelPlan]] = {}

    for idx, ch in enumerate(channels_raw):
        if not isinstance(ch, Mapping):
            raise ValidationError(f"channels[{idx}] must be a mapping")
        name = ch.get("name")
        if not isinstance(name, str) or not name.strip() or name != name.strip():
            raise ValidationError(f"channels[{idx}]: invalid channel name {name!r}")
        if name in seen_names:
            raise ValidationError(f"duplicate logical channel name: {name!r}")
        seen_names.add(name)

        provider_code = str(ch.get("provider_code") or "").strip()
        if not provider_code:
            raise ValidationError(f"channel {name}: provider_code is required")

        channel_type = ch.get("type")
        if not isinstance(channel_type, int) or isinstance(channel_type, bool) or channel_type not in SUPPORTED_CHANNEL_TYPES:
            raise ValidationError(f"channel {name}: unsupported channel type {channel_type!r}")

        base_url = normalize_base_url(str(ch.get("base_url") or ""), channel_type)

        tag = str(ch.get("tag") or "").strip()
        if not tag:
            raise ValidationError(f"channel {name}: tag is required")

        group_str = str(ch.get("group") or "").strip()
        groups = [g.strip() for g in group_str.split(",") if g.strip()]
        if not groups or ",".join(groups) != group_str:
            raise ValidationError(f"channel {name}: invalid group string {group_str!r}")
        group_set = set(groups)

        weight = ch.get("weight")
        if not isinstance(weight, int) or isinstance(weight, bool) or not MIN_WEIGHT <= weight <= MAX_WEIGHT:
            raise ValidationError(f"channel {name}: weight must be integer from {MIN_WEIGHT} to {MAX_WEIGHT}, got {weight!r}")

        cost_multiplier = ch.get("cost_multiplier")
        if cost_multiplier is None:
            raise ValidationError(f"channel {name}: cost_multiplier is required")
        priority = compute_discrete_priority(cost_multiplier)
        cost_mult_float = float(Decimal(str(cost_multiplier)))
        if not math.isfinite(cost_mult_float) or cost_mult_float <= 0:
            raise ValidationError(f"channel {name}: invalid cost_multiplier {cost_multiplier!r}")

        remark = str(ch.get("remark") or "")
        if len(remark) > MAX_REMARK_LEN:
            raise ValidationError(
                f"channel {name}: remark length {len(remark)} exceeds maximum {MAX_REMARK_LEN} characters"
            )

        raw_models = ch.get("models")
        if not isinstance(raw_models, list) or not raw_models:
            raise ValidationError(f"channel {name}: models must be a non-empty list")

        models_list: list[str] = []
        seen_ch_models: set[str] = set()
        for m in raw_models:
            if not isinstance(m, str) or not m:
                raise ValidationError(f"channel {name}: contains empty or non-string model entry {m!r}")
            if m != m.strip():
                raise ValidationError(f"channel {name}: model {m!r} has leading or trailing whitespace")
            if m.startswith("lf/"):
                raise ValidationError(f"channel {name}: model {m!r} must not have 'lf/' prefix")
            if m in seen_ch_models:
                raise ValidationError(f"channel {name}: duplicate model {m!r}")
            if m not in models_registry:
                raise ValidationError(f"channel {name}: model {m!r} is not declared in SSOT models registry")
            seen_ch_models.add(m)
            models_list.append(m)

        model_mapping = validate_model_mapping(ch.get("model_mapping"), models_list, name)

        # Build `setting` JSON object.
        setting: dict[str, Any] = dict(ch.get("setting") or {})
        setting["cost_multiplier"] = cost_mult_float
        task_plugin_key = str(ch.get("task_plugin_key") or setting.get("task_plugin_key") or "").strip()
        if channel_type == CHANNEL_TYPE_TASK_PLUGIN:
            if not task_plugin_key:
                raise ValidationError(f"channel {name}: Type 61 channel requires task_plugin_key")
            setting["task_plugin_key"] = task_plugin_key
        elif task_plugin_key:
            setting["task_plugin_key"] = task_plugin_key

        # Build `settings` (ChannelOtherSettings) JSON object.
        settings: dict[str, Any] = dict(ch.get("settings") or {})
        # Security invariant: volc_asset credentials must NEVER live inside settings or setting.
        for forbidden_key in ("volc_asset", "volc_asset_config", "access_key_id", "secret_key"):
            if forbidden_key in settings or forbidden_key in setting:
                raise ValidationError(
                    f"channel {name}: forbidden secret/volc_asset field {forbidden_key!r} inside setting/settings"
                )

        bound_plugins = _resolve_channel_bound_plugins(channel_type, setting)

        # Cross-layer topology, visibility isolation, and reasoning-tail checks for every model.
        for m in models_list:
            meta = models_registry[m]
            vis = meta["visibility"]
            allowed_groups = VISIBILITY_ALLOWED_GROUPS[vis]
            if not group_set.issubset(allowed_groups):
                raise ValidationError(
                    f"channel {name}: model {m!r} has visibility {vis!r} (max groups {sorted(allowed_groups)}), "
                    f"but channel group is {group_str!r}"
                )

            topology = meta["topology"]
            if topology == "task_plugin":
                model_task_plugins = set(meta.get("task_plugins") or [])
                if not (bound_plugins & model_task_plugins):
                    raise ValidationError(
                        f"channel {name}: cross-layer pollution — task_plugin model {m!r} "
                        f"(requires one of {sorted(model_task_plugins)}) cannot be attached to "
                        f"type={channel_type} channel bound to {sorted(bound_plugins)}"
                    )
            else:  # topology == "relay"
                allowed_types = meta.get("allowed_channel_types")
                if allowed_types is not None and channel_type not in allowed_types:
                    raise ValidationError(
                        f"channel {name}: cross-layer pollution — relay model {m!r} "
                        f"is restricted to channel types {allowed_types}, got type={channel_type}"
                    )
                if channel_type == CHANNEL_TYPE_DOUBAO_VIDEO:
                    raise ValidationError(
                        f"channel {name}: cross-layer pollution — relay model {m!r} cannot be attached to DoubaoVideo(54)"
                    )
                if channel_type == CHANNEL_TYPE_TASK_PLUGIN:
                    relay_plugins = set(meta.get("relay_plugins") or [])
                    if task_plugin_key not in relay_plugins:
                        raise ValidationError(
                            f"channel {name}: cross-layer pollution — relay model {m!r} "
                            f"is not declared in meta.relay of TaskPlugin {task_plugin_key!r}"
                        )
                mapped_target = model_mapping.get(m)
                if mapped_target and mapped_target in task_plugin_models:
                    raise ValidationError(
                        f"channel {name}: cross-layer pollution — relay model {m!r} maps to task_plugin model {mapped_target!r}"
                    )

            upstream_target = model_mapping.get(m, m)
            if _has_reasoning_tail(upstream_target) and upstream_target.lower() not in protected_tail_lower:
                raise ValidationError(
                    f"channel {name}: upstream model {upstream_target!r} (from {m!r}) ends with reasoning suffix "
                    f"and must be listed in reasoning_suffix_blacklist"
                )

        # Resolve HeaderOverride and ParamOverride templates.
        header_override: dict[str, str] = {}
        hdr_tpl = ch.get("header_override_template")
        if hdr_tpl:
            if hdr_tpl not in override_templates:
                raise ValidationError(f"channel {name}: unknown header_override_template {hdr_tpl!r}")
            header_override.update(override_templates[hdr_tpl])
        if ch.get("header_override"):
            header_override.update(ch["header_override"])

        param_override: dict[str, Any] = {}
        param_tpl = ch.get("param_override_template")
        if param_tpl:
            if param_tpl not in override_templates:
                raise ValidationError(f"channel {name}: unknown param_override_template {param_tpl!r}")
            param_override.update(override_templates[param_tpl])
        if ch.get("param_override"):
            param_override.update(ch["param_override"])

        # Resolve runtime credentials (in memory only).
        # Enforce missing-secret checks on selected channels so subset imports
        # (e.g. --provider / --channel with a focused vendor manual) do not require
        # unrelated providers' credentials while full SSOT topology/disjointness
        # validation still runs globally.
        is_selected = (not provider_filter or provider_code in provider_filter) and (
            not channel_filter or name in channel_filter
        )
        provider_secret = secrets.get(provider_code) if secrets else None
        api_key = provider_secret.api_key if provider_secret else ""
        if require_secrets and is_selected and not api_key:
            raise ValidationError(f"channel {name}: missing runtime API key for provider {provider_code!r}")

        volc_asset_payload: dict[str, Any] | None = None
        if ch.get("volc_asset"):
            va_cfg = ch["volc_asset"]
            if channel_type not in (CHANNEL_TYPE_VOLCENGINE, CHANNEL_TYPE_DOUBAO_VIDEO):
                raise ValidationError(
                    f"channel {name}: volc_asset is only valid on VolcEngine(45) or DoubaoVideo(54)"
                )
            ak = provider_secret.volc_asset_access_key_id if provider_secret else ""
            sk = provider_secret.volc_asset_secret_key if provider_secret else ""
            if require_secrets and is_selected and (not ak or not sk):
                raise ValidationError(
                    f"channel {name}: missing runtime VolcAsset access_key_id / secret_key for provider {provider_code!r}"
                )
            va_base = str(va_cfg.get("base_url") or "").strip()
            if not va_base.startswith("https://"):
                raise ValidationError(f"channel {name}: volc_asset.base_url must use https://, got {va_base!r}")
            volc_asset_payload = {
                "base_url": va_base,
                "access_key_id": ak,
                "secret_key": sk,
                "project_name": str(va_cfg.get("project_name") or ""),
                "default_group": str(va_cfg.get("default_group") or ""),
                "provider_flavor": str(va_cfg.get("provider_flavor") or ""),
            }

        raw_is_primary = ch.get("is_primary_balance_channel")
        if raw_is_primary is not None and not isinstance(raw_is_primary, bool):
            raise ValidationError(
                f"channel {name}: is_primary_balance_channel must be a boolean, got {raw_is_primary!r}"
            )
        is_primary = True if raw_is_primary is None else raw_is_primary
        plan = ChannelPlan(
            name=name,
            provider_code=provider_code,
            channel_type=channel_type,
            base_url=base_url,
            tag=tag,
            group=group_str,
            models=models_list,
            model_mapping=model_mapping,
            priority=priority,
            weight=weight,
            cost_multiplier=cost_mult_float,
            remark=remark,
            setting=setting,
            settings=settings,
            header_override=header_override,
            param_override=param_override,
            api_key=api_key,
            status=desired_status,
            is_primary_balance_channel=is_primary,
            raw_is_primary_balance_channel=raw_is_primary,
            volc_asset_payload=volc_asset_payload,
        )
        plans.append(plan)
        subchannels_by_provider.setdefault(provider_code, []).append(plan)
        if api_key:
            subchannels_by_key.setdefault(api_key, []).append(plan)

    # Enforce strict mutual exclusion (disjoint models) across same-provider
    # and same-physical-key sub-channels. Business display `tag` may group
    # multiple independent upstream accounts (e.g. 鲸彩 / Logicuary).
    def _assert_disjoint(group_label: str, group_key: str, group_plans: list[ChannelPlan]) -> None:
        if len(group_plans) <= 1:
            return
        seen_models: dict[str, str] = {}
        for plan in group_plans:
            for m in plan.models:
                if m in seen_models:
                    raise ValidationError(
                        f"overlapping model {m!r} across split sub-channels {seen_models[m]!r} "
                        f"and {plan.name!r} sharing {group_label}={group_key!r}; split sub-channels must be strictly mutually exclusive"
                    )
                seen_models[m] = plan.name

    for prov, group_plans in subchannels_by_provider.items():
        _assert_disjoint("provider_code", prov, group_plans)
    for key_val, group_plans in subchannels_by_key.items():
        _assert_disjoint("api_key", mask_secret(key_val), group_plans)

    # Enforce secondary sub-channels sharing a physical provider_code or api_key
    # automatically get `settings.skip_balance_sync = True`, and explicitly set
    # `settings.skip_balance_sync = False` on primary channels so promoting a
    # former secondary channel clears stale `skip_balance_sync: true`.
    def _enforce_single_balance_primary(group_label: str, group_key: str, group_plans: list[ChannelPlan]) -> None:
        if len(group_plans) <= 1:
            if len(group_plans) == 1:
                p = group_plans[0]
                if p.raw_is_primary_balance_channel is False:
                    p.is_primary_balance_channel = False
                elif p.raw_is_primary_balance_channel is True:
                    p.is_primary_balance_channel = True
                p.settings["skip_balance_sync"] = not p.is_primary_balance_channel
            return
        explicit_primaries = [p for p in group_plans if p.raw_is_primary_balance_channel is True]
        if len(explicit_primaries) > 1:
            raise ValidationError(
                f"{group_label} {group_key!r} has multiple primary balance channels: "
                f"{[p.name for p in explicit_primaries]}"
            )
        chosen_primary: ChannelPlan | None = None
        if explicit_primaries:
            chosen_primary = explicit_primaries[0]
        else:
            # Only default to a primary channel when is_primary_balance_channel was omitted (None)
            # and not already demoted; NEVER override explicit False!
            chosen_primary = next(
                (
                    p
                    for p in group_plans
                    if p.raw_is_primary_balance_channel is None and p.is_primary_balance_channel
                ),
                None,
            )
        for plan in group_plans:
            if chosen_primary is not None and plan is chosen_primary:
                plan.is_primary_balance_channel = True
                plan.settings["skip_balance_sync"] = False
            else:
                plan.is_primary_balance_channel = False
                plan.settings["skip_balance_sync"] = True

    for prov, group_plans in subchannels_by_provider.items():
        _enforce_single_balance_primary("provider_code", prov, group_plans)
    for key_val, group_plans in subchannels_by_key.items():
        _enforce_single_balance_primary("api_key", mask_secret(key_val), group_plans)

    # Apply optional CLI subset filters AFTER full cross-channel validation.
    filtered: list[ChannelPlan] = []
    for plan in plans:
        if provider_filter and plan.provider_code not in provider_filter:
            continue
        if channel_filter and plan.name not in channel_filter:
            continue
        filtered.append(plan)
    return filtered


class HTTPTransport:
    """Thin stdlib HTTP transport abstraction (replaceable by mocks in pytest)."""

    def __init__(self, timeout: float = 30.0):
        self.timeout = timeout

    def request(
        self,
        method: str,
        url: str,
        headers: dict[str, str],
        body: bytes | None = None,
    ) -> tuple[int, bytes]:
        req = urllib.request.Request(url=url, data=body, headers=headers, method=method)
        try:
            with urllib.request.urlopen(req, timeout=self.timeout) as resp:
                return resp.status, resp.read()
        except urllib.error.HTTPError as exc:
            return exc.code, exc.read()


class NewAPIChannelClient:
    """Client for new-api channel management & VolcAsset credential endpoints."""

    def __init__(
        self,
        base_url: str,
        admin_token: str,
        *,
        user_id: int | None = None,
        transport: HTTPTransport | Callable[[str, str, dict[str, str], bytes | None], tuple[int, bytes]] | None = None,
    ):
        self.base_url = base_url.rstrip("/")
        self.admin_token = admin_token
        self.user_id = user_id
        self._transport = transport or HTTPTransport()

    def _headers(self) -> dict[str, str]:
        headers = {
            "Authorization": f"Bearer {self.admin_token}",
            "Content-Type": "application/json",
            "Accept": "application/json",
        }
        if self.user_id is not None:
            headers["New-Api-User"] = str(self.user_id)
        return headers

    def _call(self, method: str, path: str, payload: Any | None = None) -> dict[str, Any]:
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
            raise APIError(f"{method} {path} returned non-JSON (HTTP {status_code})", status_code=status_code) from exc

        if status_code >= 400 or (isinstance(data, dict) and data.get("success") is False):
            msg = data.get("message") if isinstance(data, dict) else str(data)
            raise APIError(
                f"{method} {path} failed (HTTP {status_code}): {msg}",
                status_code=status_code,
                body=data,
            )
        return data

    def list_all_channels(self, page_size: int = 100) -> list[dict[str, Any]]:
        """Paginate `GET /api/channel/?p={page}&page_size={page_size}&id_sort=true` until all channels are read."""
        all_items: list[dict[str, Any]] = []
        seen_ids: set[int] = set()
        page = 1
        while True:
            resp = self._call("GET", f"/api/channel/?p={page}&page_size={page_size}&id_sort=true")
            data = resp.get("data") or {}
            items = data.get("items") or []
            total = int(data.get("total") or 0)
            added = 0
            for item in items:
                raw_id = item.get("id") if isinstance(item, Mapping) else None
                if raw_id is not None:
                    int_id = int(raw_id)
                    if int_id in seen_ids:
                        continue
                    seen_ids.add(int_id)
                all_items.append(item)
                added += 1
            if not items or added == 0 or len(all_items) >= total:
                break
            page += 1
        return all_items

    def get_channel(self, channel_id: int) -> dict[str, Any]:
        resp = self._call("GET", f"/api/channel/{channel_id}")
        data = resp.get("data")
        return dict(data) if isinstance(data, Mapping) else {}

    def create_channel(self, plan: ChannelPlan) -> int:
        req = {
            "mode": "single",
            "channel": plan.to_channel_dict(include_status=True),
        }
        resp = self._call("POST", "/api/channel/", req)
        data = resp.get("data") or {}
        channel_id = data.get("id")
        if channel_id is None:
            ids = data.get("ids") or []
            if ids:
                channel_id = ids[0]
        if channel_id is None:
            raise APIError(f"POST /api/channel/ did not return channel id for {plan.name!r}", body=resp)
        return int(channel_id)

    def update_channel(
        self,
        channel_id: int,
        plan: ChannelPlan,
        *,
        existing: Mapping[str, Any] | None = None,
    ) -> dict[str, Any]:
        # Flat PatchChannel payload; `status` MUST be explicitly stripped because
        # controller/channel.go rejects any PUT body containing "status".
        # Merge ONLY script-managed keys onto remote `setting` & `settings` so admin-configured
        # fields (proxy, system_prompt, request_plugins, thinking_to_content,
        # pass_through_body_enabled, plugin_config, etc.) are preserved!
        remote = existing if existing is not None else self.get_channel(channel_id)
        merged_setting = merge_channel_setting_dicts(remote.get("setting"), plan.setting, f"{plan.name}.setting")
        merged_settings = merge_channel_setting_dicts(remote.get("settings"), plan.settings, f"{plan.name}.settings")

        payload = plan.to_channel_dict(include_status=False, channel_id=channel_id)
        payload["setting"] = json.dumps(merged_setting, ensure_ascii=False, separators=(",", ":"))
        payload["settings"] = json.dumps(merged_settings, ensure_ascii=False, separators=(",", ":"))
        payload.pop("status", None)
        assert "status" not in payload, "PUT /api/channel/ must never include status"
        return self._call("PUT", "/api/channel/", payload)

    def update_channel_status(self, channel_id: int, status: int) -> dict[str, Any]:
        return self._call("POST", f"/api/channel/{channel_id}/status", {"status": status})

    def upsert_volc_asset(self, channel_id: int, volc_asset_payload: Mapping[str, Any]) -> dict[str, Any]:
        return self._call("PUT", f"/api/channel/{channel_id}/volc-asset", dict(volc_asset_payload))

    def test_volc_asset(self, channel_id: int) -> dict[str, Any]:
        return self._call("POST", f"/api/channel/{channel_id}/volc-asset/test")


def apply_channel_plans(
    plans: list[ChannelPlan],
    client: NewAPIChannelClient | None,
    *,
    dry_run: bool = False,
    force_status: bool = False,
    verify_volc_asset: bool = False,
    known_secrets: set[str] | None = None,
) -> list[dict[str, Any]]:
    """Idempotently create/update channels and VolcAsset credentials (or produce masked dry-run plan)."""
    target_names = {plan.name for plan in plans}
    existing_by_name: dict[str, dict[str, Any]] = {}
    if client is not None:
        existing_channels = client.list_all_channels()
        for ch in existing_channels:
            ch_name = str(ch.get("name") or "")
            if not ch_name or ch_name not in target_names:
                continue
            if ch_name in existing_by_name:
                raise ValidationError(f"remote server has duplicate channels named {ch_name!r}; resolve manually first")
            existing_by_name[ch_name] = ch

    results: list[dict[str, Any]] = []
    for idx, plan in enumerate(plans):
        existing = existing_by_name.get(plan.name)
        action = "update" if existing is not None else "create"
        channel_id = int(existing["id"]) if existing is not None else None
        existing_status = (
            int(existing["status"])
            if existing is not None and existing.get("status") is not None
            else None
        )
        effective_status = (
            plan.status
            if (existing is None or force_status or existing_status is None)
            else existing_status
        )
        status_preserved = (
            existing is not None
            and not force_status
            and existing_status is not None
            and existing_status != plan.status
        )

        if dry_run:
            entry: dict[str, Any] = {
                "action": action,
                "channel_id": channel_id,
                "name": plan.name,
                "provider_code": plan.provider_code,
                "type": plan.channel_type,
                "base_url": plan.base_url,
                "tag": plan.tag,
                "group": plan.group,
                "priority": plan.priority,
                "weight": plan.weight,
                "cost_multiplier": plan.cost_multiplier,
                "skip_balance_sync": bool(plan.settings.get("skip_balance_sync", False)),
                "status": effective_status,
                "status_preserved": status_preserved,
                "model_count": len(plan.models),
                "models": plan.models,
                "model_mapping": plan.model_mapping,
                "api_key": mask_secret(plan.api_key),
                "has_volc_asset": plan.volc_asset_payload is not None,
            }
            if plan.volc_asset_payload is not None:
                entry["volc_asset"] = sanitize_for_log(plan.volc_asset_payload, known_secrets)
            results.append(sanitize_for_log(entry, known_secrets))
            continue

        if client is None:
            raise ValidationError("HTTP client is required when dry_run is False")

        current_step = "create_channel" if existing is None else "update_channel"
        volc_asset_synced = False
        volc_asset_verified = False
        volc_asset_test_data: Any = None
        try:
            if existing is None:
                channel_id = client.create_channel(plan)
            else:
                assert channel_id is not None
                client.update_channel(channel_id, plan, existing=existing)
                if force_status and existing_status != plan.status:
                    current_step = "update_channel_status"
                    client.update_channel_status(channel_id, plan.status)

            if plan.volc_asset_payload is not None:
                assert channel_id is not None
                current_step = "upsert_volc_asset"
                client.upsert_volc_asset(channel_id, plan.volc_asset_payload)
                volc_asset_synced = True
                if verify_volc_asset:
                    current_step = "verify_volc_asset"
                    test_resp = client.test_volc_asset(channel_id)
                    volc_asset_verified = True
                    volc_asset_test_data = test_resp.get("data")
        except (APIError, ValidationError, OSError) as exc:
            remaining = [p.name for p in plans[idx + 1 :]]
            status_code = exc.status_code if isinstance(exc, APIError) else None
            body = exc.body if isinstance(exc, APIError) else None
            raise PartialImportError(
                f"import failed on channel {plan.name!r} during {current_step} "
                f"({len(results)} channel(s) already applied): {exc}",
                completed=list(results),
                failed_channel=plan.name,
                failed_step=current_step,
                failed_channel_id=channel_id,
                remaining_channels=remaining,
                cause=exc,
                status_code=status_code,
                body=body,
            ) from exc

        res_entry: dict[str, Any] = {
            "action": action,
            "channel_id": channel_id,
            "name": plan.name,
            "type": plan.channel_type,
            "base_url": plan.base_url,
            "priority": plan.priority,
            "status": effective_status,
            "status_preserved": status_preserved,
            "model_count": len(plan.models),
            "api_key": mask_secret(plan.api_key),
            "volc_asset_synced": volc_asset_synced,
        }
        if verify_volc_asset and plan.volc_asset_payload is not None:
            res_entry["volc_asset_verified"] = volc_asset_verified
            res_entry["volc_asset_test"] = volc_asset_test_data
        results.append(sanitize_for_log(res_entry, known_secrets))

    return results


def build_arg_parser() -> argparse.ArgumentParser:
    default_ssot = Path(__file__).resolve().parent / "canonical_models.yaml"
    parser = argparse.ArgumentParser(
        description=(
            "Validate and idempotently import DolphinLitePark canonical channels into new-api. "
            "Creating or updating Type 61 (TaskPlugin) channels requires an admin PAT with "
            "`task_plugin.bind` permission (plus `channel.sensitive.write` for VolcAsset endpoints)."
        )
    )
    parser.add_argument("--ssot", type=Path, default=default_ssot, help="Path to canonical_models.yaml")
    secret_group = parser.add_mutually_exclusive_group()
    secret_group.add_argument(
        "--secrets-json",
        type=Path,
        help="Path to local untracked JSON file mapping provider_code -> credentials",
    )
    secret_group.add_argument(
        "--parse-upstream-md",
        type=Path,
        help="Path to local untracked 上游渠道信息.md (parsed in memory ONLY, never written to disk)",
    )
    parser.add_argument("--base-url", default="", help="Target new-api base URL (e.g. https://api.example.com)")
    parser.add_argument(
        "--admin-token",
        default=os.environ.get("NEW_API_ADMIN_TOKEN", ""),
        help=(
            "Admin PAT/token (or set NEW_API_ADMIN_TOKEN). Must include `task_plugin.bind` "
            "permission to create/update Type 61 TaskPlugin channels."
        ),
    )
    parser.add_argument(
        "--user-id",
        type=int,
        default=None,
        help="Optional legacy New-Api-User header (for legacy access tokens; unused by modern PATs)",
    )
    parser.add_argument(
        "--status",
        type=int,
        default=1,
        choices=(1, 2),
        help="Status for newly created channels (1=enabled, 2=disabled); existing channel status is preserved unless --force-status is passed",
    )
    parser.add_argument(
        "--force-status",
        action="store_true",
        help="Force-update status of existing channels to --status (default preserves existing status so disabled/auto-banned channels stay disabled)",
    )
    parser.add_argument(
        "--verify-volc-asset",
        action="store_true",
        help="After upserting VolcAsset credentials, call POST /api/channel/:id/volc-asset/test to verify live connectivity",
    )
    parser.add_argument("--provider", action="append", default=[], help="Filter by provider_code (repeatable)")
    parser.add_argument("--channel", action="append", default=[], help="Filter by logical channel name (repeatable)")
    parser.add_argument("--dry-run", action="store_true", help="Validate and print masked plan without mutating server")
    parser.add_argument("--validate-only", action="store_true", help="Offline SSOT pre-validation only")
    return parser


def main(argv: list[str] | None = None) -> int:
    parser = build_arg_parser()
    args = parser.parse_args(argv)

    secrets: dict[str, ProviderSecret] | None = None
    known_secrets: set[str] = set()
    try:
        ssot = load_ssot(args.ssot)
        if args.secrets_json:
            secrets = load_secrets_json(args.secrets_json)
        elif args.parse_upstream_md:
            secrets = parse_upstream_markdown_secrets(args.parse_upstream_md)

        known_secrets = collect_secret_values(secrets, [args.admin_token])
        require_secrets = not args.validate_only and (not args.dry_run or secrets is not None)

        plans = build_and_validate_channel_plans(
            ssot,
            secrets,
            require_secrets=require_secrets,
            desired_status=args.status,
            provider_filter=set(args.provider) if args.provider else None,
            channel_filter=set(args.channel) if args.channel else None,
        )

        if args.validate_only:
            summary = {
                "valid": True,
                "canonical_model_count": len(ssot.get("models") or {}),
                "logical_channel_count": len(plans),
                "providers": sorted({p.provider_code for p in plans}),
            }
            print(json.dumps(sanitize_for_log(summary, known_secrets), ensure_ascii=False, indent=2))
            return 0

        client: NewAPIChannelClient | None = None
        if args.base_url:
            if not args.admin_token and not args.dry_run:
                raise ValidationError("--admin-token (or NEW_API_ADMIN_TOKEN) is required for live import")
            if args.admin_token:
                client = NewAPIChannelClient(args.base_url, args.admin_token, user_id=args.user_id)
        elif not args.dry_run:
            raise ValidationError("--base-url is required unless --dry-run or --validate-only is set")

        results = apply_channel_plans(
            plans,
            client,
            dry_run=args.dry_run,
            force_status=args.force_status,
            verify_volc_asset=args.verify_volc_asset,
            known_secrets=known_secrets,
        )
        output = sanitize_for_log(
            {
                "dry_run": args.dry_run,
                "channel_count": len(results),
                "results": results,
            },
            known_secrets,
        )
        print(json.dumps(output, ensure_ascii=False, indent=2))
        return 0
    except PartialImportError as exc:
        safe_summary = sanitize_for_log(exc.to_dict(), known_secrets)
        print(json.dumps(safe_summary, ensure_ascii=False, indent=2), file=sys.stderr)
        return 1
    except (ValidationError, APIError, OSError, yaml.YAMLError, json.JSONDecodeError) as exc:
        safe_msg = sanitize_for_log(str(exc), known_secrets)
        print(f"ERROR: {safe_msg}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    raise SystemExit(main())
