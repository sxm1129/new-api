#!/usr/bin/env python3
"""Strong-validation idempotent model & vendor metadata synchronizer for DolphinLitePark -> new-api.

Key guarantees:
- 100% coverage & fail-fast gate: every canonical model in `canonical_models.yaml`
  must resolve to complete metadata (vendor, icon, description, status) before any
  remote write occurs.
- Unified canonical brand vendors: collapses fragmented upstream vendor names
  (e.g. `Alibaba Token Plan`, `Alibaba (China)`, `Volcengine Ark Coding Plan`,
  `MiniMax (minimax.io)`) into clean canonical brand entries.
- Safe by default:
  * Dry-run by default unless `--apply` is explicitly passed.
  * Never touches channel configurations (`remove_from_channels=False`) or model
    pricing (`remove_pricing=False`).
  * Skips admin-locked records (`sync_official == 0`) unless `--force-locked`.
  * Deletes unused non-SSOT exact metadata ONLY when `--prune` is explicitly
    passed, and NEVER deletes models configured on any channel (including disabled
    channels) or wildcard rules (`name_rule != 0`).
- Backward compatible with older new-api servers lacking `GET /api/models/unused`
  by falling back to `configured_channel_count == 0` from paginated `GET /api/models/`.
"""

from __future__ import annotations

import argparse
import json
import os
import sys
import time
import urllib.error
import urllib.parse
import urllib.request
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any, Callable, Mapping

import yaml

SCRIPT_DIR = Path(__file__).resolve().parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

from import_channels import APIError, HTTPTransport, ValidationError, load_ssot, sanitize_for_log

DEFAULT_UPSTREAM_BASE = "https://basellm.github.io/llm-metadata"
DEFAULT_LOCALE = "zh"
DEFAULT_PAGE_SIZE = 100
DELETE_BATCH_SIZE = 500
NAME_RULE_EXACT = 0
ALLOWED_VISIBILITIES = frozenset({"public_plaza", "authorized_only", "internal_only"})
CUSTOM_FRONTEND_ICONS = frozenset({"Wan", "SGLang", "Sub2API"})
DEFAULT_LOBE_TOC_PATH = SCRIPT_DIR.parent.parent / "web" / "node_modules" / "@lobehub" / "icons" / "es" / "toc.json"


class PartialMetadataSyncError(APIError):
    """Raised when `--apply` fails mid-run, carrying structured progress of completed writes."""

    def __init__(self, message: str, *, failed_item: str, report: MetadataSyncReport):
        super().__init__(message)
        self.failed_item = failed_item
        self.report = report


@dataclass(frozen=True)
class VendorPlan:
    name: str
    icon: str
    description: str = ""
    status: int = 1


@dataclass(frozen=True)
class ModelMetadataPlan:
    model_name: str
    vendor: str
    icon: str
    description: str
    tags: str
    status: int
    name_rule: int = NAME_RULE_EXACT
    endpoints: str = ""
    source: str = "upstream"  # upstream | upstream_alias | custom
    upstream_name: str | None = None


@dataclass
class MetadataSyncReport:
    mode: str
    vendors_created: list[str] = field(default_factory=list)
    vendors_updated: list[str] = field(default_factory=list)
    vendors_unchanged: int = 0
    vendors_pruned: list[str] = field(default_factory=list)
    models_created: list[str] = field(default_factory=list)
    models_updated: list[str] = field(default_factory=list)
    models_updated_fields: dict[str, list[str]] = field(default_factory=dict)
    models_unchanged: int = 0
    models_locked_skipped: list[str] = field(default_factory=list)
    models_pruned: list[str] = field(default_factory=list)
    models_prune_protected_in_use: list[str] = field(default_factory=list)
    models_prune_protected_rules: list[str] = field(default_factory=list)
    models_prune_protected_locked: list[str] = field(default_factory=list)
    resolution_counts: dict[str, int] = field(default_factory=dict)

    def to_dict(self) -> dict[str, Any]:
        return {
            "mode": self.mode,
            "resolution_counts": self.resolution_counts,
            "vendors": {
                "created": self.vendors_created,
                "updated": self.vendors_updated,
                "unchanged": self.vendors_unchanged,
                "pruned": self.vendors_pruned,
            },
            "models": {
                "created_count": len(self.models_created),
                "updated_count": len(self.models_updated),
                "unchanged_count": self.models_unchanged,
                "locked_skipped_count": len(self.models_locked_skipped),
                "pruned_count": len(self.models_pruned),
                "created": self.models_created,
                "updated": self.models_updated,
                "updated_fields": self.models_updated_fields,
                "locked_skipped": self.models_locked_skipped,
                "pruned": self.models_pruned,
                "prune_protected": {
                    "in_use_count": len(self.models_prune_protected_in_use),
                    "rules_count": len(self.models_prune_protected_rules),
                    "locked_count": len(self.models_prune_protected_locked),
                },
            },
        }


def load_metadata_overlay(path: Path | str) -> dict[str, Any]:
    raw = yaml.safe_load(Path(path).read_text(encoding="utf-8"))
    if not isinstance(raw, dict):
        raise ValidationError(f"metadata overlay must be a YAML mapping: {path}")
    return raw


def parse_upstream_models_payload(raw_bytes: bytes) -> dict[str, dict[str, Any]]:
    try:
        decoded = json.loads(raw_bytes.decode("utf-8"))
    except (UnicodeDecodeError, json.JSONDecodeError) as exc:
        raise ValidationError(f"failed to parse upstream models JSON: {exc}") from exc

    if isinstance(decoded, dict):
        items = decoded.get("data")
        if not isinstance(items, list):
            raise ValidationError("upstream models JSON envelope missing list `data`")
    elif isinstance(decoded, list):
        items = decoded
    else:
        raise ValidationError("upstream models JSON must be an object or array")

    catalog: dict[str, dict[str, Any]] = {}
    for entry in items:
        if not isinstance(entry, dict):
            continue
        name = str(entry.get("model_name") or "").strip()
        if not name:
            continue
        if name in catalog:
            raise ValidationError(f"duplicate upstream model entry: {name!r}")
        catalog[name] = entry
    return catalog


def fetch_upstream_models(
    *,
    upstream_base: str = DEFAULT_UPSTREAM_BASE,
    locale: str = DEFAULT_LOCALE,
    upstream_json_path: Path | str | None = None,
    transport: HTTPTransport | Callable[[str, str, dict[str, str], bytes | None], tuple[int, bytes]] | None = None,
    retries: int = 3,
) -> dict[str, dict[str, Any]]:
    if upstream_json_path is not None:
        return parse_upstream_models_payload(Path(upstream_json_path).read_bytes())

    base = upstream_base.rstrip("/")
    url = f"{base}/api/i18n/{locale}/newapi/models.json" if locale else f"{base}/api/newapi/models.json"
    client = transport or HTTPTransport(timeout=20.0)
    headers = {"Accept": "application/json", "User-Agent": "dolphin-metadata-sync/1.0"}

    last_err: Exception | None = None
    for attempt in range(max(1, retries)):
        try:
            if callable(client):
                status, body = client("GET", url, headers, None)
            else:
                status, body = client.request("GET", url, headers, None)
            if status == 200:
                return parse_upstream_models_payload(body)
            last_err = APIError(f"GET {url} returned HTTP {status}", status_code=status)
        except Exception as exc:  # noqa: BLE001
            last_err = exc
        if attempt + 1 < max(1, retries):
            time.sleep(0.2 * (2**attempt))

    raise APIError(f"failed to fetch upstream models from {url}: {last_err}") from last_err


def _stringify_endpoints(value: Any) -> str:
    if value is None:
        return ""
    if isinstance(value, str):
        return value.strip()
    return json.dumps(value, ensure_ascii=False, separators=(",", ":"))


def build_metadata_plans(
    ssot: Mapping[str, Any],
    overlay: Mapping[str, Any],
    upstream_models: Mapping[str, Mapping[str, Any]],
) -> tuple[list[VendorPlan], list[ModelMetadataPlan], dict[str, str]]:
    """Resolve and strictly validate 100% of canonical models + unified vendors."""
    ssot_models = ssot.get("models")
    if not isinstance(ssot_models, Mapping) or not ssot_models:
        raise ValidationError("canonical_models.yaml missing non-empty `models` section")

    raw_vendors = overlay.get("vendors")
    if not isinstance(raw_vendors, Mapping) or not raw_vendors:
        raise ValidationError("model_metadata.yaml missing non-empty `vendors` section")

    vendors: dict[str, VendorPlan] = {}
    for v_name, v_cfg in raw_vendors.items():
        name = str(v_name).strip()
        if not name or not isinstance(v_cfg, Mapping):
            raise ValidationError(f"invalid vendor entry: {v_name!r}")
        icon = str(v_cfg.get("icon") or "").strip()
        if not icon:
            raise ValidationError(f"vendor {name!r} missing required `icon`")
        vendors[name] = VendorPlan(
            name=name,
            icon=icon,
            description=str(v_cfg.get("description") or "").strip(),
            status=int(v_cfg.get("status", 1)),
        )

    vendor_aliases: dict[str, str] = {}
    vendor_aliases_ci: dict[str, str] = {}
    for raw_alias, raw_target in (overlay.get("vendor_aliases") or {}).items():
        alias = str(raw_alias).strip()
        target = str(raw_target).strip()
        if target not in vendors:
            raise ValidationError(f"vendor_aliases[{alias!r}] points to unknown vendor {target!r}")
        vendor_aliases[alias] = target
        vendor_aliases_ci[alias.casefold()] = target

    vendors_ci = {name.casefold(): name for name in vendors}

    upstream_aliases = overlay.get("upstream_aliases") or {}
    model_overrides = overlay.get("model_overrides") or {}
    custom_models = overlay.get("custom_models") or {}

    # Fail-fast on stale/orphan entries in overlay not present in canonical_models.yaml
    for section_name, section in (
        ("upstream_aliases", upstream_aliases),
        ("model_overrides", model_overrides),
        ("custom_models", custom_models),
    ):
        if not isinstance(section, Mapping):
            raise ValidationError(f"model_metadata.yaml `{section_name}` must be a mapping")
        orphans = sorted(k for k in section if k not in ssot_models)
        if orphans:
            raise ValidationError(f"model_metadata.yaml `{section_name}` contains models not in SSOT: {orphans}")

    overlap = sorted(set(upstream_aliases) & set(custom_models))
    if overlap:
        raise ValidationError(f"models declared in both `upstream_aliases` and `custom_models`: {overlap}")

    plans: list[ModelMetadataPlan] = []
    missing_models: list[str] = []

    for model_name in sorted(ssot_models):
        model_info = ssot_models[model_name] or {}
        visibility = str(model_info.get("visibility") or "public_plaza").strip()
        if visibility not in ALLOWED_VISIBILITIES:
            raise ValidationError(
                f"model {model_name!r} has unknown visibility {visibility!r}; "
                f"expected one of {sorted(ALLOWED_VISIBILITIES)}"
            )
        default_status = 0 if visibility == "internal_only" else 1

        if model_name in custom_models:
            cfg = custom_models[model_name]
            if not isinstance(cfg, Mapping):
                raise ValidationError(f"custom_models[{model_name!r}] must be a mapping")
            vendor_name = str(cfg.get("vendor") or "").strip()
            icon = str(cfg.get("icon") or "").strip()
            description = str(cfg.get("description") or "").strip()
            tags = str(cfg.get("tags") or "").strip()
            status = int(cfg.get("status", default_status))
            endpoints = _stringify_endpoints(cfg.get("endpoints"))
            source = "custom"
            upstream_name = None
        else:
            alias_cfg = upstream_aliases.get(model_name)
            if alias_cfg is not None:
                if isinstance(alias_cfg, str):
                    upstream_key = alias_cfg.strip()
                    alias_fields: Mapping[str, Any] = {}
                elif isinstance(alias_cfg, Mapping):
                    upstream_key = str(alias_cfg.get("upstream") or "").strip()
                    alias_fields = alias_cfg
                else:
                    raise ValidationError(f"upstream_aliases[{model_name!r}] must be string or mapping")
                up = upstream_models.get(upstream_key)
                if up is None:
                    missing_models.append(f"{model_name} (alias -> {upstream_key} not found upstream)")
                    continue
                source = "upstream_alias"
                upstream_name = upstream_key
            else:
                up = upstream_models.get(model_name)
                if up is None:
                    missing_models.append(model_name)
                    continue
                alias_fields = {}
                source = "upstream"
                upstream_name = model_name

            override_fields = model_overrides.get(model_name) or {}
            if not isinstance(override_fields, Mapping):
                raise ValidationError(f"model_overrides[{model_name!r}] must be a mapping")

            raw_vendor = str(
                override_fields.get("vendor")
                or alias_fields.get("vendor")
                or up.get("vendor_name")
                or ""
            ).strip()
            vendor_name = vendor_aliases_ci.get(
                raw_vendor.casefold(),
                vendors_ci.get(raw_vendor.casefold(), raw_vendor),
            )

            icon = str(
                override_fields.get("icon")
                or alias_fields.get("icon")
                or up.get("icon")
                or ""
            ).strip()
            description = str(
                override_fields.get("description")
                or alias_fields.get("description")
                or up.get("description")
                or ""
            ).strip()
            raw_tags = (
                override_fields.get("tags")
                if "tags" in override_fields
                else (alias_fields.get("tags") if "tags" in alias_fields else up.get("tags"))
            )
            tags = _normalize_str(raw_tags)
            status = int(
                override_fields.get(
                    "status",
                    alias_fields.get("status", default_status),
                )
            )
            endpoints = _stringify_endpoints(
                override_fields.get(
                    "endpoints",
                    alias_fields.get("endpoints", up.get("endpoints")),
                )
            )

        if vendor_name not in vendors:
            raise ValidationError(
                f"model {model_name!r} resolved to unconfigured vendor {vendor_name!r}; "
                "add it to `vendors` or `vendor_aliases` in model_metadata.yaml"
            )
        if not icon:
            icon = vendors[vendor_name].icon
        if not description:
            raise ValidationError(f"model {model_name!r} resolved to empty description")
        if status not in (0, 1):
            raise ValidationError(f"model {model_name!r} has invalid status {status!r}")

        plans.append(
            ModelMetadataPlan(
                model_name=model_name,
                vendor=vendor_name,
                icon=icon,
                description=description,
                tags=tags,
                status=status,
                name_rule=NAME_RULE_EXACT,
                endpoints=endpoints,
                source=source,
                upstream_name=upstream_name,
            )
        )

    if missing_models:
        raise ValidationError(
            f"100% coverage gate failed: {len(missing_models)} canonical model(s) have no metadata: {missing_models}"
        )

    referenced_vendors = {p.vendor for p in plans}
    vendor_plans = [vendors[name] for name in sorted(referenced_vendors)]
    return vendor_plans, plans, vendor_aliases


def validate_icons_against_toc(
    vendor_plans: list[VendorPlan],
    model_plans: list[ModelMetadataPlan],
    toc_path: Path | str,
) -> list[str]:
    """Validate every icon string against `@lobehub/icons/es/toc.json` and `CUSTOM_ICONS`."""
    toc_items = json.loads(Path(toc_path).read_text(encoding="utf-8"))
    toc_map = {item["id"]: item.get("param") or {} for item in toc_items}
    variant_flags = {
        "Avatar": "hasAvatar",
        "Brand": "hasBrand",
        "BrandColor": "hasBrandColor",
        "Color": "hasColor",
        "Combine": "hasCombine",
        "Text": "hasText",
        "TextCn": "hasTextCn",
        "TextColor": "hasTextColor",
    }

    errors: list[str] = []

    def _check(owner: str, icon: str) -> None:
        if icon in CUSTOM_FRONTEND_ICONS:
            return
        parts = icon.split(".")
        base = parts[0]
        if base not in toc_map:
            errors.append(f"{owner}: unknown icon {icon!r}")
            return
        if len(parts) > 1:
            variant = parts[1]
            flag = variant_flags.get(variant)
            if flag is None or not toc_map[base].get(flag):
                errors.append(f"{owner}: icon {icon!r} variant {variant!r} not supported")

    for vp in vendor_plans:
        _check(f"vendor:{vp.name}", vp.icon)
    for mp in model_plans:
        _check(f"model:{mp.model_name}", mp.icon)
    return errors


class NewAPIMetadataClient:
    """Client for new-api `/api/vendors/*` and `/api/models/*` AdminAuth endpoints."""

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
        max_attempts = 3 if method in ("GET", "PUT") else 1
        last_exc: Exception | None = None
        for attempt in range(max_attempts):
            try:
                if callable(self._transport):
                    status_code, raw_bytes = self._transport(method, url, self._headers(), body)
                else:
                    status_code, raw_bytes = self._transport.request(method, url, self._headers(), body)
            except (urllib.error.URLError, TimeoutError, OSError) as exc:
                last_exc = APIError(f"{method} {path} transport error: {exc}")
                if attempt + 1 < max_attempts:
                    time.sleep(0.2 * (2**attempt))
                    continue
                raise last_exc from exc

            if status_code in (502, 503, 504) and attempt + 1 < max_attempts:
                time.sleep(0.2 * (2**attempt))
                continue

            try:
                data = json.loads(raw_bytes.decode("utf-8")) if raw_bytes else {}
            except (UnicodeDecodeError, json.JSONDecodeError) as exc:
                raise APIError(
                    f"{method} {path} returned non-JSON (HTTP {status_code})",
                    status_code=status_code,
                ) from exc

            if status_code >= 400 or (isinstance(data, dict) and data.get("success") is False):
                msg = data.get("message") if isinstance(data, dict) else str(data)
                raise APIError(
                    f"{method} {path} failed (HTTP {status_code}): {msg}",
                    status_code=status_code,
                    body=data,
                )
            return data if isinstance(data, dict) else {"success": True, "data": data}
        raise last_exc or APIError(f"{method} {path} failed")

    def _paginate_items(self, endpoint: str) -> list[dict[str, Any]]:
        results: list[dict[str, Any]] = []
        seen_ids: set[int] = set()
        page = 1
        while True:
            resp = self._call("GET", f"{endpoint}?p={page}&page_size={DEFAULT_PAGE_SIZE}")
            data = resp.get("data") or {}
            items = data.get("items") or []
            total = int(data.get("total") or 0)
            added = 0
            for item in items:
                item_id = int(item.get("id") or 0)
                if item_id > 0 and item_id in seen_ids:
                    continue
                if item_id > 0:
                    seen_ids.add(item_id)
                results.append(item)
                added += 1
            if not items or added == 0 or (total > 0 and len(results) >= total):
                break
            page += 1
        return results

    def list_vendors(self) -> list[dict[str, Any]]:
        return self._paginate_items("/api/vendors/")

    def create_vendor(self, plan: VendorPlan) -> dict[str, Any]:
        resp = self._call(
            "POST",
            "/api/vendors/",
            {
                "name": plan.name,
                "icon": plan.icon,
                "description": plan.description,
                "status": plan.status,
            },
        )
        return resp.get("data") or {}

    def update_vendor(self, vendor_id: int, plan: VendorPlan, version: str = "") -> dict[str, Any]:
        payload: dict[str, Any] = {
            "id": vendor_id,
            "name": plan.name,
            "icon": plan.icon,
            "description": plan.description,
            "status": plan.status,
        }
        if version:
            payload["version"] = version
        resp = self._call("PUT", "/api/vendors/", payload)
        return resp.get("data") or {}

    def delete_vendor(self, vendor_id: int) -> None:
        self._call("DELETE", f"/api/vendors/{vendor_id}")

    def list_models(self) -> list[dict[str, Any]]:
        """List persisted DB rows only (without `include_channel_models=true`)."""
        return self._paginate_items("/api/models/")

    def list_unused_models(self, include_locked: bool = False) -> dict[str, Any] | None:
        """Query `GET /api/models/unused`, returning None on older builds.

        Older new-api servers without `/api/models/unused` route the request to
        `GET /api/models/:id`, where `strconv.Atoi("unused")` fails and returns
        HTTP 200 with `{"success": false, "message": "strconv.Atoi: parsing \"unused\": invalid syntax"}`.
        """
        flag = "true" if include_locked else "false"
        try:
            resp = self._call("GET", f"/api/models/unused?include_locked={flag}")
            return resp.get("data") or {}
        except APIError as exc:
            msg = str(exc).lower()
            if exc.status_code == 404 or ('parsing "unused"' in msg and "invalid syntax" in msg):
                return None
            raise

    def create_model(self, payload: dict[str, Any]) -> dict[str, Any]:
        resp = self._call("POST", "/api/models/", payload)
        return resp.get("data") or {}

    def update_model(self, payload: dict[str, Any]) -> dict[str, Any]:
        resp = self._call("PUT", "/api/models/", payload)
        return resp.get("data") or {}

    def batch_delete_models(self, model_ids: list[int], *, only_unused: bool = True) -> int:
        deleted = 0
        for i in range(0, len(model_ids), DELETE_BATCH_SIZE):
            chunk = model_ids[i : i + DELETE_BATCH_SIZE]
            payload: dict[str, Any] = {
                "model_ids": chunk,
                "remove_from_channels": False,
                "remove_pricing": False,
            }
            if only_unused:
                payload["only_unused"] = True
            resp = self._call("POST", "/api/models/delete", payload)
            data = resp.get("data") or {}
            deleted += int(data.get("deleted_count", len(chunk)))
        return deleted


def _normalize_str(value: Any) -> str:
    return str(value or "").strip()


def reconcile_metadata(
    client: NewAPIMetadataClient,
    vendor_plans: list[VendorPlan],
    model_plans: list[ModelMetadataPlan],
    vendor_aliases: Mapping[str, str],
    *,
    apply: bool = False,
    prune: bool = False,
    prune_vendors: bool = False,
    force_locked: bool = False,
) -> MetadataSyncReport:
    if prune_vendors and not prune:
        raise ValidationError("--prune-vendors requires --prune")

    report = MetadataSyncReport(
        mode="apply" if apply else "dry_run",
        resolution_counts={
            "upstream": sum(1 for p in model_plans if p.source == "upstream"),
            "upstream_alias": sum(1 for p in model_plans if p.source == "upstream_alias"),
            "custom": sum(1 for p in model_plans if p.source == "custom"),
        },
    )

    # 1. Reconcile canonical vendors (case-insensitive match aligned with Go validateVendorMetadata)
    existing_vendors = client.list_vendors()
    vendor_by_name_ci: dict[str, dict[str, Any]] = {
        _normalize_str(v.get("name")).casefold(): v
        for v in existing_vendors
        if _normalize_str(v.get("name"))
    }
    vendor_id_map: dict[str, int] = {}

    for vp in vendor_plans:
        remote = vendor_by_name_ci.get(vp.name.casefold())
        if remote is None:
            if apply:
                try:
                    created = client.create_vendor(vp)
                except APIError as exc:
                    raise PartialMetadataSyncError(
                        f"failed creating vendor {vp.name!r}: {exc}",
                        failed_item=f"vendor:{vp.name}",
                        report=report,
                    ) from exc
                vendor_id_map[vp.name] = int(created["id"])
            else:
                vendor_id_map[vp.name] = -1
            report.vendors_created.append(vp.name)
            continue

        vid = int(remote["id"])
        vendor_id_map[vp.name] = vid
        needs_update = (
            _normalize_str(remote.get("name")) != vp.name
            or _normalize_str(remote.get("icon")) != vp.icon
            or _normalize_str(remote.get("description")) != vp.description
        )
        if needs_update:
            if apply:
                try:
                    client.update_vendor(vid, vp, version=_normalize_str(remote.get("version")))
                except APIError as exc:
                    raise PartialMetadataSyncError(
                        f"failed updating vendor {vp.name!r}: {exc}",
                        failed_item=f"vendor:{vp.name}",
                        report=report,
                    ) from exc
            report.vendors_updated.append(vp.name)
        else:
            report.vendors_unchanged += 1

    # 2. Reconcile canonical models (all 132 SSOT models)
    existing_models = client.list_models()
    remote_by_name: dict[str, dict[str, Any]] = {
        _normalize_str(m.get("model_name")): m
        for m in existing_models
        if int(m.get("id") or 0) > 0 and _normalize_str(m.get("model_name"))
    }
    ssot_names = {p.model_name for p in model_plans}

    for mp in model_plans:
        target_vendor_id = vendor_id_map[mp.vendor]
        remote = remote_by_name.get(mp.model_name)
        if remote is None:
            if apply:
                try:
                    client.create_model(
                        {
                            "model_name": mp.model_name,
                            "vendor_id": target_vendor_id,
                            "icon": mp.icon,
                            "description": mp.description,
                            "tags": mp.tags,
                            "endpoints": mp.endpoints,
                            "status": mp.status,
                            "sync_official": 1,
                            "name_rule": mp.name_rule,
                        }
                    )
                except APIError as exc:
                    raise PartialMetadataSyncError(
                        f"failed creating model {mp.model_name!r}: {exc}",
                        failed_item=f"model:{mp.model_name}",
                        report=report,
                    ) from exc
            report.models_created.append(mp.model_name)
            continue

        remote_sync_official = int(remote.get("sync_official", 1))
        if remote_sync_official == 0 and not force_locked:
            report.models_locked_skipped.append(mp.model_name)
            continue

        effective_endpoints = mp.endpoints if mp.endpoints else _normalize_str(remote.get("endpoints"))
        changed_fields: list[str] = []
        if int(remote.get("vendor_id") or 0) != target_vendor_id:
            changed_fields.append("vendor_id")
        if _normalize_str(remote.get("icon")) != mp.icon:
            changed_fields.append("icon")
        if _normalize_str(remote.get("description")) != mp.description:
            changed_fields.append("description")
        if _normalize_str(remote.get("tags")) != mp.tags:
            changed_fields.append("tags")
        if int(remote.get("status", 1)) != mp.status:
            changed_fields.append("status")
        if int(remote.get("name_rule", 0)) != mp.name_rule:
            changed_fields.append("name_rule")
        if _normalize_str(remote.get("endpoints")) != effective_endpoints:
            changed_fields.append("endpoints")

        if changed_fields:
            if apply:
                try:
                    client.update_model(
                        {
                            "id": int(remote["id"]),
                            "model_name": mp.model_name,
                            "vendor_id": target_vendor_id,
                            "icon": mp.icon,
                            "description": mp.description,
                            "tags": mp.tags,
                            "endpoints": effective_endpoints,
                            "status": mp.status,
                            "sync_official": remote_sync_official,
                            "name_rule": mp.name_rule,
                        }
                    )
                except APIError as exc:
                    raise PartialMetadataSyncError(
                        f"failed updating model {mp.model_name!r}: {exc}",
                        failed_item=f"model:{mp.model_name}",
                        report=report,
                    ) from exc
            report.models_updated.append(mp.model_name)
            report.models_updated_fields[mp.model_name] = changed_fields
        else:
            report.models_unchanged += 1

    # 3. Optional safe pruning of non-SSOT, channel-unbound exact metadata
    if prune:
        unused_resp = client.list_unused_models(include_locked=False)
        prune_candidates: list[tuple[str, int]] = []
        if unused_resp is not None:
            unused_by_name = {
                _normalize_str(item.get("model_name")): item
                for item in (unused_resp.get("items") or [])
                if int(item.get("id") or 0) > 0
            }
            for name, remote in sorted(remote_by_name.items()):
                if name in ssot_names:
                    continue
                if int(remote.get("name_rule", 0)) != NAME_RULE_EXACT:
                    report.models_prune_protected_rules.append(name)
                    continue
                if name in unused_by_name:
                    prune_candidates.append((name, int(unused_by_name[name]["id"])))
                elif int(remote.get("sync_official", 1)) == 0 and remote.get("configured_channel_count") == 0:
                    report.models_prune_protected_locked.append(name)
                else:
                    report.models_prune_protected_in_use.append(name)
        else:
            # Backward-compatible fallback for older servers without `/api/models/unused`.
            # FAIL-CLOSED: refuse `--prune` if the server omits `configured_channel_count`
            # (e.g. v1.0.0-rc.34..rc.35), so active in-use models can NEVER be misclassified as unused.
            for name, remote in sorted(remote_by_name.items()):
                if name in ssot_names:
                    continue
                if int(remote.get("name_rule", 0)) != NAME_RULE_EXACT:
                    report.models_prune_protected_rules.append(name)
                    continue
                raw_ch_count = remote.get("configured_channel_count")
                if "configured_channel_count" not in remote or raw_ch_count is None:
                    raise ValidationError(
                        "server does not support GET /api/models/unused and omits `configured_channel_count` "
                        f"on GET /api/models/ (model={name!r}); refusing --prune fail-closed to protect in-use models"
                    )
                if int(raw_ch_count) > 0:
                    report.models_prune_protected_in_use.append(name)
                    continue
                if int(remote.get("sync_official", 1)) == 0:
                    report.models_prune_protected_locked.append(name)
                    continue
                prune_candidates.append((name, int(remote["id"])))

        if apply:
            for i in range(0, len(prune_candidates), DELETE_BATCH_SIZE):
                chunk = prune_candidates[i : i + DELETE_BATCH_SIZE]
                try:
                    client.batch_delete_models([mid for _, mid in chunk], only_unused=True)
                except APIError as exc:
                    raise PartialMetadataSyncError(
                        f"failed pruning metadata batch starting at {chunk[0][0]!r}: {exc}",
                        failed_item=f"prune_batch:{chunk[0][0]}",
                        report=report,
                    ) from exc
                report.models_pruned.extend(name for name, _ in chunk)
        else:
            report.models_pruned.extend(name for name, _ in prune_candidates)

    # 4. Optional cleanup of empty fragmented legacy alias vendors
    if prune_vendors:
        canonical_vendor_names_ci = {vp.name.casefold() for vp in vendor_plans}
        alias_vendor_names_ci = {
            alias.casefold() for alias in vendor_aliases if alias.casefold() not in canonical_vendor_names_ci
        }
        if apply:
            refreshed_vendors = client.list_vendors()
            for vendor in refreshed_vendors:
                v_name = _normalize_str(vendor.get("name"))
                if v_name.casefold() not in alias_vendor_names_ci:
                    continue
                raw_model_count = vendor.get("model_count")
                if "model_count" not in vendor or raw_model_count is None:
                    raise ValidationError(
                        f"server omits `model_count` on GET /api/vendors/ (vendor={v_name!r}); "
                        "refusing --prune-vendors fail-closed to protect referenced vendors"
                    )
                if int(raw_model_count) == 0:
                    try:
                        client.delete_vendor(int(vendor["id"]))
                    except APIError as exc:
                        raise PartialMetadataSyncError(
                            f"failed pruning vendor {v_name!r}: {exc}",
                            failed_item=f"vendor:{v_name}",
                            report=report,
                        ) from exc
                    report.vendors_pruned.append(v_name)
        else:
            # Simulate post-migration + post-prune vendor references so dry-run matches apply
            pruned_set = set(report.models_pruned)
            updated_set = set(report.models_updated)
            remaining_by_vid: dict[int, int] = {}
            for name, remote in remote_by_name.items():
                if name in pruned_set or name in updated_set:
                    continue
                vid = int(remote.get("vendor_id") or 0)
                if vid > 0:
                    remaining_by_vid[vid] = remaining_by_vid.get(vid, 0) + 1
            for vendor in existing_vendors:
                v_name = _normalize_str(vendor.get("name"))
                if v_name.casefold() not in alias_vendor_names_ci:
                    continue
                vid = int(vendor.get("id") or 0)
                if remaining_by_vid.get(vid, 0) == 0:
                    report.vendors_pruned.append(v_name)

    return report


def build_arg_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        description="Idempotent model & vendor metadata sync for DolphinLitePark -> new-api",
    )
    parser.add_argument("--base-url", default=os.environ.get("NEW_API_BASE_URL", ""), help="new-api base URL")
    parser.add_argument("--token", default=os.environ.get("NEW_API_TOKEN", ""), help="Admin access token")
    parser.add_argument(
        "--user-id",
        type=int,
        default=int(os.environ["NEW_API_USER_ID"]) if os.environ.get("NEW_API_USER_ID") else None,
        help="Optional New-Api-User header",
    )
    parser.add_argument(
        "--ssot",
        default=str(SCRIPT_DIR / "canonical_models.yaml"),
        help="Path to canonical_models.yaml",
    )
    parser.add_argument(
        "--metadata-yaml",
        default=str(SCRIPT_DIR / "model_metadata.yaml"),
        help="Path to model_metadata.yaml",
    )
    parser.add_argument(
        "--upstream-base",
        default=os.environ.get("SYNC_UPSTREAM_BASE", DEFAULT_UPSTREAM_BASE),
        help="Upstream llm-metadata base URL",
    )
    parser.add_argument("--locale", default=DEFAULT_LOCALE, help="Upstream metadata locale (default: zh)")
    parser.add_argument(
        "--upstream-models-json",
        default=None,
        help="Optional local path to upstream models.json (offline mode)",
    )
    mode_group = parser.add_mutually_exclusive_group()
    mode_group.add_argument(
        "--dry-run",
        action="store_true",
        help="Read-only preview without writing to new-api (default)",
    )
    mode_group.add_argument("--apply", action="store_true", help="Apply writes (default is read-only dry-run)")
    parser.add_argument(
        "--prune",
        action="store_true",
        help="Safely delete exact non-SSOT metadata with zero channel bindings (never touches channels/pricing)",
    )
    parser.add_argument(
        "--prune-vendors",
        action="store_true",
        help="Delete empty legacy fragmented vendors listed in vendor_aliases (requires --prune)",
    )
    parser.add_argument(
        "--force-locked",
        action="store_true",
        help="Also update SSOT models that have sync_official=0",
    )
    parser.add_argument(
        "--validate-only",
        action="store_true",
        help="Only validate SSOT + overlay + upstream 100%% coverage & icons without calling new-api",
    )
    return parser


def main(argv: list[str] | None = None) -> int:
    parser = build_arg_parser()
    args = parser.parse_args(argv)

    ssot = load_ssot(args.ssot)
    overlay = load_metadata_overlay(args.metadata_yaml)
    upstream_models = fetch_upstream_models(
        upstream_base=args.upstream_base,
        locale=args.locale,
        upstream_json_path=args.upstream_models_json,
    )
    vendor_plans, model_plans, vendor_aliases = build_metadata_plans(ssot, overlay, upstream_models)

    if args.validate_only:
        icon_errors: list[str] = []
        if DEFAULT_LOBE_TOC_PATH.exists():
            icon_errors = validate_icons_against_toc(vendor_plans, model_plans, DEFAULT_LOBE_TOC_PATH)
            if icon_errors:
                raise ValidationError(f"icon validation failed: {icon_errors}")
        summary = {
            "status": "ok",
            "canonical_models": len(model_plans),
            "canonical_vendors": len(vendor_plans),
            "icons_verified": DEFAULT_LOBE_TOC_PATH.exists(),
            "resolution_counts": {
                "upstream": sum(1 for p in model_plans if p.source == "upstream"),
                "upstream_alias": sum(1 for p in model_plans if p.source == "upstream_alias"),
                "custom": sum(1 for p in model_plans if p.source == "custom"),
            },
        }
        print(json.dumps(summary, ensure_ascii=False, indent=2))
        return 0

    if not args.base_url or not args.token:
        parser.error("--base-url and --token (or NEW_API_BASE_URL / NEW_API_TOKEN) are required unless --validate-only")

    client = NewAPIMetadataClient(args.base_url, args.token, user_id=args.user_id)
    known_secrets = {args.token} if args.token and len(args.token) >= 6 else set()
    try:
        report = reconcile_metadata(
            client,
            vendor_plans,
            model_plans,
            vendor_aliases,
            apply=args.apply,
            prune=args.prune,
            prune_vendors=args.prune_vendors,
            force_locked=args.force_locked,
        )
    except PartialMetadataSyncError as exc:
        error_payload = {
            "status": "partial_failure",
            "failed_item": exc.failed_item,
            "error": str(exc),
            "completed_progress": exc.report.to_dict(),
        }
        print(json.dumps(sanitize_for_log(error_payload, known_secrets=known_secrets), ensure_ascii=False, indent=2), file=sys.stderr)
        return 1
    except (ValidationError, APIError, OSError, yaml.YAMLError, json.JSONDecodeError) as exc:
        print(
            json.dumps(
                sanitize_for_log({"status": "error", "error": str(exc)}, known_secrets=known_secrets),
                ensure_ascii=False,
                indent=2,
            ),
            file=sys.stderr,
        )
        return 1
    print(json.dumps(sanitize_for_log(report.to_dict(), known_secrets=known_secrets), ensure_ascii=False, indent=2))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
