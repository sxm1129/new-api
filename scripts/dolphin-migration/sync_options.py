#!/usr/bin/env python3
"""Idempotent additive system-option synchronizer for DolphinLitePark -> new-api.

Synchronizes SSOT group visibility ratios, per-tier special usable groups,
reasoning-suffix blacklists, and optional smart-routing / retry settings from
`canonical_models.yaml` into new-api via `GET /api/option/` and `PUT /api/option/`.

Key guarantees:
- Read -> Merge -> Diff -> Write (additive only): never wipes operator-managed
  custom groups, custom group ratios, or existing blacklist entries.
- Privilege-isolation invariant (Group Mode A default): NEVER injects privileged
  groups (`authorized`, `internal`) into global `UserUsableGroups`. They are
  granted only through `group_ratio_setting.group_special_usable_group`.
- Ordering-safe for server-side `DefaultUseAutoGroup` validation:
  * Enabling `--enable-auto-group` writes `GroupRatio` -> `UserUsableGroups` ->
    `AutoGroups` -> `DefaultUseAutoGroup`.
  * Disabling `--disable-auto-group` writes `DefaultUseAutoGroup=false` first.
- Safe by default: dry-run unless `--apply` is passed; optional pre-change
  rollback snapshot via `--snapshot-out`; optional post-apply `--verify`.
"""

from __future__ import annotations

import argparse
import copy
import json
import math
import os
import sys
import urllib.error
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any, Callable, Mapping

import yaml

SCRIPT_DIR = Path(__file__).resolve().parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

from import_channels import (
    APIError,
    HTTPTransport,
    ValidationError,
    load_ssot,
    sanitize_for_log,
)

OPTION_GROUP_RATIO = "GroupRatio"
OPTION_USER_USABLE_GROUPS = "UserUsableGroups"
OPTION_GROUP_SPECIAL_USABLE_GROUP = "group_ratio_setting.group_special_usable_group"
OPTION_AUTO_GROUPS = "AutoGroups"
OPTION_DEFAULT_USE_AUTO_GROUP = "DefaultUseAutoGroup"
OPTION_THINKING_BLACKLIST = "global.thinking_model_blacklist"
OPTION_EFFORT_TAIL_IDS = "global.effort_tail_model_ids"
OPTION_SMART_ROUTING_STRATEGY = "smart_routing_setting.strategy"
OPTION_RETRY_TIMES = "RetryTimes"

VALID_SMART_ROUTING_STRATEGIES = frozenset(
    {"weighted_random", "adaptive_ewma", "latency_p2c", "cost_first"}
)

DEFAULT_GROUP_DESCRIPTIONS: dict[str, str] = {
    "default": "Default group",
    "authorized": "Authorized group",
    "internal": "Internal group",
    "auto": "Auto group",
}


class PartialOptionSyncError(APIError):
    """Raised when `--apply` fails mid-run, preserving completed changes."""

    def __init__(self, message: str, *, failed_key: str, report: OptionSyncReport):
        super().__init__(message)
        self.failed_key = failed_key
        self.report = report


@dataclass(frozen=True)
class SSOTOptionSpec:
    all_groups: tuple[str, ...]
    public_groups: tuple[str, ...]
    privileged_groups: frozenset[str]
    special_usable_groups: dict[str, dict[str, str]]
    thinking_model_blacklist: tuple[str, ...]
    effort_tail_model_ids: tuple[str, ...]


@dataclass(frozen=True)
class OptionChange:
    key: str
    old_value: str | None
    new_value: str
    summary: str

    def to_dict(self) -> dict[str, Any]:
        return {
            "option_name": self.key,
            "old_value": self.old_value,
            "new_value": self.new_value,
            "summary": self.summary,
        }


@dataclass
class OptionSyncPlan:
    changes: list[OptionChange] = field(default_factory=list)
    unchanged_keys: list[str] = field(default_factory=list)
    warnings: list[str] = field(default_factory=list)
    snapshot: dict[str, str] = field(default_factory=dict)

    def to_dict(self) -> dict[str, Any]:
        return {
            "change_count": len(self.changes),
            "changes": [c.to_dict() for c in self.changes],
            "unchanged_keys": list(self.unchanged_keys),
            "warnings": list(self.warnings),
        }


@dataclass
class OptionSyncReport:
    mode: str
    applied: bool
    changes: list[OptionChange] = field(default_factory=list)
    applied_keys: list[str] = field(default_factory=list)
    unchanged_keys: list[str] = field(default_factory=list)
    warnings: list[str] = field(default_factory=list)
    verified: bool | None = None
    remaining_diffs_after_verify: int | None = None

    def to_dict(self) -> dict[str, Any]:
        return {
            "mode": self.mode,
            "applied": self.applied,
            "change_count": len(self.changes),
            "applied_keys": list(self.applied_keys),
            "unchanged_keys": list(self.unchanged_keys),
            "warnings": list(self.warnings),
            "verified": self.verified,
            "remaining_diffs_after_verify": self.remaining_diffs_after_verify,
            "changes": [c.to_dict() for c in self.changes],
        }


def _split_csv_groups(raw: Any, label: str) -> list[str]:
    if not isinstance(raw, str) or not raw.strip():
        raise ValidationError(f"visibility_to_groups.{label} must be a non-empty comma-separated string")
    groups: list[str] = []
    seen: set[str] = set()
    for part in raw.split(","):
        name = part.strip()
        if not name:
            raise ValidationError(f"visibility_to_groups.{label} contains an empty group segment: {raw!r}")
        if name == "auto":
            raise ValidationError(f"visibility_to_groups.{label} must not contain reserved group 'auto'")
        if name not in seen:
            seen.add(name)
            groups.append(name)
    return groups


def _parse_string_list(raw: Any, field_name: str) -> list[str]:
    if raw is None:
        return []
    if not isinstance(raw, list):
        raise ValidationError(f"{field_name} must be a list of strings")
    result: list[str] = []
    seen: set[str] = set()
    for item in raw:
        if not isinstance(item, str) or not item.strip():
            raise ValidationError(f"{field_name} contains invalid entry: {item!r}")
        trimmed = item.strip()
        if trimmed not in seen:
            seen.add(trimmed)
            result.append(trimmed)
    return result


def extract_ssot_option_spec(ssot: Mapping[str, Any]) -> SSOTOptionSpec:
    """Validate and extract group visibility and reasoning-suffix blacklists from SSOT."""
    vis_cfg = ssot.get("visibility_to_groups")
    if not isinstance(vis_cfg, Mapping):
        raise ValidationError("SSOT missing required mapping 'visibility_to_groups'")

    public_tier = _split_csv_groups(vis_cfg.get("public_plaza"), "public_plaza")
    auth_tier = _split_csv_groups(vis_cfg.get("authorized_only"), "authorized_only")
    internal_tier = _split_csv_groups(vis_cfg.get("internal_only"), "internal_only")

    if not set(internal_tier).issubset(set(auth_tier)):
        raise ValidationError(
            f"internal_only groups {internal_tier} must be a subset of authorized_only groups {auth_tier}"
        )
    if not set(auth_tier).issubset(set(public_tier)):
        raise ValidationError(
            f"authorized_only groups {auth_tier} must be a subset of public_plaza groups {public_tier}"
        )

    privileged = frozenset(auth_tier) | frozenset(internal_tier)
    public_base = tuple(g for g in public_tier if g not in privileged)
    if not public_base:
        raise ValidationError("visibility_to_groups.public_plaza must contain at least one non-privileged base group")

    all_groups = tuple(public_tier)
    special_usable: dict[str, dict[str, str]] = {}
    for auth_group in auth_tier:
        if auth_group in internal_tier:
            continue
        special_usable[auth_group] = {
            auth_group: DEFAULT_GROUP_DESCRIPTIONS.get(auth_group, auth_group),
        }
    for internal_group in internal_tier:
        grants: dict[str, str] = {}
        for granted in auth_tier:
            grants[granted] = DEFAULT_GROUP_DESCRIPTIONS.get(granted, granted)
        special_usable[internal_group] = grants

    blacklist_cfg = ssot.get("reasoning_suffix_blacklist") or {}
    if not isinstance(blacklist_cfg, Mapping):
        raise ValidationError("SSOT 'reasoning_suffix_blacklist' must be a mapping")

    thinking_blacklist = tuple(
        _parse_string_list(blacklist_cfg.get("thinking_model_blacklist"), "reasoning_suffix_blacklist.thinking_model_blacklist")
    )
    effort_tails = tuple(
        _parse_string_list(blacklist_cfg.get("effort_tail_model_ids"), "reasoning_suffix_blacklist.effort_tail_model_ids")
    )

    return SSOTOptionSpec(
        all_groups=all_groups,
        public_groups=public_base,
        privileged_groups=privileged,
        special_usable_groups=special_usable,
        thinking_model_blacklist=thinking_blacklist,
        effort_tail_model_ids=effort_tails,
    )


def _decode_json_object(raw: str | None, key: str) -> dict[str, Any]:
    if raw is None or not raw.strip():
        return {}
    try:
        parsed = json.loads(raw)
    except json.JSONDecodeError as exc:
        raise ValidationError(f"remote option {key!r} is not valid JSON: {exc}") from exc
    if not isinstance(parsed, dict):
        raise ValidationError(f"remote option {key!r} must be a JSON object, got {type(parsed).__name__}")
    return parsed


def _decode_json_string_list(raw: str | None, key: str) -> list[str]:
    if raw is None or not raw.strip():
        return []
    try:
        parsed = json.loads(raw)
    except json.JSONDecodeError as exc:
        raise ValidationError(f"remote option {key!r} is not valid JSON: {exc}") from exc
    if not isinstance(parsed, list) or not all(isinstance(item, str) for item in parsed):
        raise ValidationError(f"remote option {key!r} must be a JSON string array")
    return list(parsed)


def _parse_group_ratio_defaults(raw: Mapping[str, Any] | None) -> dict[str, float | int]:
    if not raw:
        return {}
    cleaned: dict[str, float | int] = {}
    for group, val in raw.items():
        if not isinstance(group, str) or not group.strip() or "," in group:
            raise ValidationError(f"invalid group name in group_ratio_defaults: {group!r}")
        if isinstance(val, bool) or not isinstance(val, (int, float)):
            raise ValidationError(f"group ratio for {group!r} must be numeric, got {val!r}")
        if math.isnan(val) or math.isinf(val) or val < 0:
            raise ValidationError(f"group ratio for {group!r} must be finite and >= 0, got {val!r}")
        cleaned[group.strip()] = val
    return cleaned


def _serialize_json(obj: Any) -> str:
    return json.dumps(obj, ensure_ascii=False, separators=(",", ":"))


def _merge_string_list_additive(existing: list[str], required: tuple[str, ...]) -> tuple[list[str], list[str]]:
    merged = list(existing)
    seen = set(existing)
    added: list[str] = []
    for item in required:
        if item not in seen:
            seen.add(item)
            merged.append(item)
            added.append(item)
    return merged, added


def build_option_sync_plan(
    ssot: Mapping[str, Any],
    remote_options: Mapping[str, str],
    *,
    enable_auto_group: bool = False,
    disable_auto_group: bool = False,
    group_ratio_defaults: Mapping[str, Any] | None = None,
    routing_strategy: str | None = None,
    retry_times: int | None = None,
) -> OptionSyncPlan:
    """Compute an idempotent, additive option update plan against remote options."""
    if enable_auto_group and disable_auto_group:
        raise ValidationError("--enable-auto-group and --disable-auto-group are mutually exclusive")
    if routing_strategy is not None and routing_strategy not in VALID_SMART_ROUTING_STRATEGIES:
        raise ValidationError(
            f"invalid routing_strategy {routing_strategy!r}; expected one of {sorted(VALID_SMART_ROUTING_STRATEGIES)}"
        )
    if retry_times is not None and (isinstance(retry_times, bool) or not isinstance(retry_times, int) or retry_times < 0):
        raise ValidationError(f"retry_times must be a non-negative integer, got {retry_times!r}")

    spec = extract_ssot_option_spec(ssot)
    ratio_defaults = _parse_group_ratio_defaults(group_ratio_defaults)
    plan = OptionSyncPlan()

    managed_keys = [
        OPTION_GROUP_RATIO,
        OPTION_USER_USABLE_GROUPS,
        OPTION_GROUP_SPECIAL_USABLE_GROUP,
        OPTION_AUTO_GROUPS,
        OPTION_DEFAULT_USE_AUTO_GROUP,
        OPTION_THINKING_BLACKLIST,
        OPTION_EFFORT_TAIL_IDS,
    ]
    if routing_strategy is not None:
        managed_keys.append(OPTION_SMART_ROUTING_STRATEGY)
    if retry_times is not None:
        managed_keys.append(OPTION_RETRY_TIMES)

    for key in managed_keys:
        if key in remote_options:
            plan.snapshot[key] = remote_options[key]

    staged_changes: dict[str, OptionChange] = {}

    def record_change(key: str, old_raw: str | None, new_raw: str, changed: bool, summary: str) -> None:
        if changed:
            staged_changes[key] = OptionChange(key=key, old_value=old_raw, new_value=new_raw, summary=summary)
        else:
            plan.unchanged_keys.append(key)

    # 1. GroupRatio (additive: preserve existing ratios, add missing SSOT visibility groups)
    remote_ratios_raw = remote_options.get(OPTION_GROUP_RATIO)
    remote_ratios = _decode_json_object(remote_ratios_raw, OPTION_GROUP_RATIO)
    merged_ratios = copy.deepcopy(remote_ratios)
    added_ratios: list[str] = []
    for group in spec.all_groups:
        if group not in merged_ratios:
            merged_ratios[group] = ratio_defaults.get(group, 1)
            added_ratios.append(f"{group}={merged_ratios[group]}")
    record_change(
        OPTION_GROUP_RATIO,
        remote_ratios_raw,
        _serialize_json(merged_ratios),
        merged_ratios != remote_ratios,
        f"add missing group ratios: {', '.join(added_ratios)}",
    )

    # 2. UserUsableGroups (additive for public base groups ONLY; NEVER inject privileged groups)
    remote_usable_raw = remote_options.get(OPTION_USER_USABLE_GROUPS)
    remote_usable = _decode_json_object(remote_usable_raw, OPTION_USER_USABLE_GROUPS)
    for priv in sorted(spec.privileged_groups):
        if priv in remote_usable:
            plan.warnings.append(
                f"SECURITY WARNING: remote UserUsableGroups already exposes privileged group {priv!r} globally; "
                "ordinary 'default' users can bind tokens to it unless removed manually."
            )
    merged_usable = copy.deepcopy(remote_usable)
    added_usable: list[str] = []
    for pub_group in spec.public_groups:
        if pub_group not in merged_usable:
            merged_usable[pub_group] = DEFAULT_GROUP_DESCRIPTIONS.get(pub_group, pub_group)
            added_usable.append(pub_group)
    if enable_auto_group and "auto" not in merged_usable:
        merged_usable["auto"] = DEFAULT_GROUP_DESCRIPTIONS["auto"]
        added_usable.append("auto")

    # Fail-closed guard: this script must never introduce a privileged group globally.
    newly_introduced_privileged = (set(merged_usable) - set(remote_usable)) & spec.privileged_groups
    if newly_introduced_privileged:
        raise ValidationError(
            f"refusing to expose privileged groups globally in UserUsableGroups: {sorted(newly_introduced_privileged)}"
        )

    record_change(
        OPTION_USER_USABLE_GROUPS,
        remote_usable_raw,
        _serialize_json(merged_usable),
        merged_usable != remote_usable,
        f"add public usable groups: {', '.join(added_usable)}",
    )

    # 3. group_ratio_setting.group_special_usable_group (per-tier privilege grants)
    remote_special_raw = remote_options.get(OPTION_GROUP_SPECIAL_USABLE_GROUP)
    remote_special = _decode_json_object(remote_special_raw, OPTION_GROUP_SPECIAL_USABLE_GROUP)
    merged_special = copy.deepcopy(remote_special)
    added_special: list[str] = []
    for user_group, grants in spec.special_usable_groups.items():
        current_entry = merged_special.get(user_group)
        if current_entry is None:
            current_entry = {}
            merged_special[user_group] = current_entry
        elif not isinstance(current_entry, dict):
            raise ValidationError(
                f"remote {OPTION_GROUP_SPECIAL_USABLE_GROUP}[{user_group!r}] must be a JSON object"
            )
        for target_group, desc in grants.items():
            if f"-:{target_group}" in current_entry:
                raise ValidationError(
                    f"remote {OPTION_GROUP_SPECIAL_USABLE_GROUP}[{user_group!r}] contains conflicting exclusion "
                    f"'-:{target_group}'; remove it manually before syncing to avoid non-deterministic group access"
                )
            if target_group not in current_entry and f"+:{target_group}" not in current_entry:
                current_entry[target_group] = desc
                added_special.append(f"{user_group}->{target_group}")
    record_change(
        OPTION_GROUP_SPECIAL_USABLE_GROUP,
        remote_special_raw,
        _serialize_json(merged_special),
        merged_special != remote_special,
        f"add tiered special usable groups: {', '.join(added_special)}",
    )

    # 4. AutoGroups & DefaultUseAutoGroup (Mode A default leaves existing value untouched unless flag passed)
    remote_auto_raw = remote_options.get(OPTION_AUTO_GROUPS)
    remote_auto = _decode_json_string_list(remote_auto_raw, OPTION_AUTO_GROUPS)
    remote_default_auto_raw = remote_options.get(OPTION_DEFAULT_USE_AUTO_GROUP)
    remote_default_auto = (remote_default_auto_raw or "false").strip().lower() == "true"

    reconcile_broken_auto = False
    if enable_auto_group:
        merged_auto, added_auto = _merge_string_list_additive(remote_auto, spec.public_groups)
        remote_has_selectable = any(
            g in remote_usable and g in remote_ratios and g != "auto"
            for g in remote_auto
        )
        remote_auto_broken = remote_default_auto and (
            "auto" not in remote_usable or not remote_has_selectable
        )
        reconcile_broken_auto = remote_auto_broken
        record_change(
            OPTION_AUTO_GROUPS,
            remote_auto_raw,
            _serialize_json(merged_auto),
            merged_auto != remote_auto,
            f"add auto groups: {', '.join(added_auto)}",
        )
        record_change(
            OPTION_DEFAULT_USE_AUTO_GROUP,
            remote_default_auto_raw,
            "true",
            not remote_default_auto or remote_auto_broken,
            "enable DefaultUseAutoGroup (Mode B)",
        )
    elif disable_auto_group:
        plan.unchanged_keys.append(OPTION_AUTO_GROUPS)
        record_change(
            OPTION_DEFAULT_USE_AUTO_GROUP,
            remote_default_auto_raw,
            "false",
            remote_default_auto,
            "disable DefaultUseAutoGroup (Mode A)",
        )
    else:
        plan.unchanged_keys.append(OPTION_AUTO_GROUPS)
        plan.unchanged_keys.append(OPTION_DEFAULT_USE_AUTO_GROUP)
        if remote_default_auto and "auto" not in merged_usable:
            plan.warnings.append(
                "CONFIGURATION WARNING: remote DefaultUseAutoGroup is 'true', but 'auto' is missing from "
                "UserUsableGroups; pass --disable-auto-group (Mode A) or --enable-auto-group (Mode B) to reconcile."
            )

    # 5. Reasoning suffix blacklists (additive union preserving existing order)
    remote_thinking_raw = remote_options.get(OPTION_THINKING_BLACKLIST)
    remote_thinking = _decode_json_string_list(remote_thinking_raw, OPTION_THINKING_BLACKLIST)
    merged_thinking, added_thinking = _merge_string_list_additive(remote_thinking, spec.thinking_model_blacklist)
    record_change(
        OPTION_THINKING_BLACKLIST,
        remote_thinking_raw,
        _serialize_json(merged_thinking),
        merged_thinking != remote_thinking,
        f"add thinking_model_blacklist entries: {', '.join(added_thinking)}",
    )

    remote_effort_raw = remote_options.get(OPTION_EFFORT_TAIL_IDS)
    remote_effort = _decode_json_string_list(remote_effort_raw, OPTION_EFFORT_TAIL_IDS)
    merged_effort, added_effort = _merge_string_list_additive(remote_effort, spec.effort_tail_model_ids)
    record_change(
        OPTION_EFFORT_TAIL_IDS,
        remote_effort_raw,
        _serialize_json(merged_effort),
        merged_effort != remote_effort,
        f"add effort_tail_model_ids entries: {', '.join(added_effort)}",
    )

    # 6. Optional routing profile
    if routing_strategy is not None:
        remote_strategy_raw = remote_options.get(OPTION_SMART_ROUTING_STRATEGY)
        record_change(
            OPTION_SMART_ROUTING_STRATEGY,
            remote_strategy_raw,
            routing_strategy,
            (remote_strategy_raw or "").strip() != routing_strategy,
            f"set smart_routing_setting.strategy={routing_strategy}",
        )

    if retry_times is not None:
        remote_retry_raw = remote_options.get(OPTION_RETRY_TIMES)
        desired_retry = str(retry_times)
        record_change(
            OPTION_RETRY_TIMES,
            remote_retry_raw,
            desired_retry,
            (remote_retry_raw or "").strip() != desired_retry,
            f"set RetryTimes={desired_retry}",
        )

    # Deterministic dependency-safe write order:
    # - Disabling DefaultUseAutoGroup happens first (before any group updates).
    # - Reconciling a pre-existing broken DefaultUseAutoGroup=true temporarily
    #   disables it first, applies GroupRatio/UserUsableGroups/AutoGroups, then
    #   re-enables DefaultUseAutoGroup=true so strict single-key validation passes.
    # - Enabling DefaultUseAutoGroup happens only AFTER GroupRatio, UserUsableGroups, and AutoGroups.
    if reconcile_broken_auto:
        plan.changes.append(
            OptionChange(
                key=OPTION_DEFAULT_USE_AUTO_GROUP,
                old_value=remote_default_auto_raw,
                new_value="false",
                summary="temporarily disable broken DefaultUseAutoGroup before reconciling group options",
            )
        )
    if disable_auto_group:
        ordered_keys = [
            OPTION_DEFAULT_USE_AUTO_GROUP,
            OPTION_GROUP_RATIO,
            OPTION_USER_USABLE_GROUPS,
            OPTION_GROUP_SPECIAL_USABLE_GROUP,
            OPTION_AUTO_GROUPS,
            OPTION_THINKING_BLACKLIST,
            OPTION_EFFORT_TAIL_IDS,
            OPTION_SMART_ROUTING_STRATEGY,
            OPTION_RETRY_TIMES,
        ]
    else:
        ordered_keys = [
            OPTION_GROUP_RATIO,
            OPTION_USER_USABLE_GROUPS,
            OPTION_AUTO_GROUPS,
            OPTION_DEFAULT_USE_AUTO_GROUP,
            OPTION_GROUP_SPECIAL_USABLE_GROUP,
            OPTION_THINKING_BLACKLIST,
            OPTION_EFFORT_TAIL_IDS,
            OPTION_SMART_ROUTING_STRATEGY,
            OPTION_RETRY_TIMES,
        ]

    for key in ordered_keys:
        if key in staged_changes:
            plan.changes.append(staged_changes[key])

    return plan


class NewAPIOptionClient:
    """RootAuth client for `GET /api/option/` and `PUT /api/option/`."""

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
        try:
            if callable(self._transport):
                status_code, raw_bytes = self._transport(method, url, self._headers(), body)
            else:
                status_code, raw_bytes = self._transport.request(method, url, self._headers(), body)
        except (urllib.error.URLError, TimeoutError, OSError) as exc:
            raise APIError(f"{method} {path} transport error: {exc}") from exc

        try:
            data = json.loads(raw_bytes.decode("utf-8")) if raw_bytes else {}
        except (UnicodeDecodeError, json.JSONDecodeError) as exc:
            raise APIError(
                f"{method} {path} returned non-JSON (HTTP {status_code})",
                status_code=status_code,
            ) from exc

        if not isinstance(data, dict):
            raise APIError(
                f"{method} {path} returned non-object JSON payload (HTTP {status_code})",
                status_code=status_code,
            )

        if status_code >= 400 or data.get("success") is False:
            msg = data.get("message")
            raise APIError(
                f"{method} {path} failed (HTTP {status_code}): {msg}",
                status_code=status_code,
                body=data,
            )
        return data

    def get_options(self) -> dict[str, str]:
        resp = self._call("GET", "/api/option/")
        items = resp.get("data") or []
        if not isinstance(items, list):
            raise APIError("GET /api/option/ returned unexpected 'data' payload", body=resp)
        options: dict[str, str] = {}
        for item in items:
            if isinstance(item, Mapping) and isinstance(item.get("key"), str):
                val = item.get("value")
                options[item["key"]] = "" if val is None else str(val)
        return options

    def update_option(self, key: str, value: str) -> None:
        self._call("PUT", "/api/option/", {"key": key, "value": value})


def sync_options(
    ssot: Mapping[str, Any],
    client: NewAPIOptionClient,
    *,
    apply: bool = False,
    verify: bool = False,
    enable_auto_group: bool = False,
    disable_auto_group: bool = False,
    group_ratio_defaults: Mapping[str, Any] | None = None,
    routing_strategy: str | None = None,
    retry_times: int | None = None,
    snapshot_out: Path | str | None = None,
) -> OptionSyncReport:
    """Fetch remote options, build additive plan, optionally snapshot/apply/verify."""
    remote_before = client.get_options()
    plan = build_option_sync_plan(
        ssot,
        remote_before,
        enable_auto_group=enable_auto_group,
        disable_auto_group=disable_auto_group,
        group_ratio_defaults=group_ratio_defaults,
        routing_strategy=routing_strategy,
        retry_times=retry_times,
    )

    if snapshot_out is not None:
        snapshot_path = Path(snapshot_out)
        snapshot_path.parent.mkdir(parents=True, exist_ok=True)
        snapshot_path.write_text(
            json.dumps(plan.snapshot, ensure_ascii=False, indent=2, sort_keys=True) + "\n",
            encoding="utf-8",
        )

    mode = "mode_b_auto" if enable_auto_group else "mode_a_tiered"
    report = OptionSyncReport(
        mode=mode,
        applied=apply,
        changes=list(plan.changes),
        unchanged_keys=list(plan.unchanged_keys),
        warnings=list(plan.warnings),
    )

    if not apply:
        return report

    for change in plan.changes:
        try:
            client.update_option(change.key, change.new_value)
        except APIError as exc:
            raise PartialOptionSyncError(
                f"failed to apply option {change.key!r} after {len(report.applied_keys)} completed write(s): {exc}",
                failed_key=change.key,
                report=report,
            ) from exc
        report.applied_keys.append(change.key)

    if verify:
        remote_after = client.get_options()
        recheck = build_option_sync_plan(
            ssot,
            remote_after,
            enable_auto_group=enable_auto_group,
            disable_auto_group=disable_auto_group,
            group_ratio_defaults=group_ratio_defaults,
            routing_strategy=routing_strategy,
            retry_times=retry_times,
        )
        report.remaining_diffs_after_verify = len(recheck.changes)
        report.verified = len(recheck.changes) == 0

    return report


def build_arg_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        description="Idempotently merge SSOT visibility groups, suffix blacklists, and routing options into new-api."
    )
    parser.add_argument(
        "--ssot",
        type=Path,
        default=SCRIPT_DIR / "canonical_models.yaml",
        help="Path to canonical_models.yaml SSOT (default: %(default)s)",
    )
    parser.add_argument(
        "--base-url",
        default=os.environ.get("NEW_API_BASE_URL", ""),
        help="Target new-api base URL (or env NEW_API_BASE_URL)",
    )
    parser.add_argument(
        "--admin-token",
        default=os.environ.get("NEW_API_ADMIN_TOKEN", ""),
        help="Root/Admin access token for /api/option/ (or env NEW_API_ADMIN_TOKEN)",
    )
    parser.add_argument(
        "--user-id",
        default=os.environ.get("NEW_API_USER_ID", ""),
        help="Optional New-Api-User header value (or env NEW_API_USER_ID)",
    )
    mode_group = parser.add_mutually_exclusive_group()
    mode_group.add_argument(
        "--enable-auto-group",
        action="store_true",
        help="Mode B: add 'auto' to UserUsableGroups, merge AutoGroups, and set DefaultUseAutoGroup=true.",
    )
    mode_group.add_argument(
        "--disable-auto-group",
        action="store_true",
        help="Mode A explicit reconcile: set DefaultUseAutoGroup=false before updating group options.",
    )
    parser.add_argument(
        "--group-ratio-defaults",
        default=None,
        help="Optional JSON object overriding default ratios for newly added groups (e.g. '{\"authorized\":1,\"internal\":1}').",
    )
    parser.add_argument(
        "--routing-strategy",
        choices=sorted(VALID_SMART_ROUTING_STRATEGIES),
        default=None,
        help="Optional smart_routing_setting.strategy to apply (e.g. cost_first).",
    )
    parser.add_argument(
        "--retry-times",
        type=int,
        default=None,
        help="Optional RetryTimes integer to apply (e.g. 2).",
    )
    parser.add_argument(
        "--apply",
        action="store_true",
        help="Actually write changes via PUT /api/option/ (default is dry-run).",
    )
    parser.add_argument(
        "--verify",
        action="store_true",
        help="After --apply, re-fetch GET /api/option/ and assert zero remaining diff.",
    )
    parser.add_argument(
        "--snapshot-out",
        type=Path,
        default=None,
        help="Optional path to write pre-change remote options snapshot JSON for rollback.",
    )
    parser.add_argument(
        "--report-json",
        type=Path,
        default=None,
        help="Optional path to write sanitized JSON report.",
    )
    return parser


def main(
    argv: list[str] | None = None,
    *,
    transport: HTTPTransport | Callable[[str, str, dict[str, str], bytes | None], tuple[int, bytes]] | None = None,
) -> int:
    parser = build_arg_parser()
    args = parser.parse_args(argv)

    if not args.base_url:
        parser.error("--base-url (or NEW_API_BASE_URL) is required")
    if not args.admin_token:
        parser.error("--admin-token (or NEW_API_ADMIN_TOKEN) is required")

    user_id: int | None = None
    raw_user_id = str(args.user_id).strip() if args.user_id is not None else ""
    if raw_user_id:
        try:
            user_id = int(raw_user_id)
        except ValueError:
            parser.error(f"--user-id / NEW_API_USER_ID must be an integer, got {raw_user_id!r}")

    ratio_defaults: dict[str, Any] | None = None
    if args.group_ratio_defaults:
        try:
            parsed = json.loads(args.group_ratio_defaults)
        except json.JSONDecodeError as exc:
            parser.error(f"--group-ratio-defaults is not valid JSON: {exc}")
        if not isinstance(parsed, dict):
            parser.error("--group-ratio-defaults must be a JSON object")
        ratio_defaults = parsed

    known_secrets = {args.admin_token}
    try:
        ssot = load_ssot(args.ssot)
        client = NewAPIOptionClient(args.base_url, args.admin_token, user_id=user_id, transport=transport)
        report = sync_options(
            ssot,
            client,
            apply=args.apply,
            verify=args.verify,
            enable_auto_group=args.enable_auto_group,
            disable_auto_group=args.disable_auto_group,
            group_ratio_defaults=ratio_defaults,
            routing_strategy=args.routing_strategy,
            retry_times=args.retry_times,
            snapshot_out=args.snapshot_out,
        )
    except PartialOptionSyncError as exc:
        failure_payload = sanitize_for_log(
            {
                "success": False,
                "error": str(exc),
                "failed_option": exc.failed_key,
                **exc.report.to_dict(),
            },
            known_secrets=known_secrets,
        )
        if args.report_json:
            args.report_json.parent.mkdir(parents=True, exist_ok=True)
            args.report_json.write_text(
                json.dumps(failure_payload, ensure_ascii=False, indent=2) + "\n",
                encoding="utf-8",
            )
        print(json.dumps(failure_payload, ensure_ascii=False, indent=2), file=sys.stderr)
        return 1
    except (ValidationError, APIError, OSError, yaml.YAMLError, json.JSONDecodeError) as exc:
        error_payload = sanitize_for_log(
            {"success": False, "error": str(exc)},
            known_secrets=known_secrets,
        )
        print(json.dumps(error_payload, ensure_ascii=False, indent=2), file=sys.stderr)
        return 1

    safe_report = sanitize_for_log(report.to_dict(), known_secrets=known_secrets)
    if args.report_json:
        args.report_json.parent.mkdir(parents=True, exist_ok=True)
        args.report_json.write_text(
            json.dumps(safe_report, ensure_ascii=False, indent=2) + "\n",
            encoding="utf-8",
        )
    print(json.dumps(safe_report, ensure_ascii=False, indent=2))
    if args.apply and args.verify and not report.verified:
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
