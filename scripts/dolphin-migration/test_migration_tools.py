"""Comprehensive pytest suite for DolphinLitePark -> new-api migration tools.

SECURITY: Uses ONLY synthetic fake test secrets (e.g. `sk-test-xxx`, `AK-TEST-xxx`).
Zero real production credentials appear anywhere in this test suite.
"""

from __future__ import annotations

import copy
import json
import re
import sqlite3
import sys
from decimal import Decimal
from pathlib import Path
from typing import Any

import pytest

MIGRATION_DIR = Path(__file__).resolve().parent
if str(MIGRATION_DIR) not in sys.path:
    sys.path.insert(0, str(MIGRATION_DIR))

import import_channels as ic
import sync_metadata as sm
import sync_pricing as sp

SSOT_PATH = MIGRATION_DIR / "canonical_models.yaml"
METADATA_OVERLAY_PATH = MIGRATION_DIR / "model_metadata.yaml"
LOBE_TOC_PATH = MIGRATION_DIR.parent.parent / "web" / "node_modules" / "@lobehub" / "icons" / "es" / "toc.json"
RECONCILE_SQL_PATH = MIGRATION_DIR / "reconcile_cost.sql"


# ---------------------------------------------------------------------------
# Helpers & Synthetic Fixtures (100% fake credentials)
# ---------------------------------------------------------------------------


def make_fake_secrets_for_ssot(ssot: dict[str, Any]) -> dict[str, ic.ProviderSecret]:
    providers = sorted({ch["provider_code"] for ch in ssot["channels"]})
    secrets: dict[str, ic.ProviderSecret] = {}
    for idx, prov in enumerate(providers, start=1):
        secrets[prov] = ic.ProviderSecret(
            api_key=f"sk-test-fakekey-{idx:02d}-{prov}-SECRETVALUE",
            volc_asset_access_key_id=f"AK-TEST-FAKE-{idx:02d}-{prov}",
            volc_asset_secret_key=f"SK-TEST-FAKE-{idx:02d}-{prov}-SUPERSECRET",
        )
    return secrets


def make_complete_pricing_snapshot(ssot: dict[str, Any], currency: str = "CNY") -> dict[str, Any]:
    """Generate a valid synthetic pricing snapshot covering 100% of SSOT canonical models."""
    models_map: dict[str, Any] = {}
    for model_name, meta in ssot["models"].items():
        topology = meta["topology"]
        modality = meta["modality"]
        if topology == "relay":
            if modality == "text":
                models_map[model_name] = {
                    "pricing_unit": "token",
                    "input_per_1m": "7.3",
                    "output_per_1m": "29.2",
                    "cache_read_per_1m": "0.73",
                }
            elif modality in ("embedding", "rerank"):
                models_map[model_name] = {
                    "pricing_unit": "token",
                    "input_per_1m": "0.73",
                    "output_per_1m": "0",
                }
            elif modality == "image":
                models_map[model_name] = {
                    "pricing_unit": "image",
                    "unit_price": "0.365",
                }
            elif modality == "audio_tts":
                models_map[model_name] = {
                    "pricing_unit": "audio_char",
                    "per_10k_chars": "0.73",
                }
            elif modality == "audio_asr":
                if meta.get("pricing_unit") == "token":
                    models_map[model_name] = {
                        "pricing_unit": "token",
                        "input_per_1m": "0.8",
                        "output_per_1m": "2.7",
                    }
                else:
                    models_map[model_name] = {
                        "pricing_unit": "audio_second",
                        "per_second": "0.0002",
                    }
            else:
                raise AssertionError(f"unexpected relay modality: {modality}")
        else:
            plugins = meta.get("task_plugins") or []
            if modality == "image":
                if "doubao" in plugins and meta.get("doubao_has_lower_image_tier", True):
                    models_map[model_name] = {
                        "unit_price_up_to_1_5k": "0.146",
                        "unit_price_above_1_5k": "0.292",
                        "unit_price": "0.292",
                        "input_image_price": "0.073",
                    }
                elif "doubao" in plugins:
                    models_map[model_name] = {
                        "unit_price": "0.292",
                    }
                elif any(p in plugins for p in ("linkmodel", "visionular", "qihu360-media")):
                    models_map[model_name] = {
                        "quality_prices": {"1K": "0.365", "2K": "0.73", "4K": "1.46"},
                    }
                else:
                    models_map[model_name] = {"unit_price": "0.219"}
            elif modality == "video":
                if "doubao" in plugins:
                    if meta.get("doubao_has_video_input", True):
                        models_map[model_name] = {
                            "per_1m_tokens": "73.0",
                            "video_input_per_1m_tokens": "36.5",
                        }
                    else:
                        models_map[model_name] = {
                            "per_1m_tokens": "73.0",
                        }
                elif meta.get("resolutions"):
                    models_map[model_name] = {
                        "resolution_prices": {
                            res: str(Decimal("0.73") * (i + 1))
                            for i, res in enumerate(meta["resolutions"])
                        }
                    }
                else:
                    models_map[model_name] = {"per_second": "0.73"}
            elif modality in ("3d", "document"):
                models_map[model_name] = {"unit_price": "1.46"}
            else:
                raise AssertionError(f"unexpected task modality: {modality}")

    return {
        "source": "pytest_synthetic_pg_snapshot",
        "currency": currency,
        "fx_usd_cny": 7.3,
        "models": models_map,
    }


def make_minimal_ssot() -> dict[str, Any]:
    return {
        "schema_version": 1,
        "reasoning_suffix_blacklist": {
            "thinking_model_blacklist": ["MiniMax-H3-Max"],
            "effort_tail_model_ids": ["qwen-max", "MiniMax-H3-Max"],
        },
        "override_templates": {},
        "models": {
            "qwen-max": {
                "visibility": "public_plaza",
                "topology": "relay",
                "modality": "text",
                "legacy_lf_names": ["lf/qwen-max"],
            },
            "gemini-nano-banana-3": {
                "visibility": "public_plaza",
                "topology": "relay",
                "modality": "image",
                "allowed_channel_types": [24],
                "legacy_lf_names": ["lf/gemini-nano-banana-3"],
            },
            "gemini-3.1-flash-image-preview": {
                "visibility": "public_plaza",
                "topology": "task_plugin",
                "modality": "image",
                "task_plugins": ["visionular", "qihu360-media"],
                "legacy_lf_names": ["lf/gemini-3.1-flash-image-preview"],
            },
            "gpt-image-2": {
                "visibility": "public_plaza",
                "topology": "task_plugin",
                "modality": "image",
                "task_plugins": ["linkmodel", "visionular", "qihu360-media"],
                "legacy_lf_names": ["lf/gpt-image-2"],
            },
            "MiniMax-H3": {
                "visibility": "public_plaza",
                "topology": "task_plugin",
                "modality": "video",
                "task_plugins": ["hailuo", "qihu360-media"],
                "resolutions": ["768P", "2K"],
                "legacy_lf_names": ["lf/minimax-h3"],
            },
            "minimax-h3-image": {
                "visibility": "public_plaza",
                "topology": "relay",
                "modality": "image",
                "relay_plugins": ["h100-cluster"],
                "legacy_lf_names": ["lf/minimax-h3-image"],
            },
            "wan2.7-videoedit": {
                "visibility": "internal_only",
                "topology": "task_plugin",
                "modality": "video",
                "task_plugins": ["alibaba"],
                "resolutions": ["720P", "1080P"],
                "legacy_lf_names": ["lf/wan2.7-videoedit"],
            },
            "doubao-seed-2.1-lite": {
                "visibility": "authorized_only",
                "topology": "relay",
                "modality": "text",
                "legacy_lf_names": ["lf/doubao-seed-2.1-lite"],
            },
        },
        "channels": [
            {
                "name": "test-openai",
                "provider_code": "p1",
                "type": 1,
                "base_url": "https://api.example.com/v1",
                "tag": "dlp:p1",
                "group": "default,authorized,internal",
                "cost_multiplier": 0.45,
                "weight": 100,
                "is_primary_balance_channel": True,
                "remark": "ok",
                "models": ["qwen-max"],
                "model_mapping": {},
            }
        ],
    }


# ---------------------------------------------------------------------------
# 1. SSOT Completeness, Contract Alignment & Zero-Secret Security Audit
# ---------------------------------------------------------------------------


def test_ssot_validates_cleanly_and_matches_locked_contract() -> None:
    ssot = ic.load_ssot(SSOT_PATH)
    secrets = make_fake_secrets_for_ssot(ssot)
    plans = ic.build_and_validate_channel_plans(ssot, secrets, require_secrets=True)

    # All 25 active upstream providers covered; 9 disabled archived providers excluded.
    providers = {p.provider_code for p in plans}
    assert len(providers) == 25
    archived = set(ssot["metadata"]["disabled_archived_providers"])
    assert len(archived) == 9
    assert providers.isdisjoint(archived)

    # Every canonical model is served by at least one channel, and all 117 LF primary entries map in.
    served_models = {m for p in plans for m in p.models}
    assert served_models == set(ssot["models"].keys())
    legacy_lf = {
        lf_name
        for meta in ssot["models"].values()
        for lf_name in (meta.get("legacy_lf_names") or [])
    }
    assert len(legacy_lf) == 123

    # Exact locked case-sensitive canonical model names.
    locked_models = {
        "MiniMax-H3",
        "MiniMax-H3-Highspeed",
        "MiniMax-H3-Lite",
        "MiniMax-H3-Max",
        "minimax-h3-image",
        "minimax-h3-image-highspeed",
        "wan3.0-video",
        "doubao-seedance-2.0",
        "doubao-seedance-2.0-fast",
        "doubao-seedance-2.0-mini",
        "doubao-seedance-2.5",
        "doubao-seedance-2.5-flash",
        "doubao-seedance-1.0-pro",
        "doubao-seedance-1.0-pro-fast",
        "doubao-seedream-5.5",
        "doubao-seedream-5.0-pro",
        "doubao-seedream-5.0-flash",
        "doubao-seedream-5.0",
        "doubao-seedream-4.5",
        "doubao-seedream-4.0",
        "gpt-image-2",
        "gemini-3-pro-image-preview",
        "gemini-3.1-flash-image-preview",
        "gemini-3-pro-image-preview-edit",
        "gemini-nano-banana-3",
        "tripo-h3.1",
        "tripo-p1.0",
        "claude-opus-4.7",
    }
    assert locked_models.issubset(served_models)

    # Gemini(24) serves ONLY gemini-nano-banana-3 among image models.
    gemini_ch = next(p for p in plans if p.channel_type == ic.CHANNEL_TYPE_GEMINI)
    gemini_image_models = [m for m in gemini_ch.models if ssot["models"][m]["modality"] == "image"]
    assert gemini_image_models == ["gemini-nano-banana-3"]

    # Visibility isolation: internal_only & authorized_only models never leak to `default`.
    for p in plans:
        if "wan2.7-videoedit" in p.models:
            assert p.group == "internal"
        if "doubao-seed-2.1-lite" in p.models:
            assert p.group == "authorized,internal"

    # Secondary sub-channels sharing the same physical provider_code automatically set skip_balance_sync=True.
    by_provider: dict[str, list[ic.ChannelPlan]] = {}
    for p in plans:
        by_provider.setdefault(p.provider_code, []).append(p)
    for provider_code, sub in by_provider.items():
        if len(sub) > 1:
            primaries = [p for p in sub if not p.settings.get("skip_balance_sync", False)]
            secondaries = [p for p in sub if p.settings.get("skip_balance_sync") is True]
            assert len(primaries) == 1, f"provider {provider_code} must have exactly 1 primary balance channel"
            assert len(secondaries) == len(sub) - 1

    # Merged Chinese supplier tags keep independent physical accounts synced.
    distinct_tags = {p.tag for p in plans}
    assert len(distinct_tags) == 16
    assert all(not t.startswith("dlp:") for t in distinct_tags)
    jingcai_plans = [p for p in plans if p.tag == "鲸彩"]
    assert len(jingcai_plans) == 9
    assert len([p for p in jingcai_plans if not p.settings.get("skip_balance_sync", False)]) == 8
    logicuary_plans = [p for p in plans if p.tag == "Logicuary"]
    assert len(logicuary_plans) == 3
    assert all(not p.settings.get("skip_balance_sync", False) for p in logicuary_plans)

    # VolcAsset credentials exist ONLY on shanhai-seedance & volcengine-yutao and NEVER in settings/setting.
    volc_channels = [p.name for p in plans if p.volc_asset_payload is not None]
    assert sorted(volc_channels) == ["山海Nova-Seedance专线", "火山引擎玉涛-Seedance"]
    for p in plans:
        assert "volc_asset" not in p.settings
        assert "secret_key" not in p.settings
        assert "access_key_id" not in p.settings


def test_zero_plaintext_secrets_in_migration_directory() -> None:
    """Guardrail: ensure no real API key / AK / SK patterns were ever committed in scripts/dolphin-migration/."""
    real_secret_patterns = [
        re.compile(r"sk-[A-Za-z0-9]{20,}"),
        re.compile(r"sk-api-[A-Za-z0-9_-]{20,}"),
        re.compile(r"ark-[0-9a-f]{8}-[0-9a-f]{4}-"),
        re.compile(r"nova_sk_[0-9a-f]{20,}"),
        re.compile(r"fk\d{6,}\.[A-Za-z0-9]{15,}"),
        re.compile(r"AQ\.[A-Za-z0-9_-]{20,}"),
        re.compile(r"AKLT[A-Za-z0-9]{20,}"),
        re.compile(r"\b[0-9a-f]{64}\b"),
    ]
    for path in sorted(MIGRATION_DIR.iterdir()):
        if not path.is_file() or path.name.startswith("."):
            continue
        content = path.read_text(encoding="utf-8")
        for pat in real_secret_patterns:
            matches = pat.findall(content)
            # Filter out obvious fake markers like sk-test-...
            real_hits = [m for m in matches if not m.startswith(("sk-test-", "AK-TEST-", "SK-TEST-"))]
            assert not real_hits, f"Potential plaintext secret detected in {path.name}: {real_hits}"


# ---------------------------------------------------------------------------
# 2. Base URL Cleaning & Discrete Priority Ladder
# ---------------------------------------------------------------------------


@pytest.mark.parametrize(
    ("raw_url", "channel_type", "expected"),
    [
        ("https://api.covect.ai/v1", 1, "https://api.covect.ai"),
        ("https://api.covect.ai/v1/", 1, "https://api.covect.ai"),
        ("https://api.360.cn/v1", 60, "https://api.360.cn"),
        ("https://www.tokenfoundryx.com/V1/", 60, "https://www.tokenfoundryx.com"),
        ("https://ark.cn-beijing.volces.com/api/v3", 45, "https://ark.cn-beijing.volces.com"),
        ("https://nova.shanhaix.com/api/v3/", 54, "https://nova.shanhaix.com"),
        ("https://dashscope.aliyuncs.com/compatible-mode/v1", 17, "https://dashscope.aliyuncs.com"),
        ("https://dashscope.aliyuncs.com/compatible-mode/v1/", 17, "https://dashscope.aliyuncs.com"),
        ("https://api.minimaxi.com/", 35, "https://api.minimaxi.com"),
        ("https://guigu.aiapbot.com/", 24, "https://guigu.aiapbot.com"),
        ("https://api-auroraai.visionular.cn/", 61, "https://api-auroraai.visionular.cn"),
        ("http://117.148.167.104:18888/", 61, "http://117.148.167.104:18888"),
    ],
)
def test_normalize_base_url(raw_url: str, channel_type: int, expected: str) -> None:
    assert ic.normalize_base_url(raw_url, channel_type) == expected


@pytest.mark.parametrize(
    "bad_url",
    [
        "",
        "ftp://api.example.com",
        "https://user:pass@api.example.com/v1",
        "https://api.example.com/v1?key=abc",
        "https://api.example.com/v1#frag",
    ],
)
def test_normalize_base_url_rejects_invalid_urls(bad_url: str) -> None:
    with pytest.raises(ic.ValidationError):
        ic.normalize_base_url(bad_url, 1)


@pytest.mark.parametrize(
    ("k_val", "expected_priority"),
    [
        (0.33, 700),
        (0.35, 650),  # IEEE-754 float trap: 0.35 / 0.05 == 6.999999999999999
        (0.39, 650),
        (0.40, 600),
        (0.45, 550),
        (0.50, 500),
        (0.55, 450),  # IEEE-754 float trap
        (0.60, 400),  # IEEE-754 float trap
        (0.70, 300),  # IEEE-754 float trap
        (0.85, 150),
        (0.95, 50),
        (1.00, 10),
        (1.02, 10),
        (1.50, 10),
    ],
)
def test_discrete_priority_ladder_exact_decimal(k_val: float, expected_priority: int) -> None:
    assert ic.compute_discrete_priority(k_val) == expected_priority


def test_import_weight_upper_limit() -> None:
    ssot = make_minimal_ssot()
    ssot["channels"][0]["weight"] = 999999
    assert ic.build_and_validate_channel_plans(ssot)[0].weight == 999999
    ssot["channels"][0]["weight"] = 1000000
    with pytest.raises(ic.ValidationError, match="weight"):
        ic.build_and_validate_channel_plans(ssot)


def test_invalid_weight_and_cost_multiplier_rejected() -> None:
    ssot = make_minimal_ssot()
    ssot["channels"][0]["weight"] = 50
    with pytest.raises(ic.ValidationError, match="weight"):
        ic.build_and_validate_channel_plans(ssot)

    ssot = make_minimal_ssot()
    ssot["channels"][0]["cost_multiplier"] = 0
    with pytest.raises(ic.ValidationError, match="cost_multiplier"):
        ic.build_and_validate_channel_plans(ssot)


# ---------------------------------------------------------------------------
# 3. Mutual Exclusion, Cross-Layer Pollution, Cycle Detection & Hygiene
# ---------------------------------------------------------------------------


def test_disjoint_models_blocked_on_same_tag_and_same_api_key() -> None:
    # Same tag overlap
    ssot = make_minimal_ssot()
    ssot["channels"].append(
        {
            **ssot["channels"][0],
            "name": "test-openai-dup",
            "cost_multiplier": 0.60,
            "is_primary_balance_channel": False,
        }
    )
    with pytest.raises(ic.ValidationError, match="overlapping model"):
        ic.build_and_validate_channel_plans(ssot)

    # Different tags/providers but SAME physical API key -> still blocked!
    ssot2 = make_minimal_ssot()
    ssot2["channels"].append(
        {
            **ssot2["channels"][0],
            "name": "test-openai-same-key",
            "provider_code": "p2",
            "tag": "dlp:p2",
            "cost_multiplier": 0.60,
        }
    )
    shared_secrets = {
        "p1": ic.ProviderSecret(api_key="sk-test-shared-key-0001"),
        "p2": ic.ProviderSecret(api_key="sk-test-shared-key-0001"),
    }
    with pytest.raises(ic.ValidationError, match="overlapping model"):
        ic.build_and_validate_channel_plans(ssot2, shared_secrets, require_secrets=True)


def test_cross_layer_pollution_blocked() -> None:
    # 1. TaskPlugin Gemini image model on Gemini(24) -> BLOCKED
    ssot = make_minimal_ssot()
    ssot["channels"] = [
        {
            "name": "bad-gemini-image",
            "provider_code": "g1",
            "type": 24,
            "base_url": "https://guigu.aiapbot.com",
            "tag": "dlp:g1",
            "group": "default,authorized,internal",
            "cost_multiplier": 0.90,
            "weight": 100,
            "models": ["gemini-3.1-flash-image-preview"],
        }
    ]
    with pytest.raises(ic.ValidationError, match="cross-layer pollution"):
        ic.build_and_validate_channel_plans(ssot)

    # 2. TaskPlugin gpt-image-2 on plugin-less NewAPI(60) -> BLOCKED
    ssot = make_minimal_ssot()
    ssot["channels"] = [
        {
            "name": "bad-newapi-image",
            "provider_code": "n1",
            "type": 60,
            "base_url": "https://api.example.com/v1",
            "tag": "dlp:n1",
            "group": "default,authorized,internal",
            "cost_multiplier": 0.77,
            "weight": 100,
            "models": ["gpt-image-2"],
        }
    ]
    with pytest.raises(ic.ValidationError, match="cross-layer pollution"):
        ic.build_and_validate_channel_plans(ssot)

    # 3. Hailuo MiniMax-H3 on Ali(17) -> BLOCKED
    ssot = make_minimal_ssot()
    ssot["channels"] = [
        {
            "name": "bad-ali-hailuo",
            "provider_code": "a1",
            "type": 17,
            "base_url": "https://dashscope.aliyuncs.com/compatible-mode/v1",
            "tag": "dlp:a1",
            "group": "default,authorized,internal",
            "cost_multiplier": 0.92,
            "weight": 100,
            "models": ["MiniMax-H3"],
        }
    ]
    with pytest.raises(ic.ValidationError, match="cross-layer pollution"):
        ic.build_and_validate_channel_plans(ssot)

    # 4. Relay-only gemini-nano-banana-3 on linkmodel(61) -> BLOCKED
    ssot = make_minimal_ssot()
    ssot["channels"] = [
        {
            "name": "bad-linkmodel-nano3",
            "provider_code": "l1",
            "type": 61,
            "task_plugin_key": "linkmodel",
            "base_url": "https://api.linkmodel.ai",
            "tag": "dlp:l1",
            "group": "default,authorized,internal",
            "cost_multiplier": 0.82,
            "weight": 100,
            "models": ["gemini-nano-banana-3"],
        }
    ]
    with pytest.raises(ic.ValidationError, match="cross-layer pollution"):
        ic.build_and_validate_channel_plans(ssot)

    # 5. minimax-h3-image allowed on BOTH MiniMax(35) and h100-cluster(61) meta.relay
    ssot = make_minimal_ssot()
    ssot["channels"] = [
        {
            "name": "ok-minimax-img",
            "provider_code": "m1",
            "type": 35,
            "base_url": "https://api.minimaxi.com/",
            "tag": "dlp:m1",
            "group": "default,authorized,internal",
            "cost_multiplier": 0.62,
            "weight": 100,
            "models": ["minimax-h3-image"],
            "model_mapping": {"minimax-h3-image": "MiniMax-H3-Image"},
        },
        {
            "name": "ok-h100-img",
            "provider_code": "h1",
            "type": 61,
            "task_plugin_key": "h100-cluster",
            "base_url": "http://117.148.167.104:18888",
            "tag": "dlp:h1",
            "group": "default,authorized,internal",
            "cost_multiplier": 0.50,
            "weight": 100,
            "models": ["minimax-h3-image"],
        },
    ]
    plans = ic.build_and_validate_channel_plans(ssot)
    assert len(plans) == 2


def test_visibility_widening_blocked() -> None:
    ssot = make_minimal_ssot()
    ssot["channels"] = [
        {
            "name": "leak-internal",
            "provider_code": "a1",
            "type": 17,
            "base_url": "https://dashscope.aliyuncs.com",
            "tag": "dlp:a1",
            "group": "default,authorized,internal",
            "cost_multiplier": 0.92,
            "weight": 100,
            "models": ["wan2.7-videoedit"],
        }
    ]
    with pytest.raises(ic.ValidationError, match="visibility 'internal_only'"):
        ic.build_and_validate_channel_plans(ssot)

    ssot2 = make_minimal_ssot()
    ssot2["channels"] = [
        {
            "name": "leak-authorized",
            "provider_code": "q1",
            "type": 60,
            "base_url": "https://api.360.cn",
            "tag": "dlp:q1",
            "group": "default,authorized,internal",
            "cost_multiplier": 1.0,
            "weight": 100,
            "models": ["doubao-seed-2.1-lite"],
        }
    ]
    with pytest.raises(ic.ValidationError, match="visibility 'authorized_only'"):
        ic.build_and_validate_channel_plans(ssot2)


def test_model_mapping_cycle_json_hygiene_remark_and_blacklist() -> None:
    # 2-node cycle
    with pytest.raises(ic.ValidationError, match="cycle"):
        ic.validate_model_mapping({"a": "b", "b": "a"}, ["a", "b"], "ch")

    # 3-node cycle
    with pytest.raises(ic.ValidationError, match="cycle"):
        ic.validate_model_mapping({"a": "b", "b": "c", "c": "a"}, ["a", "b", "c"], "ch")

    # Self-loop
    with pytest.raises(ic.ValidationError, match="self-loop"):
        ic.validate_model_mapping({"a": "a"}, ["a"], "ch")

    # Invalid JSON string
    with pytest.raises(ic.ValidationError, match="invalid JSON"):
        ic.validate_model_mapping("{bad json", ["a"], "ch")

    # Leading/trailing whitespace in mapping value
    with pytest.raises(ic.ValidationError, match="whitespace"):
        ic.validate_model_mapping({"a": " b "}, ["a"], "ch")

    # Remark > 255 rejected
    ssot = make_minimal_ssot()
    ssot["channels"][0]["remark"] = "x" * 256
    with pytest.raises(ic.ValidationError, match="255"):
        ic.build_and_validate_channel_plans(ssot)

    # Model with whitespace / empty / lf/ prefix rejected
    for bad_model in (" qwen-max", "", "lf/qwen-max"):
        ssot = make_minimal_ssot()
        ssot["channels"][0]["models"] = [bad_model]
        with pytest.raises(ic.ValidationError):
            ic.build_and_validate_channel_plans(ssot)

    # Unlisted -max suffix model rejected by reasoning-suffix blacklist check
    ssot = make_minimal_ssot()
    ssot["models"]["unprotected-model-max"] = {
        "visibility": "public_plaza",
        "topology": "relay",
        "modality": "text",
        "legacy_lf_names": [],
    }
    with pytest.raises(ic.ValidationError, match="reasoning_suffix_blacklist"):
        ic.build_and_validate_channel_plans(ssot)


# ---------------------------------------------------------------------------
# 4. Idempotent Channel Import: Pagination, PUT Strips Status, VolcAsset API, Dry-Run Masking
# ---------------------------------------------------------------------------


def test_idempotent_import_put_strips_status_and_calls_volc_asset_separately() -> None:
    ssot = make_minimal_ssot()
    ssot["models"]["doubao-seedance-2.0"] = {
        "visibility": "public_plaza",
        "topology": "task_plugin",
        "modality": "video",
        "task_plugins": ["doubao"],
        "legacy_lf_names": ["lf/doubao-seedance-2.0"],
    }
    ssot["channels"] = [
        {
            "name": "existing-openai",
            "provider_code": "p1",
            "type": 1,
            "base_url": "https://api.example.com/v1",
            "tag": "dlp:p1",
            "group": "default,authorized,internal",
            "cost_multiplier": 0.45,
            "weight": 100,
            "remark": "updated",
            "models": ["qwen-max"],
        },
        {
            "name": "new-shanhai",
            "provider_code": "shanhai",
            "type": 54,
            "base_url": "https://nova.shanhaix.com/api/v3",
            "tag": "dlp:shanhai",
            "group": "default,authorized,internal",
            "cost_multiplier": 0.44,
            "weight": 100,
            "remark": "seedance",
            "volc_asset": {
                "base_url": "https://nova.shanhaix.com/api/v3/ark",
                "project_name": "default",
                "default_group": "",
                "provider_flavor": "shanhai",
            },
            "models": ["doubao-seedance-2.0"],
            "model_mapping": {"doubao-seedance-2.0": "doubao-seedance-2-0-260128"},
        },
    ]
    secrets = {
        "p1": ic.ProviderSecret(api_key="sk-test-p1-secret-11111"),
        "shanhai": ic.ProviderSecret(
            api_key="nova_sk_test_shanhai_22222",
            volc_asset_access_key_id="AK-TEST-SHANHAI-33333",
            volc_asset_secret_key="SK-TEST-SHANHAI-44444",
        ),
    }
    plans = ic.build_and_validate_channel_plans(ssot, secrets, require_secrets=True, desired_status=1)

    recorded_calls: list[tuple[str, str, dict[str, Any] | None]] = []

    def mock_transport(method: str, url: str, headers: dict[str, str], body: bytes | None) -> tuple[int, bytes]:
        parsed_body = json.loads(body.decode("utf-8")) if body else None
        recorded_calls.append((method, url, parsed_body))

        if method == "GET" and "/api/channel/?p=1" in url:
            return 200, json.dumps(
                {
                    "success": True,
                    "data": {
                        "total": 2,
                        "items": [{"id": 10, "name": "unrelated-channel", "status": 1}],
                    },
                }
            ).encode()
        if method == "GET" and "/api/channel/?p=2" in url:
            return 200, json.dumps(
                {
                    "success": True,
                    "data": {
                        "total": 2,
                        "items": [{"id": 42, "name": "existing-openai", "status": 2}],
                    },
                }
            ).encode()
        if method == "PUT" and url.endswith("/api/channel/"):
            # Controller contract: PUT /api/channel/ MUST NOT contain status!
            assert parsed_body is not None
            assert "status" not in parsed_body
            assert parsed_body["id"] == 42
            return 200, json.dumps({"success": True, "data": parsed_body}).encode()
        if method == "POST" and url.endswith("/api/channel/42/status"):
            assert parsed_body == {"status": 1}
            return 200, json.dumps({"success": True, "data": True}).encode()
        if method == "POST" and url.endswith("/api/channel/"):
            assert parsed_body is not None
            assert parsed_body["mode"] == "single"
            ch_obj = parsed_body["channel"]
            assert "volc_asset" not in ch_obj["settings"]
            assert "SK-TEST-SHANHAI-44444" not in ch_obj["settings"]
            assert "AK-TEST-SHANHAI-33333" not in ch_obj["settings"]
            assert ch_obj["base_url"] == "https://nova.shanhaix.com"
            return 200, json.dumps({"success": True, "data": {"id": 99, "ids": [99]}}).encode()
        if method == "PUT" and url.endswith("/api/channel/99/volc-asset"):
            assert parsed_body == {
                "base_url": "https://nova.shanhaix.com/api/v3/ark",
                "access_key_id": "AK-TEST-SHANHAI-33333",
                "secret_key": "SK-TEST-SHANHAI-44444",
                "project_name": "default",
                "default_group": "",
                "provider_flavor": "shanhai",
            }
            return 200, json.dumps({"success": True, "data": {"configured": True}}).encode()
        raise AssertionError(f"unexpected HTTP call: {method} {url}")

    client = ic.NewAPIChannelClient("https://gw.example.com", "sk-test-admin-pat", transport=mock_transport)
    results = ic.apply_channel_plans(
        plans,
        client,
        dry_run=False,
        known_secrets=ic.collect_secret_values(secrets, ["sk-test-admin-pat"]),
    )

    methods_and_paths = [(m, u.replace("https://gw.example.com", "")) for m, u, _ in recorded_calls]
    assert methods_and_paths == [
        ("GET", "/api/channel/?p=1&page_size=100&id_sort=true"),
        ("GET", "/api/channel/?p=2&page_size=100&id_sort=true"),
        ("PUT", "/api/channel/"),
        ("POST", "/api/channel/"),
        ("PUT", "/api/channel/99/volc-asset"),
    ]
    assert results[0]["action"] == "update" and results[0]["channel_id"] == 42
    # Default mode preserves existing disabled status (2) without calling POST /:id/status.
    assert results[0]["status"] == 2 and results[0]["status_preserved"] is True
    assert results[1]["action"] == "create" and results[1]["channel_id"] == 99 and results[1]["volc_asset_synced"] is True
    # Returned summary must mask all secrets
    serialized = json.dumps(results)
    assert "sk-test-p1-secret-11111" not in serialized
    assert "nova_sk_test_shanhai_22222" not in serialized
    assert "AK-TEST-SHANHAI-33333" not in serialized
    assert "SK-TEST-SHANHAI-44444" not in serialized

    # With force_status=True, POST /api/channel/42/status IS called to enforce desired_status=1.
    recorded_calls.clear()
    forced_results = ic.apply_channel_plans(
        plans,
        client,
        dry_run=False,
        force_status=True,
        known_secrets=ic.collect_secret_values(secrets, ["sk-test-admin-pat"]),
    )
    forced_paths = [(m, u.replace("https://gw.example.com", "")) for m, u, _ in recorded_calls]
    assert ("POST", "/api/channel/42/status") in forced_paths
    assert forced_results[0]["status"] == 1 and forced_results[0]["status_preserved"] is False


def test_parse_upstream_md_in_memory_and_dry_run_zero_secret_leakage(
    tmp_path: Path, capsys: pytest.CaptureFixture[str]
) -> None:
    fake_md = tmp_path / "fake_upstream.md"
    fake_md.write_text(
        """# Synthetic Upstream Info
## 二、已启用渠道详情
### 1. Shanhai（`shanhai`）
- **API Key**：`nova_sk_test_fake_shanhai_secret_987654`
- **素材库 Access Key ID**：`AK-TEST-SHANHAI-XYZ999`
- **素材库 Secret Key**：`SK-TEST-SHANHAI-SECRET-ABC123`

### 2. TokenHub（`tokenhub`）
- **API Key**：`sk-test-fake-tokenhub-secret-555555`

## 三、已停用上游渠道
### 1. Disabled（`openrouter`）
- **API Key**：`sk-test-disabled-should-not-load-111111`
""",
        encoding="utf-8",
    )
    parsed = ic.parse_upstream_markdown_secrets(fake_md)
    assert set(parsed.keys()) == {"shanhai", "tokenhub"}
    assert "openrouter" not in parsed
    assert parsed["shanhai"].api_key == "nova_sk_test_fake_shanhai_secret_987654"
    assert parsed["shanhai"].volc_asset_access_key_id == "AK-TEST-SHANHAI-XYZ999"
    assert parsed["shanhai"].volc_asset_secret_key == "SK-TEST-SHANHAI-SECRET-ABC123"

    # Also support multi-vendor manual format (## 一、..## 七、 with unnumbered headings)
    multi_vendor_md = tmp_path / "fake_key_vendors.md"
    multi_vendor_md.write_text(
        """# 重点上游渠道接入信息手册
## 一、电信
### 智云 TokenHub（`tokenhub`）
- **API Key**：`sk-test-tokenhub-multi-111111`

## 三、阿里云百炼
### Alibaba Cloud Bailian (DashScope)（`dashscope`）
- **API Key**：`sk-test-dashscope-multi-222222`

## 六、山海新 Nova
### Shanhaix Nova（`shanhai`）
- **API Key**：`nova_sk_test_multi_333333`
- **素材库 Access Key ID**：`AK-TEST-MULTI-444`
- **素材库 Secret Key**：`SK-TEST-MULTI-555`
""",
        encoding="utf-8",
    )
    parsed_multi = ic.parse_upstream_markdown_secrets(multi_vendor_md)
    assert set(parsed_multi.keys()) == {"tokenhub", "dashscope", "shanhai"}
    assert parsed_multi["dashscope"].api_key == "sk-test-dashscope-multi-222222"
    assert parsed_multi["shanhai"].volc_asset_access_key_id == "AK-TEST-MULTI-444"
    assert parsed_multi["shanhai"].volc_asset_secret_key == "SK-TEST-MULTI-555"

    # Filtered build with subset secrets succeeds for selected providers and still rejects missing selected secrets
    subset_plans = ic.build_and_validate_channel_plans(
        ic.load_ssot(SSOT_PATH),
        parsed_multi,
        require_secrets=True,
        channel_filter={"智云TokenHub", "山海Nova-Seedance专线"},
    )
    assert {p.name for p in subset_plans} == {"智云TokenHub", "山海Nova-Seedance专线"}
    with pytest.raises(ic.ValidationError, match="missing runtime API key"):
        ic.build_and_validate_channel_plans(
            ic.load_ssot(SSOT_PATH),
            parsed_multi,
            require_secrets=True,
            channel_filter={"鲸彩-Gemini专线"},
        )

    # Run CLI --dry-run with secrets JSON and verify ZERO plaintext leakage in stdout/stderr
    ssot = ic.load_ssot(SSOT_PATH)
    fake_secrets = make_fake_secrets_for_ssot(ssot)
    secrets_file = tmp_path / "fake_secrets.json"
    secrets_file.write_text(
        json.dumps(
            {
                prov: {
                    "api_key": sec.api_key,
                    "volc_asset": {
                        "access_key_id": sec.volc_asset_access_key_id,
                        "secret_key": sec.volc_asset_secret_key,
                    },
                }
                for prov, sec in fake_secrets.items()
            }
        ),
        encoding="utf-8",
    )

    rc = ic.main(
        [
            "--ssot",
            str(SSOT_PATH),
            "--secrets-json",
            str(secrets_file),
            "--admin-token",
            "sk-test-admin-token-SECRET999",
            "--dry-run",
        ]
    )
    assert rc == 0
    captured = capsys.readouterr()
    combined = captured.out + captured.err
    assert "sk-test-admin-token-SECRET999" not in combined
    for sec in fake_secrets.values():
        assert sec.api_key not in combined
        assert sec.volc_asset_access_key_id not in combined
        assert sec.volc_asset_secret_key not in combined
    dry_payload = json.loads(captured.out)
    assert dry_payload["dry_run"] is True
    assert dry_payload["channel_count"] == len(ssot["channels"])


# ---------------------------------------------------------------------------
# 5. Pricing Sync: Coverage Gate, FX Conversion, Dual-Mode Expressions & 409 Retry
# ---------------------------------------------------------------------------


def test_pricing_export_sql_and_rejects_stale_markdown(
    tmp_path: Path, capsys: pytest.CaptureFixture[str]
) -> None:
    rc = sp.main(["--export-sql"])
    assert rc == 0
    sql_out = capsys.readouterr().out
    assert "pricing.public_price_publications" in sql_out
    assert "pricing.public_price_items" in sql_out
    assert "pricing.sell_price_versions" in sql_out
    assert "catalog.models" in sql_out

    stale_md = tmp_path / "价格.md"
    stale_md.write_text("# stale", encoding="utf-8")
    with pytest.raises(sp.PricingValidationError, match="stale Markdown"):
        sp.load_pricing_snapshot(stale_md)


def test_pricing_100_percent_coverage_and_nonzero_fail_fast() -> None:
    ssot = ic.load_ssot(SSOT_PATH)
    snapshot = make_complete_pricing_snapshot(ssot)

    # Complete snapshot builds 100% of 132 models cleanly.
    plans = sp.build_pricing_plans(ssot, snapshot, fx_rate=Decimal("7.3"))
    assert len(plans) == len(ssot["models"])

    # Missing even 1 canonical model -> PricingCoverageError (fail-fast).
    missing_snap = copy.deepcopy(snapshot)
    missing_snap["models"].pop("claude-opus-4.7")
    with pytest.raises(sp.PricingCoverageError, match="claude-opus-4.7"):
        sp.build_pricing_plans(ssot, missing_snap, fx_rate=Decimal("7.3"))

    # Zero price on a text model -> PricingValidationError (fail-fast).
    zero_text = copy.deepcopy(snapshot)
    zero_text["models"]["qwen-max"]["output_per_1m"] = 0
    with pytest.raises(sp.PricingValidationError, match="qwen-max"):
        sp.build_pricing_plans(ssot, zero_text, fx_rate=Decimal("7.3"))

    # Zero price on an image/task model -> PricingValidationError (fail-fast).
    zero_img = copy.deepcopy(snapshot)
    zero_img["models"]["gpt-image-2"]["quality_prices"]["1K"] = 0
    with pytest.raises(sp.PricingValidationError, match="gpt-image-2"):
        sp.build_pricing_plans(ssot, zero_img, fx_rate=Decimal("7.3"))


def test_pricing_dual_mode_expressions_and_fx_conversion() -> None:
    ssot = ic.load_ssot(SSOT_PATH)
    snapshot = make_complete_pricing_snapshot(ssot, currency="CNY")
    # Also test legacy `lf/` key resolution + tiered context pricing on claude-opus-4.7
    snapshot["models"].pop("claude-opus-4.7")
    snapshot["models"]["lf/claude-opus-4-7"] = {
        "pricing_unit": "token",
        "tiers": [
            {"name": "standard", "max_len": 200000, "input_per_1m": "36.5", "output_per_1m": "182.5", "cache_read_per_1m": "3.65", "cache_write_per_1m": "45.625", "cache_write_1h_per_1m": "73"},
            {"name": "long_context", "input_per_1m": "73", "output_per_1m": "273.75"},
        ],
    }

    plans = {p.model_name: p for p in sp.build_pricing_plans(ssot, snapshot, fx_rate=Decimal("7.3"))}

    # 1. Tiered Claude text relay: CNY / 7.3 => exact USD ($5 / $25 / $0.5 / $6.25 / $10)
    claude = plans["claude-opus-4.7"]
    assert claude.plugin_billing_expr == {}
    assert "len <= 200000" in claude.billing_expr
    assert "p * 5 + c * 25 + cr * 0.5 + cc * 6.25 + cc1h * 10" in claude.billing_expr
    assert "u(" not in claude.billing_expr

    # 2. HTTP Image Relay: uses fixed(usd) * image_count, NEVER u()
    nano3 = plans["gemini-nano-banana-3"]
    assert nano3.billing_expr == 'tier("image", fixed(0.05)) * image_count'
    assert nano3.plugin_billing_expr == {}

    # 3. Character-billed TTS Relay: p-only (NEVER c or ao!)
    tts = plans["cosyvoice-v3.5-flash"]
    assert tts.billing_expr == 'tier("base", p * 10)'  # 0.73 CNY/10k = 73 CNY/1M = $10/1M chars
    assert "c *" not in tts.billing_expr and "ao *" not in tts.billing_expr

    # 4. ASR Relay: per_second * 60000 / fx
    asr = plans["qwen3-asr-flash"]
    assert asr.billing_expr.startswith('tier("base", p * ')
    assert "u(" not in asr.billing_expr

    # 5. Multi-plugin shared TaskPlugin image model (gpt-image-2): nested per-plugin u(), NEVER fixed()
    gpt_img = plans["gpt-image-2"]
    assert set(gpt_img.plugin_billing_expr.keys()) == {"linkmodel", "visionular", "qihu360-media"}
    for p_expr in gpt_img.plugin_billing_expr.values():
        assert 'u("image_count")' in p_expr
        assert "fixed(" not in p_expr

    # 6. Multi-plugin shared Seedream (doubao vs qihu360-media): distinct schemas per plugin!
    seedream55 = plans["doubao-seedream-5.5"]
    assert 'u("images_up_to_1_5k")' in seedream55.plugin_billing_expr["doubao"]
    assert 'u("images_above_1_5k")' in seedream55.plugin_billing_expr["doubao"]
    assert 'u("image_count")' in seedream55.plugin_billing_expr["qihu360-media"]

    # Seedream 5.0 (no lower tier): MUST NOT reference images_up_to_1_5k!
    seedream50 = plans["doubao-seedream-5.0"]
    assert "images_up_to_1_5k" not in seedream50.plugin_billing_expr["doubao"]
    assert 'u("images_above_1_5k")' in seedream50.plugin_billing_expr["doubao"]

    # 7. Seedance video: u("tokens") * usd_per_1m / 1000000
    seedance = plans["doubao-seedance-2.0"]
    assert 'u("tokens") * 10 / 1000000' in seedance.plugin_billing_expr["doubao"]

    # 8. Multi-plugin wan3.0-video: alibaba, qihu360-media, shanhai-wan all populated
    wan3 = plans["wan3.0-video"]
    assert set(wan3.plugin_billing_expr.keys()) == {"alibaba", "qihu360-media", "shanhai-wan"}

    # 9. Explicit negative checks on dual-mode validator
    with pytest.raises(sp.PricingValidationError, match="MUST NOT use u"):
        sp.validate_billing_expression('tier("base", u("seconds") * 0.1)', is_task=False, model_name="qwen-max")
    with pytest.raises(sp.PricingValidationError, match="MUST NOT use fixed"):
        sp.validate_billing_expression(
            'tier("base", fixed(0.1) * u("image_count"))', is_task=True, model_name="gpt-image-2", plugin_key="linkmodel"
        )
    with pytest.raises(sp.PricingValidationError, match="MUST NOT read chat variables"):
        sp.validate_billing_expression(
            'tier("base", u("image_count") * 0.1 + p * 1)', is_task=True, model_name="gpt-image-2", plugin_key="linkmodel"
        )
    with pytest.raises(sp.PricingValidationError, match="undeclared u\\(\\) keys"):
        sp.validate_billing_expression(
            'tier("base", u("images_up_to_1_5k") * 0.04)',
            is_task=True,
            model_name="doubao-seedream-5.0",
            plugin_key="doubao",
            allowed_usage_keys=sp.allowed_plugin_usage_keys("doubao", "image", {"doubao_has_lower_image_tier": False}),
        )


def test_pricing_sync_merge_409_optimistic_lock_retry_and_dry_run_masking(
    tmp_path: Path, capsys: pytest.CaptureFixture[str]
) -> None:
    plans = [
        sp.ModelPricingPlan(
            model_name="qwen-max",
            topology="relay",
            modality="text",
            billing_expr='tier("base", p * 1 + c * 4)',
            plugin_billing_expr={},
        ),
        sp.ModelPricingPlan(
            model_name="gpt-image-2",
            topology="task_plugin",
            modality="image",
            billing_expr='tier("base", u("image_count") * 0.05)',
            plugin_billing_expr={
                "linkmodel": 'tier("base", u("image_count") * 0.05)',
                "visionular": 'tier("base", u("image_count") * 0.05)',
            },
        ),
    ]

    get_count = 0
    patch_attempts: list[dict[str, Any]] = []

    def mock_transport(method: str, url: str, headers: dict[str, str], body: bytes | None) -> tuple[int, bytes]:
        nonlocal get_count
        assert headers["Authorization"] == "Bearer sk-test-root-pat-99999"
        if method == "GET" and url.endswith("/api/option/model_pricing"):
            get_count += 1
            return 200, json.dumps(
                {
                    "success": True,
                    "data": {
                        "empty_version": f"empty-v{get_count}",
                        "entries": [
                            {
                                "model_name": "qwen-max",
                                "version": f"qwen-v{get_count}",
                                "configured": {
                                    "ModelRatio": 10.0,
                                    "CompletionRatio": 3.0,
                                    "billing_setting.billing_mode": "ratio",
                                },
                            },
                            {
                                "model_name": "gpt-image-2",
                                "version": f"gptimg-v{get_count}",
                                "configured": {
                                    "billing_setting.plugin_billing_expr": {
                                        "legacy-other-plugin": 'tier("base", u("image_count") * 0.99)'
                                    }
                                },
                            },
                        ],
                    },
                }
            ).encode()

        if method == "PATCH" and url.endswith("/api/option/model_pricing"):
            payload = json.loads(body.decode("utf-8")) if body else {}
            patch_attempts.append(payload)
            # Fail first 2 attempts with 409 Conflict; succeed on attempt 3!
            if len(patch_attempts) <= 2:
                return 409, json.dumps({"success": False, "message": "model pricing changed; reload before saving"}).encode()
            return 200, json.dumps({"success": True, "data": {"updated_models": ["qwen-max", "gpt-image-2"]}}).encode()

        raise AssertionError(f"unexpected HTTP call: {method} {url}")

    client = sp.ModelPricingClient("https://gw.example.com", "sk-test-root-pat-99999", transport=mock_transport)
    result = sp.sync_pricing_to_server(plans, client, dry_run=False, max_retries=3)

    assert result["attempts"] == 3
    assert get_count == 3
    assert len(patch_attempts) == 3
    # Verify version refreshed on each retry
    assert patch_attempts[0]["changes"][0]["expected_version"] == "qwen-v1"
    assert patch_attempts[1]["changes"][0]["expected_version"] == "qwen-v2"
    assert patch_attempts[2]["changes"][0]["expected_version"] == "qwen-v3"

    # Verify merge preserved untouched legacy keys and untouched plugin entries!
    final_qwen = patch_attempts[2]["changes"][0]["pricing"]
    assert final_qwen["ModelRatio"] == 10.0
    assert final_qwen["CompletionRatio"] == 3.0
    assert final_qwen[sp.BILLING_MODE_KEY] == "tiered_expr"

    final_gptimg = patch_attempts[2]["changes"][1]["pricing"]
    assert final_gptimg[sp.PLUGIN_BILLING_EXPR_KEY]["legacy-other-plugin"] == 'tier("base", u("image_count") * 0.99)'
    assert final_gptimg[sp.PLUGIN_BILLING_EXPR_KEY]["linkmodel"] == 'tier("base", u("image_count") * 0.05)'
    assert final_gptimg[sp.PLUGIN_BILLING_EXPR_KEY]["visionular"] == 'tier("base", u("image_count") * 0.05)'

    # Exhausting all 3 retries on perpetual 409 raises PricingAPIError(409)
    def always_409(method: str, url: str, headers: dict[str, str], body: bytes | None) -> tuple[int, bytes]:
        if method == "GET":
            return 200, json.dumps({"success": True, "data": {"empty_version": "ev1", "entries": []}}).encode()
        return 409, json.dumps({"success": False, "message": "conflict"}).encode()

    conflict_client = sp.ModelPricingClient("https://gw.example.com", "sk-test-root-pat-99999", transport=always_409)
    with pytest.raises(sp.PricingAPIError) as exc_info:
        sp.sync_pricing_to_server(plans, conflict_client, dry_run=False, max_retries=3)
    assert exc_info.value.status_code == 409

    # CLI --dry-run produces diff and masks root token
    ssot = ic.load_ssot(SSOT_PATH)
    snap_path = tmp_path / "pricing_snapshot.json"
    snap_path.write_text(json.dumps(make_complete_pricing_snapshot(ssot)), encoding="utf-8")
    rc = sp.main(
        [
            "--ssot",
            str(SSOT_PATH),
            "--pricing-json",
            str(snap_path),
            "--root-token",
            "sk-test-root-secret-DO-NOT-LEAK",
            "--dry-run",
        ]
    )
    assert rc == 0
    captured = capsys.readouterr()
    assert "sk-test-root-secret-DO-NOT-LEAK" not in (captured.out + captured.err)
    dry_res = json.loads(captured.out)
    assert dry_res["dry_run"] is True
    assert dry_res["total_models"] == len(ssot["models"])
    assert dry_res["pending_changes"] == len(ssot["models"])


# ---------------------------------------------------------------------------
# 6. reconcile_cost.sql Structural & Contract Checks
# ---------------------------------------------------------------------------


def test_reconcile_cost_sql_covers_required_reconciliation_contracts() -> None:
    sql = RECONCILE_SQL_PATH.read_text(encoding="utf-8")

    # Core tables joined
    assert "FROM logs l" in sql
    assert "LEFT JOIN tasks t ON t.task_id" in sql
    assert "LEFT JOIN channels c" in sql

    # Upstream model name resolution
    assert "COALESCE(NULLIF(r.other_json->>'upstream_model_name', ''), r.client_model_name)" in sql

    # Task deduplication + terminal tasks.private_data usage_facts + Type=6 refund deduction
    assert "task_logs_dedup" in sql
    assert "t.private_data::jsonb #> '{billing_context,tiered_snapshot,usage_facts}'" in sql
    assert "WHEN tl.type = 2 THEN tl.quota WHEN tl.type = 6 THEN -tl.quota" in sql

    # usage_semantic branching + 5m / 1h / 12h cache columns
    assert "usage_semantic" in sql
    assert "cache_creation_tokens_5m" in sql
    assert "cache_creation_tokens_1h" in sql
    assert "cache_creation_tokens_12h" in sql

    # Anomaly variance buckets
    assert "local_count_tokens" in sql
    assert "stream_status" in sql
    assert "use_channel" in sql
    assert "quota_saturation" in sql
    assert "task_facts_drift" in sql
    assert "failed_task_unrefunded" in sql

    # Approximate channel-K proxy disclaimer + exact finance-close provider_model_unit_cost CTE template
    assert "APPROXIMATE channel-tier proxy ONLY" in sql
    assert "provider_model_unit_cost AS" in sql
    assert "exact_cost_usd" in sql
    assert "exact_gross_margin_usd" in sql

    # Fixed cache_write_5m subtraction formula (GREATEST(cc - cc1h - cc12h, 0))
    assert "GREATEST(" in sql
    assert "cache_creation_tokens_12h" in sql

    # Fixed stream_status whitelist: includes handler_stop, omits non-existent completed/stop
    assert "'handler_stop'" in sql
    assert "'completed', 'stop'" not in sql

    # Fixed Bucket 7: full-lifecycle Type IN (2, 6) refund join across UTC midnight
    assert "JOIN LATERAL (" in sql
    assert "FULL-LIFECYCLE" in sql

    # MySQL 8.0+ compatibility counterpart annotated (including Section 3 anomaly buckets)
    assert "MySQL >= 8.0" in sql
    assert "MySQL 8.0+ Section 3: Anomaly & Variance Buckets" in sql
    assert "JSON_UNQUOTE(JSON_EXTRACT(" in sql
    assert "JSON_LENGTH(" in sql

    # SQLite adaptation notes & LOG_DSN / ClickHouse split-DB deployment note
    assert "SQLite >= 3.38" in sql
    assert "json_extract(" in sql
    assert "LOG_DSN" in sql
    assert "ClickHouse" in sql


# ---------------------------------------------------------------------------
# 7. P0/P1 Regression Tests: PG Snapshot Adapter, Task Schemas, Import Safety & Routing
# ---------------------------------------------------------------------------


def test_pricing_export_sql_schemas_payg_and_1m_unit_scaling() -> None:
    sql = sp.DOLPHIN_EXPORT_PRICING_SQL
    for required in (
        "pricing.public_price_publications",
        "pricing.public_price_items",
        "pricing.pricing_plans",
        "pricing.pricing_rules",
        "pricing.sell_price_versions",
        "catalog.models",
        "pp.plan_code = 'payg'",
        "pr.plan_id IS NULL",
        "fx_usd_cny",
        "am.pricing_unit IN ('token', 'video_token', 'hybrid', 'character')",
        "am.input_unit_price * 1000000",
        "am.output_unit_price * 1000000",
        "am.cached_input_unit_price * 1000000",
        "am.cached_write_unit_price * 1000000",
    ):
        assert required in sql, f"missing expected SQL clause: {required}"


def test_pricing_pg_snapshot_adapter_all_modalities_and_fx_fallback() -> None:
    ssot = ic.load_ssot(SSOT_PATH)
    # Build a subset raw-PG-style snapshot and validate each real PG shape via model_filter.
    raw_pg_snapshot = {
        "source": "dolphinlitepark_production_pg",
        "currency": "CNY",
        "fx_usd_cny": 7.0,
        "models": {
            # 1. Raw PG per-single-token unit prices (token mode -> auto × 1e6)
            "qwen-max": {
                "pricing_unit": "token",
                "input_unit_price": "0.000007",
                "output_unit_price": "0.000021",
                "cached_input_unit_price": "0.0000007",
                "cached_write_unit_price": "0.00000875",
            },
            # 2. Raw PG tiered context-window pricing_tiers (`0_32768`, `32769_131072`)
            "claude-opus-4.7": {
                "pricing_unit": "token",
                "input_per_1m": "35",
                "output_per_1m": "175",
                "pricing_tiers": {
                    "time_of_day": {"windows": []},
                    "0_32768": {
                        "input_unit_price": "0.000007",
                        "output_unit_price": "0.000028",
                        "cached_input_unit_price": "0.0000007",
                    },
                    "32769_131072": {
                        "input_unit_price": "0.000014",
                        "output_unit_price": "0.000056",
                    },
                },
            },
            # 3. Raw PG video_second with uppercase resolution pricing_tiers (`platform_cny_per_sec`)
            "MiniMax-H3": {
                "pricing_unit": "video_second",
                "image_unit_price": "0.70",
                "pricing_tiers": {
                    "768P": {"platform_cny_per_sec": "0.70"},
                    "2K": {"platform_cny_per_sec": "1.40"},
                },
            },
            # 4. Flat video_second fallback to `image_unit_price`
            "ltx-2.3": {
                "pricing_unit": "video_second",
                "image_unit_price": "0.35",
                "pricing_tiers": None,
            },
            # 5. audio_second fallback to `image_unit_price`
            "qwen3-asr-flash": {
                "pricing_unit": "audio_second",
                "image_unit_price": "0.0007",
            },
            # 6. character TTS (raw per-single-char `input_unit_price` -> × 1e6 -> per-1M chars)
            "cosyvoice-v3.5-flash": {
                "pricing_unit": "character",
                "input_unit_price": "0.00007",
            },
            # 7. character TTS (SQL-scaled `input_per_1m`)
            "qwen3-tts-flash": {
                "pricing_unit": "character",
                "input_per_1m": "70",
            },
            # 8. Fixed request (`3d` & `document`) fallback to `image_unit_price`
            "tripo-h3.1": {
                "pricing_unit": "request",
                "image_unit_price": "1.40",
            },
            "mineru-html": {
                "pricing_unit": "request",
                "image_unit_price": "0.70",
            },
            # 9. video_token with uppercase resolution pricing_tiers (`video_token_price_1m`)
            "doubao-seedance-2.0": {
                "pricing_unit": "video_token",
                "output_per_1m": "70",
                "pricing_tiers": {
                    "480P": {"video_token_price_1m": 35, "video_token_price_1m_input_video": 21},
                    "720P": {"video_token_price_1m": 70, "video_token_price_1m_input_video": 42},
                },
            },
            # 10. Flat image (pricing_tiers NULL) across all 3 gpt-image-2 plugins
            "gpt-image-2": {
                "pricing_unit": "image",
                "image_unit_price": "0.35",
                "pricing_tiers": None,
            },
        },
    }

    target_set = set(raw_pg_snapshot["models"].keys())
    # Omit fx_rate -> MUST pick up snapshot top-level fx_usd_cny = 7.0!
    plans = {
        p.model_name: p
        for p in sp.build_pricing_plans(ssot, raw_pg_snapshot, fx_rate=None, model_filter=target_set)
    }

    assert plans["qwen-max"].billing_expr == 'tier("base", p * 1 + c * 3 + cr * 0.1 + cc * 1.25)'
    assert (
        plans["claude-opus-4.7"].billing_expr
        == 'len <= 32768 ? tier("ctx_0_32768", p * 1 + c * 4 + cr * 0.1) : tier("ctx_32769_131072", p * 2 + c * 8)'
    )
    assert (
        plans["MiniMax-H3"].plugin_billing_expr["hailuo"]
        == 'u("resolution") == "768P" ? tier("768P", u("seconds") * 0.1) : tier("2K", u("seconds") * 0.2)'
    )
    assert plans["MiniMax-H3"].plugin_billing_expr["qihu360-media"] == plans["MiniMax-H3"].plugin_billing_expr["hailuo"]
    assert plans["ltx-2.3"].plugin_billing_expr["h100-cluster"] == 'tier("base", u("seconds") * 0.05)'
    assert plans["qwen3-asr-flash"].billing_expr == 'tier("base", p * 6)'  # 0.0007 / 7.0 * 60000 = 6
    assert plans["cosyvoice-v3.5-flash"].billing_expr == 'tier("base", p * 10)'
    assert plans["qwen3-tts-flash"].billing_expr == 'tier("base", p * 10)'
    assert plans["tripo-h3.1"].plugin_billing_expr["dashscope-extra"] == 'tier("base", u("count") * 0.2)'
    assert plans["mineru-html"].plugin_billing_expr["h100-cluster"] == 'tier("base", u("count") * 0.1)'

    # doubao-seedance-2.0 lowercases resolutions & includes video_input branches
    sd20_expr = plans["doubao-seedance-2.0"].plugin_billing_expr["doubao"]
    assert 'u("resolution") == "480p" && u("video_input") == "video"' in sd20_expr
    assert 'tier("480p_video_input", u("tokens") * 3 / 1000000)' in sd20_expr
    assert 'tier("480p", u("tokens") * 5 / 1000000)' in sd20_expr
    assert 'tier("720p_video_input", u("tokens") * 6 / 1000000)' in sd20_expr
    assert 'tier("720p", u("tokens") * 10 / 1000000)' in sd20_expr
    assert "480P" not in sd20_expr and "720P" not in sd20_expr

    # gpt-image-2 flat when pricing_tiers is None
    for plugin_k in ("linkmodel", "visionular", "qihu360-media"):
        assert plans["gpt-image-2"].plugin_billing_expr[plugin_k] == 'tier("base", u("image_count") * 0.05)'

    # Explicit fx_rate overrides snapshot fx_usd_cny
    override_plans = sp.build_pricing_plans(
        ssot, raw_pg_snapshot, fx_rate=Decimal("10"), model_filter={"qwen3-tts-flash"}
    )
    assert override_plans[0].billing_expr == 'tier("base", p * 7)'


def test_pricing_sanity_lower_bound_guard_and_allow_sub_milli() -> None:
    ssot = ic.load_ssot(SSOT_PATH)
    bad_cny_snap = {
        "currency": "CNY",
        "fx_usd_cny": 7.3,
        "models": {
            "qwen-max": {
                "pricing_unit": "token",
                # Accidental unscaled per-token value placed into input_per_1m!
                "input_per_1m": "0.00001",
                "output_per_1m": "0.00003",
            }
        },
    }
    with pytest.raises(sp.PricingValidationError, match="sanity lower bound"):
        sp.build_pricing_plans(ssot, bad_cny_snap, model_filter={"qwen-max"})

    bad_usd_snap = {
        "currency": "USD",
        "models": {
            "qwen-max": {
                "pricing_unit": "token",
                "input_per_1m": "0.00005",
                "output_per_1m": "0.0002",
            }
        },
    }
    with pytest.raises(sp.PricingValidationError, match="sanity lower bound"):
        sp.build_pricing_plans(ssot, bad_usd_snap, model_filter={"qwen-max"})

    # Explicit allow_sub_milli=True permits sub-milli override.
    allowed = sp.build_pricing_plans(ssot, bad_cny_snap, model_filter={"qwen-max"}, allow_sub_milli=True)
    assert len(allowed) == 1
    assert "p * 0.000001" in allowed[0].billing_expr


def test_task_plugin_schemas_enums_seedream_360_happywan_and_seedance() -> None:
    ssot = ic.load_ssot(SSOT_PATH)
    snap = {
        "currency": "CNY",
        "fx_usd_cny": 7.3,
        "models": {
            "gpt-image-2": {"quality_prices": {"1k": "0.365", "2K": "0.73", "4k": "1.46"}},
            "doubao-seedream-5.0-pro": {
                # Deliberately omit `unit_price` — qihu360-media must NOT crash!
                "unit_price_up_to_1_5k": "0.146",
                "unit_price_above_1_5k": "0.292",
            },
            "doubao-seedream-5.5": {
                "unit_price_up_to_1_5k": "0.219",
                "unit_price_above_1_5k": "0.438",
            },
            "doubao-seedance-1.0-pro": {
                "resolution_token_prices_per_1m": {"480P": "36.5", "720P": "73.0", "1080P": "109.5"},
                "video_input_per_1m_tokens": "18.25",
            },
            "doubao-seedance-2.0-mini": {
                # Includes 1080P which SEEDANCE_2_0_LIGHT_PROFILE does not declare -> filtered out.
                "resolution_token_prices_per_1m": {"480P": "36.5", "720P": "73.0", "1080P": "109.5"},
            },
            "happywan-prime": {
                "resolution_prices": {"480P": "0.73", "720P": "1.46", "1080P": "2.19"},
            },
            "qwen-image-edit-plus": {"unit_price": "0.365"},
        },
    }

    plans = {
        p.model_name: p
        for p in sp.build_pricing_plans(ssot, snap, model_filter=set(snap["models"].keys()))
    }

    # 1. gpt-image-2 unified 1K/2K/4K across all 3 plugins
    expected_gpt2 = (
        'u("quality") == "1K" ? tier("1K", u("image_count") * 0.05) : '
        'u("quality") == "2K" ? tier("2K", u("image_count") * 0.1) : '
        'tier("4K", u("image_count") * 0.2)'
    )
    for pk in ("linkmodel", "visionular", "qihu360-media"):
        assert plans["gpt-image-2"].plugin_billing_expr[pk] == expected_gpt2

    # Legacy 360 quality names rejected!
    with pytest.raises(sp.PricingValidationError, match="invalid quality key"):
        sp.build_pricing_plans(
            ssot,
            {"currency": "CNY", "models": {"gpt-image-2": {"quality_prices": {"low": "0.365", "high": "1.46"}}}},
            model_filter={"gpt-image-2"},
        )

    # 2. doubao-seedream-5.0-pro & 5.5 on qihu360-media map cleanly without `unit_price`
    assert (
        plans["doubao-seedream-5.0-pro"].plugin_billing_expr["qihu360-media"]
        == 'u("quality") == "1K" ? tier("1K", u("image_count") * 0.02) : tier("above_1_5k", u("image_count") * 0.04)'
    )
    assert (
        plans["doubao-seedream-5.5"].plugin_billing_expr["qihu360-media"]
        == 'u("quality") == "1K" ? tier("1K", u("image_count") * 0.03) : tier("above_1_5k", u("image_count") * 0.06)'
    )

    # 3. doubao-seedance-1.0-pro lowercases resolutions and NEVER emits video_input
    sd10 = plans["doubao-seedance-1.0-pro"].plugin_billing_expr["doubao"]
    assert 'u("resolution") == "480p"' in sd10
    assert 'u("resolution") == "720p"' in sd10
    assert 'tier("1080p", u("tokens") * 15 / 1000000)' in sd10
    assert "video_input" not in sd10

    # 4. doubao-seedance-2.0-mini filters out undeclared 1080p
    sd20_mini = plans["doubao-seedance-2.0-mini"].plugin_billing_expr["doubao"]
    assert 'u("resolution") == "480p"' in sd20_mini
    assert 'tier("720p", u("tokens") * 10 / 1000000)' in sd20_mini
    assert "1080p" not in sd20_mini

    # 5. alibaba happywan-prime includes (u("seconds") + u("input_video_seconds") * 0.6) * usd
    hw = plans["happywan-prime"].plugin_billing_expr["alibaba"]
    assert '(u("seconds") + u("input_video_seconds") * 0.6) * 0.1' in hw
    assert '(u("seconds") + u("input_video_seconds") * 0.6) * 0.2' in hw
    assert '(u("seconds") + u("input_video_seconds") * 0.6) * 0.3' in hw

    # 6. Tightened allowed_plugin_usage_keys per actual usageProfiles
    assert "video_input" not in sp.allowed_plugin_usage_keys(
        "doubao", "video", ssot["models"]["doubao-seedance-1.0-pro"], model_name="doubao-seedance-1.0-pro"
    )
    assert "video_input" in sp.allowed_plugin_usage_keys(
        "doubao", "video", ssot["models"]["doubao-seedance-2.0"], model_name="doubao-seedance-2.0"
    )
    for sr_no_layer in ("doubao-seedream-4.0", "doubao-seedream-4.5", "doubao-seedream-5.0"):
        assert "layer_decomposition" not in sp.allowed_plugin_usage_keys(
            "doubao", "image", ssot["models"][sr_no_layer], model_name=sr_no_layer
        )
    assert "audio" not in sp.allowed_plugin_usage_keys(
        "alibaba", "video", ssot["models"]["wan3.0-video"], model_name="wan3.0-video"
    )
    assert sp.allowed_plugin_usage_keys(
        "alibaba", "video", ssot["models"]["happywan-prime"], model_name="happywan-prime"
    ) == frozenset({"seconds", "resolution", "input_video_seconds"})
    assert sp.allowed_plugin_usage_keys(
        "alibaba", "image", ssot["models"]["qwen-image-edit-plus"], model_name="qwen-image-edit-plus"
    ) == frozenset({"image_count"})


def test_pricing_alias_mismatch_warning_model_filter_and_check_issues(
    capsys: pytest.CaptureFixture[str],
) -> None:
    ssot = ic.load_ssot(SSOT_PATH)
    snap = {
        "currency": "CNY",
        "fx_usd_cny": 7.3,
        "models": {
            "lf/minimax-h3-image": {"pricing_unit": "image", "unit_price": "0.365"},
            "lf/minimax-h3-image-pro": {"pricing_unit": "image", "unit_price": "0.73"},
        },
    }
    warnings_out: list[str] = []
    plans = sp.build_pricing_plans(
        ssot, snap, model_filter={"minimax-h3-image"}, warnings_out=warnings_out
    )
    assert len(plans) == 1
    assert len(warnings_out) == 1
    assert "lf/minimax-h3-image-pro" in warnings_out[0]
    err_out = capsys.readouterr().err
    assert "WARNING:" in err_out and "minimax-h3-image" in err_out

    # Unknown --model raises PricingValidationError
    with pytest.raises(sp.PricingValidationError, match="unknown canonical model"):
        sp.build_pricing_plans(ssot, snap, model_filter={"nonexistent-model"})

    # Post-sync GET /api/option/model_pricing/issues check
    calls: list[tuple[str, str]] = []

    def mock_transport(method: str, url: str, headers: dict[str, str], body: bytes | None) -> tuple[int, bytes]:
        calls.append((method, url))
        if method == "GET" and url.endswith("/api/option/model_pricing"):
            return 200, json.dumps({"success": True, "data": {"empty_version": "v0", "entries": []}}).encode()
        if method == "PATCH" and url.endswith("/api/option/model_pricing"):
            return 200, json.dumps({"success": True, "data": {"updated_models": ["minimax-h3-image"]}}).encode()
        if method == "GET" and url.endswith("/api/option/model_pricing/issues"):
            return 200, json.dumps({"success": True, "data": [{"model_name": "demo", "issue": "stale"}]}).encode()
        raise AssertionError(f"unexpected call: {method} {url}")

    client = sp.ModelPricingClient("https://gw.example.com", "sk-test-root-pat", transport=mock_transport)
    res = sp.sync_pricing_to_server(plans, client, dry_run=False, check_issues=True)
    assert res["pricing_issues_count"] == 1
    assert res["pricing_issues"] == [{"model_name": "demo", "issue": "stale"}]
    assert ("GET", "https://gw.example.com/api/option/model_pricing/issues") in calls


def test_import_channels_merge_settings_scoped_dups_partial_failure_and_verify_volc(
    tmp_path: Path, capsys: pytest.CaptureFixture[str]
) -> None:
    ssot = make_minimal_ssot()
    ssot["models"]["doubao-seedance-2.0"] = {
        "visibility": "public_plaza",
        "topology": "task_plugin",
        "modality": "video",
        "task_plugins": ["doubao"],
        "legacy_lf_names": ["lf/doubao-seedance-2.0"],
    }
    ssot["channels"] = [
        {
            "name": "target-update-ch",
            "provider_code": "p1",
            "type": 1,
            "base_url": "https://api.example.com/v1",
            "tag": "dlp:p1",
            "group": "default,authorized,internal",
            "cost_multiplier": 0.45,
            "weight": 100,
            "is_primary_balance_channel": True,
            "remark": "primary",
            "models": ["qwen-max"],
        },
        {
            "name": "target-volc-ch",
            "provider_code": "shanhai",
            "type": 54,
            "base_url": "https://nova.shanhaix.com/api/v3",
            "tag": "dlp:shanhai",
            "group": "default,authorized,internal",
            "cost_multiplier": 0.44,
            "weight": 100,
            "is_primary_balance_channel": True,
            "remark": "seedance",
            "volc_asset": {
                "base_url": "https://nova.shanhaix.com/api/v3/ark",
                "project_name": "default",
                "default_group": "",
                "provider_flavor": "shanhai",
            },
            "models": ["doubao-seedance-2.0"],
        },
    ]
    secrets = {
        "p1": ic.ProviderSecret(api_key="sk-test-p1-secret-99999"),
        "shanhai": ic.ProviderSecret(
            api_key="nova_sk_test_shanhai_88888",
            volc_asset_access_key_id="AK-TEST-VOLC-77777",
            volc_asset_secret_key="SK-TEST-VOLC-66666",
        ),
    }
    plans = ic.build_and_validate_channel_plans(ssot, secrets, require_secrets=True)

    captured_put: dict[str, Any] = {}
    volc_test_called = False

    def mock_transport(method: str, url: str, headers: dict[str, str], body: bytes | None) -> tuple[int, bytes]:
        nonlocal volc_test_called
        parsed_body = json.loads(body.decode("utf-8")) if body else None
        if method == "GET" and "/api/channel/?" in url:
            assert "id_sort=true" in url
            return 200, json.dumps(
                {
                    "success": True,
                    "data": {
                        "total": 3,
                        "items": [
                            # Unrelated pre-existing duplicate names MUST be ignored!
                            {"id": 1, "name": "legacy-unrelated-dup", "status": 1},
                            {"id": 2, "name": "legacy-unrelated-dup", "status": 1},
                            {
                                "id": 50,
                                "name": "target-update-ch",
                                "status": 3,  # auto-banned -> must stay preserved!
                                "setting": json.dumps(
                                    {
                                        "proxy": "http://proxy.internal:8080",
                                        "system_prompt": "keep-me",
                                        "request_plugins": ["audit-log"],
                                        "plugin_config": {"foo": "bar"},
                                        "cost_multiplier": 0.99,
                                    }
                                ),
                                "settings": json.dumps(
                                    {
                                        "thinking_to_content": True,
                                        "pass_through_body_enabled": True,
                                    }
                                ),
                            },
                        ],
                    },
                }
            ).encode()
        if method == "PUT" and url.endswith("/api/channel/"):
            assert parsed_body is not None
            captured_put.update(parsed_body)
            return 200, json.dumps({"success": True, "data": parsed_body}).encode()
        if method == "POST" and url.endswith("/api/channel/"):
            return 200, json.dumps({"success": True, "data": {"id": 88}}).encode()
        if method == "PUT" and url.endswith("/api/channel/88/volc-asset"):
            return 200, json.dumps({"success": True, "data": {"configured": True}}).encode()
        if method == "POST" and url.endswith("/api/channel/88/volc-asset/test"):
            volc_test_called = True
            return 200, json.dumps({"success": True, "data": {"ok": True, "latency_ms": 42}}).encode()
        raise AssertionError(f"unexpected HTTP call: {method} {url}")

    client = ic.NewAPIChannelClient("https://gw.example.com", "sk-test-admin", transport=mock_transport)
    results = ic.apply_channel_plans(
        plans,
        client,
        dry_run=False,
        force_status=False,
        verify_volc_asset=True,
        known_secrets=ic.collect_secret_values(secrets, ["sk-test-admin"]),
    )

    # Admin keys in setting & settings preserved while script-managed cost_multiplier updated!
    merged_setting = json.loads(captured_put["setting"])
    assert merged_setting["cost_multiplier"] == 0.45
    assert merged_setting["proxy"] == "http://proxy.internal:8080"
    assert merged_setting["system_prompt"] == "keep-me"
    assert merged_setting["request_plugins"] == ["audit-log"]
    assert merged_setting["plugin_config"] == {"foo": "bar"}

    merged_settings = json.loads(captured_put["settings"])
    assert merged_settings["thinking_to_content"] is True
    assert merged_settings["pass_through_body_enabled"] is True

    # Auto-banned status (3) preserved without POST /:id/status
    assert results[0]["status"] == 3 and results[0]["status_preserved"] is True

    # --verify-volc-asset called POST /api/channel/88/volc-asset/test
    assert volc_test_called is True
    assert results[1]["volc_asset_verified"] is True
    assert results[1]["volc_asset_test"] == {"ok": True, "latency_ms": 42}

    # Mid-run failure emits structured PartialImportError with completed channel IDs!
    def failing_transport(method: str, url: str, headers: dict[str, str], body: bytes | None) -> tuple[int, bytes]:
        if method == "GET":
            return 200, json.dumps({"success": True, "data": {"total": 0, "items": []}}).encode()
        if method == "POST" and url.endswith("/api/channel/"):
            parsed = json.loads(body.decode("utf-8")) if body else {}
            if parsed["channel"]["name"] == "target-update-ch":
                return 200, json.dumps({"success": True, "data": {"id": 101}}).encode()
            return 500, json.dumps({"success": False, "message": "boom on second channel"}).encode()
        raise AssertionError(f"unexpected call: {method} {url}")

    fail_client = ic.NewAPIChannelClient("https://gw.example.com", "sk-test-admin", transport=failing_transport)
    with pytest.raises(ic.PartialImportError) as exc_info:
        ic.apply_channel_plans(plans, fail_client, dry_run=False)
    summary = exc_info.value.to_dict()
    assert summary["partial_failure"] is True
    assert summary["completed_count"] == 1
    assert summary["completed_channel_ids"] == [101]
    assert summary["failed_channel"] == "target-volc-ch"
    assert summary["failed_step"] == "create_channel"
    assert summary["remaining_channels"] == []

    # CLI help documents task_plugin.bind requirement and legacy --user-id
    help_text = ic.build_arg_parser().format_help()
    assert "task_plugin.bind" in help_text
    assert "--force-status" in help_text
    assert "--verify-volc-asset" in help_text
    assert "--user-id" in help_text


def test_ssot_gemini_routing_splits_disjointness_and_zero_k_inversions() -> None:
    ssot = ic.load_ssot(SSOT_PATH)
    plans = ic.build_and_validate_channel_plans(ssot)
    by_name = {p.name: p for p in plans}

    # Exact channel count matches YAML header comment
    raw_yaml = SSOT_PATH.read_text(encoding="utf-8")
    m = re.search(r"Logical Channel Split Templates \((\d+) logical channels", raw_yaml)
    assert m is not None
    assert int(m.group(1)) == len(plans) == 51

    # Cross-topology fallback routes explicitly documented in YAML comments
    assert "gemini-3.1-flash-image" in raw_yaml
    assert "gemini-3.1-flash-image-preview" in raw_yaml
    assert "MiniMax/MiniMax-H3" in raw_yaml

    # ZERO Gemini models remain on any NewAPI(60) channel!
    for p in plans:
        if p.channel_type == ic.CHANNEL_TYPE_NEWAPI:
            gem_models = [mod for mod in p.models if mod.startswith("gemini-")]
            assert not gem_models, f"NewAPI(60) channel {p.name} must not serve Gemini models: {gem_models}"

    # Gemini-only aggregators switched to OpenAI(1) keeping exact priorities
    assert by_name["鲸彩-Gemini专线"].channel_type == ic.CHANNEL_TYPE_OPENAI
    assert by_name["鲸彩-Gemini专线"].priority == 600
    assert by_name["云启-Gemini"].channel_type == ic.CHANNEL_TYPE_OPENAI
    assert by_name["云启-Gemini"].priority == 450

    # Mixed Claude+Gemini aggregators split cleanly: Claude on NewAPI(60), Gemini on OpenAI(1) with skip_balance_sync=True
    for claude_ch, gemini_ch, expected_tag in (
        ("芯化和云海外-Claude档", "芯化和云海外-Gemini档", "芯化和云海外"),
        ("360商中-文本高价档", "360商中-Gemini高价档", "360商中"),
        ("360商中-文本兜底档", "360商中-Gemini兜底档", "360商中"),
    ):
        assert by_name[claude_ch].channel_type == ic.CHANNEL_TYPE_NEWAPI
        assert by_name[gemini_ch].channel_type == ic.CHANNEL_TYPE_OPENAI
        assert by_name[gemini_ch].tag == expected_tag
        assert by_name[gemini_ch].settings.get("skip_balance_sync") is True
        assert set(by_name[claude_ch].models).isdisjoint(set(by_name[gemini_ch].models))
        assert all(m.startswith("gemini-") for m in by_name[gemini_ch].models)

    # Inversion fix #1: doubao-seedance-2.0-mini (shanhai > ant-mini K=0.45 > yutao K=0.49 > volc-t1)
    assert by_name["山海Nova-Seedance专线"].priority > by_name["鲸彩-Seedance2.0Mini专线"].priority
    assert by_name["鲸彩-Seedance2.0Mini专线"].priority > by_name["火山引擎玉涛-Seedance"].priority
    assert by_name["火山引擎玉涛-Seedance"].priority > by_name["火山引擎-低价档"].priority
    assert by_name["鲸彩-Seedance2.0Mini专线"].settings.get("skip_balance_sync") is True
    assert "doubao-seedance-2.0-mini" not in by_name["鲸彩-Seedance2.0Fast专线"].models

    # Inversion fix #2: glm-5.3-flash (chemcloud-t1 K=0.42 > dashscope-t1 K=0.64 > logicuary-glm K=0.67 > qihu360-t3 K=0.67)
    assert "glm-5.3-flash" not in by_name["360商中-文本中价档"].models
    assert "glm-5.3-flash" in by_name["360商中-文本高价档"].models
    assert by_name["芯化和云国内-低价档"].priority > by_name["阿里云百炼-三方模型档"].priority
    assert by_name["阿里云百炼-三方模型档"].priority > by_name["Logicuary-智谱GLM"].priority
    assert by_name["Logicuary-智谱GLM"].priority > by_name["360商中-文本高价档"].priority

    # Live smoke-test routing fix: deepseek-v4-* removed from dlp-volcengine-t1-low (closed Ark endpoints)
    volc_t1 = by_name["火山引擎-低价档"]
    assert "deepseek-v4-flash" not in volc_t1.models
    assert "deepseek-v4-pro" not in volc_t1.models
    assert "deepseek-v4-flash" not in volc_t1.model_mapping
    assert "deepseek-v4-pro" not in volc_t1.model_mapping
    assert volc_t1.models == [
        "doubao-seedream-4.0",
        "doubao-seedream-5.0",
        "doubao-seedream-5.0-flash",
        "doubao-seedream-5.0-pro",
        "doubao-seedance-2.0-mini",
    ]
    assert {p.name for p in plans if "deepseek-v4-flash" in p.models} == {
        "360商中-文本低价档",
        "Logicuary-DeepSeek",
        "鲸彩-DeepSeek专线",
        "阿里云百炼-三方模型档",
    }
    assert {p.name for p in plans if "deepseek-v4-pro" in p.models} == {
        "Logicuary-DeepSeek",
        "鲸彩-DeepSeek专线",
        "360商中-文本中价档",
        "阿里云百炼-三方模型档",
    }

    # Disabling dlp-ant-gemini (prod status=2 awaiting Covect stock) leaves 0 orphaned models
    served_without_ant_gemini = {m for p in plans if p.name != "鲸彩-Gemini专线" for m in p.models}
    assert set(ssot["models"].keys()) - served_without_ant_gemini == set()
    for gem_model in by_name["鲸彩-Gemini专线"].models:
        backups = {p.name for p in plans if p.name != "鲸彩-Gemini专线" and gem_model in p.models}
        assert backups, f"{gem_model} must have at least one backup channel when dlp-ant-gemini is disabled"

    # Global zero K-inversion invariant across all canonical models
    routes_by_model: dict[str, list[ic.ChannelPlan]] = {}
    for p in plans:
        for mod in p.models:
            routes_by_model.setdefault(mod, []).append(p)
    for mod, routes in routes_by_model.items():
        for i, a in enumerate(routes):
            for b in routes[i + 1 :]:
                assert not (a.priority > b.priority and a.cost_multiplier > b.cost_multiplier), (
                    f"K-inversion on {mod}: {a.name}(P={a.priority},K={a.cost_multiplier}) vs "
                    f"{b.name}(P={b.priority},K={b.cost_multiplier})"
                )
                assert not (b.priority > a.priority and b.cost_multiplier > a.cost_multiplier), (
                    f"K-inversion on {mod}: {b.name}(P={b.priority},K={b.cost_multiplier}) vs "
                    f"{a.name}(P={a.priority},K={a.cost_multiplier})"
                )


def test_reconcile_cost_sql_json_guards_and_bucket6_dedup() -> None:
    """[P1-21] Verify every t.properties/t.private_data JSON cast/extract is guarded and Bucket 6 deduplicates per task_id."""
    sql = RECONCILE_SQL_PATH.read_text(encoding="utf-8")

    # No unguarded PG ::jsonb casts on t.properties or t.private_data
    for line_no, line in enumerate(sql.splitlines(), 1):
        stripped = line.strip()
        if stripped.startswith("--"):
            continue
        if re.search(r"t\.(properties|private_data)::jsonb", stripped):
            assert stripped.startswith("THEN "), (
                f"reconcile_cost.sql:{line_no} has unguarded PG jsonb cast: {stripped}"
            )
        if re.search(r"JSON_EXTRACT\(t\.(properties|private_data)", stripped):
            assert "IF(JSON_VALID(t." in stripped, (
                f"reconcile_cost.sql:{line_no} has unguarded MySQL JSON_EXTRACT: {stripped}"
            )

    # MySQL Section 4 aligns with PG: latest_log_usage_facts fallback + all 4 task usage metrics
    mysql_section = sql.split("SECTION 4 (MySQL", 1)[1]
    assert "latest_log_usage_facts" in mysql_section
    for metric in (
        "total_video_seconds",
        "total_seedance_tokens",
        "total_task_images",
        "total_task_count_units",
    ):
        assert metric in mysql_section, f"MySQL Section 4 missing metric {metric}"

    # Both PG and MySQL Bucket 6 compare guarded tasks.private_data against full-lifecycle latest_log_usage_facts
    # without clipping at end_ts (preventing cross-UTC-midnight false positives).
    pg_section = sql.split("SECTION 4 (MySQL", 1)[0]
    pg_bucket6 = pg_section.split("Bucket 6:", 1)[1].split("Bucket 7:", 1)[0]
    assert "GROUP BY pl.other_json->>'task_id'" in pg_bucket6
    assert "latest_log_usage_facts" in pg_bucket6
    assert "IS DISTINCT FROM lifecycle.latest_log_usage_facts" in pg_bucket6
    assert "FROM logs l_all" in pg_bucket6
    assert "l_all.created_at < p.as_of" in pg_bucket6
    assert "jsonb_typeof(l_all.other::jsonb->'usage_facts') = 'object'" in pg_bucket6
    assert "jsonb_typeof(t.private_data::jsonb #> '{billing_context,tiered_snapshot,usage_facts}') = 'object'" in pg_bucket6

    mysql_bucket6 = mysql_section.split("Bucket 6:", 1)[1].split("Bucket 7:", 1)[0]
    assert "ROW_NUMBER() OVER" in mysql_bucket6
    assert "latest_log_usage_facts" in mysql_bucket6
    assert "<=> ltf.latest_log_usage_facts" in mysql_bucket6
    assert "FROM logs l_all" in mysql_bucket6
    assert "l_all.created_at < p2.as_of" in mysql_bucket6
    assert "JSON_TYPE(JSON_EXTRACT(l_all.other, '$.usage_facts')) = 'OBJECT'" in mysql_bucket6

    # [P1-15] MySQL params CTEs use timezone-independent TIMESTAMPDIFF (never UNIX_TIMESTAMP(UTC_DATE())).
    assert "UNIX_TIMESTAMP(UTC_DATE" not in mysql_section
    assert "UNIX_TIMESTAMP(DATE_SUB(UTC_DATE" not in mysql_section
    assert mysql_section.count("TIMESTAMPDIFF(SECOND, '1970-01-01 00:00:00', DATE_SUB(UTC_DATE(), INTERVAL 1 DAY))") == 3
    assert mysql_section.count("TIMESTAMPDIFF(SECOND, '1970-01-01 00:00:00', UTC_DATE())") == 3

    # [P1-16] MySQL guards JSON null -> 'null', ARRAY for use_channel, OBJECT for usage_facts/stream_status,
    # and PG guards usage_facts = 'object' and quota_saturation <> 'null'.
    assert "JSON_TYPE(JSON_EXTRACT(l.other, '$.admin_info.use_channel')) = 'ARRAY'" in mysql_section
    assert "JSON_TYPE(JSON_EXTRACT(pl.other, '$.admin_info.use_channel')) = 'ARRAY'" in mysql_section
    assert "JSON_TYPE(JSON_EXTRACT(l.other, '$.stream_status')) = 'OBJECT'" in mysql_section
    assert "JSON_TYPE(JSON_EXTRACT(pl.other, '$.stream_status')) = 'OBJECT'" in mysql_section
    assert "JSON_TYPE(JSON_EXTRACT(pl.other, '$.admin_info.quota_saturation')) <> 'NULL'" in mysql_section
    assert "JSON_TYPE(JSON_EXTRACT(t.private_data, '$.billing_context.tiered_snapshot.usage_facts')) = 'OBJECT'" in mysql_section
    assert "jsonb_typeof(pl.other_json #> '{admin_info,quota_saturation}') <> 'null'" in pg_section
    assert "jsonb_typeof(meta #> '{usage_facts}') = 'object'" in pg_section


def test_import_channels_clears_stale_skip_balance_sync_on_primary_promotion() -> None:
    """[P2-33] Primary balance channels explicitly set skip_balance_sync=False to clear stale true on promotion."""
    source_text = (Path(__file__).resolve().parent / "import_channels.py").read_text(encoding="utf-8")
    assert "subchannels_by_tag" not in source_text

    ssot = make_minimal_ssot()
    ssot["models"]["qwen-flash"] = {
        "visibility": "public_plaza",
        "topology": "relay",
        "modality": "text",
        "legacy_lf_names": ["lf/qwen-flash"],
    }
    ssot["channels"] = [
        {
            "name": "promoted-primary",
            "provider_code": "p1",
            "type": 1,
            "base_url": "https://api.example.com/v1",
            "tag": "p1",
            "group": "default,authorized,internal",
            "cost_multiplier": 0.45,
            "weight": 100,
            "is_primary_balance_channel": True,
            "remark": "promoted",
            "models": ["qwen-max"],
        },
        {
            "name": "demoted-secondary",
            "provider_code": "p1",
            "type": 1,
            "base_url": "https://api.example.com/v1",
            "tag": "p1",
            "group": "default,authorized,internal",
            "cost_multiplier": 0.60,
            "weight": 100,
            "is_primary_balance_channel": False,
            "remark": "secondary",
            "models": ["qwen-flash"],
        },
    ]
    plans = ic.build_and_validate_channel_plans(ssot)
    by_name = {p.name: p for p in plans}
    assert by_name["promoted-primary"].settings.get("skip_balance_sync") is False
    assert by_name["demoted-secondary"].settings.get("skip_balance_sync") is True

    # Simulate PUT update where promoted-primary previously had stale skip_balance_sync=True on server
    captured_puts: dict[str, dict[str, Any]] = {}

    def mock_transport(method: str, url: str, headers: dict[str, str], body: bytes | None) -> tuple[int, bytes]:
        parsed = json.loads(body.decode("utf-8")) if body else None
        if method == "GET" and "/api/channel/?" in url:
            return 200, json.dumps(
                {
                    "success": True,
                    "data": {
                        "total": 2,
                        "items": [
                            {"id": 10, "name": "promoted-primary", "status": 1, "settings": json.dumps({"skip_balance_sync": True})},
                            {"id": 11, "name": "demoted-secondary", "status": 1, "settings": json.dumps({"skip_balance_sync": False})},
                        ],
                    },
                }
            ).encode()
        if method == "PUT" and url.endswith("/api/channel/"):
            assert parsed is not None
            captured_puts[parsed["name"]] = json.loads(parsed["settings"])
            return 200, json.dumps({"success": True, "data": parsed}).encode()
        raise AssertionError(f"unexpected {method} {url}")

    client = ic.NewAPIChannelClient("https://gw.example.com", "sk-admin", transport=mock_transport)
    ic.apply_channel_plans(plans, client, dry_run=False)
    assert captured_puts["promoted-primary"]["skip_balance_sync"] is False
    assert captured_puts["demoted-secondary"]["skip_balance_sync"] is True


def test_sync_pricing_hailuo_extracts_input_media_from_pg_tiers_and_modality_prices() -> None:
    """[P2-33] MiniMax-H3 hailuo plugin extracts input_image_price & input_video_per_second from PG pricing_tiers / modality_prices."""
    model_meta = {
        "visibility": "public_plaza",
        "topology": "task_plugin",
        "modality": "video",
        "task_plugins": ["hailuo", "qihu360-media"],
        "resolutions": ["768P", "2K"],
    }

    # Case 1: extracted from PG modality_prices
    entry_mod = {
        "currency": "CNY",
        "pricing_unit": "video_second",
        "pricing_tiers": {
            "768P": {"platform_cny_per_sec": 0.4},
            "2K": {"platform_cny_per_sec": 0.8},
        },
        "modality_prices": {
            "input_image_price": 0.05,
            "input_video_per_second": 0.10,
        },
    }
    expr_mod = sp.build_task_plugin_expression("MiniMax-H3", "hailuo", model_meta, entry_mod, "CNY", Decimal("7.3"))
    assert 'u("input_images")' in expr_mod
    assert 'u("input_video_seconds")' in expr_mod
    assert 'tier("768P",' in expr_mod
    assert 'tier("2K",' in expr_mod

    # Case 2: extracted from PG pricing_tiers (both top-level keys and per-band keys) without polluting resolution_prices
    entry_tiers = {
        "currency": "CNY",
        "pricing_unit": "video_second",
        "pricing_tiers": {
            "768P": {"platform_cny_per_sec": 0.4, "input_image_price": 0.05},
            "2K": {"platform_cny_per_sec": 0.8},
            "input_video_per_second": 0.12,
        },
    }
    adapted = sp._adapt_pg_price_entry("MiniMax-H3", model_meta, entry_tiers)
    assert set(adapted["resolution_prices"].keys()) == {"768P", "2K"}
    assert adapted["input_image_price"] == 0.05
    assert adapted["input_video_per_second"] == 0.12
    expr_tiers = sp.build_task_plugin_expression("MiniMax-H3", "hailuo", model_meta, entry_tiers, "CNY", Decimal("7.3"))
    assert 'u("input_images")' in expr_tiers
    assert 'u("input_video_seconds")' in expr_tiers


def test_p2_27_resolution_sort_fail_on_issues_fx_rate_and_single_channel_skip_balance(
    tmp_path: Path, capsys: pytest.CaptureFixture[str], monkeypatch: pytest.MonkeyPatch
) -> None:
    """[P2-27] Regression tests for ascending resolution fallback, --fail-on-issues, --fx-rate validation, and single-channel skip_balance_sync."""
    # 1. Reversed / PG-JSONB key order sorts ascending so fallback branch is ALWAYS the highest resolution.
    h3_expr = sp._build_resolution_video_expr(
        {"resolution_prices": {"2K": "1.46", "768P": "0.73"}},
        "CNY",
        Decimal("7.3"),
        "MiniMax-H3",
        allowed_resolutions=["768P", "2K"],
    )
    assert h3_expr == 'u("resolution") == "768P" ? tier("768P", u("seconds") * 0.1) : tier("2K", u("seconds") * 0.2)'

    wan_expr = sp._build_resolution_video_expr(
        {"resolution_prices": {"1080P": "2.19", "480P": "0.73", "720P": "1.46"}},
        "CNY",
        Decimal("7.3"),
        "wan3.0-video",
        allowed_resolutions=["480P", "720P", "1080P"],
    )
    assert wan_expr == (
        'u("resolution") == "480P" ? tier("480P", u("seconds") * 0.1) : '
        'u("resolution") == "720P" ? tier("720P", u("seconds") * 0.2) : '
        'tier("1080P", u("seconds") * 0.3)'
    )

    # Doubao Seedance also sorts ascending regardless of input order.
    sd_expr = sp.build_task_plugin_expression(
        "doubao-seedance-1.0-pro",
        "doubao",
        {"modality": "video", "resolutions": ["480p", "720p", "1080p"], "doubao_has_video_input": False},
        {"resolution_token_prices_per_1m": {"1080P": "109.5", "480P": "36.5", "720P": "73.0"}},
        "CNY",
        Decimal("7.3"),
    )
    assert sd_expr.endswith(': tier("1080p", u("tokens") * 15 / 1000000)')

    # 2. Invalid --fx-rate fails cleanly with argparse error (exit 2), not uncaught InvalidOperation.
    for bad_fx in ("not-a-number", "NaN", "inf", "0", "-7.3"):
        with pytest.raises(SystemExit) as exc_info:
            sp.build_arg_parser().parse_args(["--fx-rate", bad_fx])
        assert exc_info.value.code == 2
        capsys.readouterr()

    # 3. --fail-on-issues returns exit code 1 when issues are reported, 0 when empty, and errors without server credentials.
    ssot = ic.load_ssot(SSOT_PATH)
    snap_path = tmp_path / "snap.json"
    snap_path.write_text(json.dumps({"currency": "CNY", "models": {"qwen-max": {"pricing_unit": "token", "input_per_1m": "7.3", "output_per_1m": "29.2"}}}), encoding="utf-8")

    rc_no_client = sp.main(["--ssot", str(SSOT_PATH), "--pricing-json", str(snap_path), "--model", "qwen-max", "--dry-run", "--fail-on-issues"])
    assert rc_no_client == 1
    assert "--fail-on-issues requires" in capsys.readouterr().err

    issue_response_holder = {"issues": [{"model_name": "qwen-max", "issue": "stale"}]}

    def fake_request(self: Any, method: str, url: str, headers: dict[str, str], body: bytes | None = None) -> tuple[int, bytes]:
        if method == "GET" and url.endswith("/api/option/model_pricing"):
            return 200, json.dumps({"success": True, "data": {"empty_version": "v0", "entries": []}}).encode()
        if method == "GET" and url.endswith("/api/option/model_pricing/issues"):
            return 200, json.dumps({"success": True, "data": issue_response_holder["issues"]}).encode()
        raise AssertionError(f"unexpected {method} {url}")

    monkeypatch.setattr(sp.HTTPTransport, "request", fake_request)
    rc_with_issues = sp.main(
        [
            "--ssot", str(SSOT_PATH),
            "--pricing-json", str(snap_path),
            "--model", "qwen-max",
            "--base-url", "https://gw.example.com",
            "--root-token", "sk-test-root-pat",
            "--dry-run",
            "--fail-on-issues",
        ]
    )
    assert rc_with_issues == 1
    out_with_issues = capsys.readouterr()
    assert json.loads(out_with_issues.out)["pricing_issues_count"] == 1
    assert "ERROR: pricing health check reported 1 issue(s)" in out_with_issues.err

    issue_response_holder["issues"] = []
    rc_clean = sp.main(
        [
            "--ssot", str(SSOT_PATH),
            "--pricing-json", str(snap_path),
            "--model", "qwen-max",
            "--base-url", "https://gw.example.com",
            "--root-token", "sk-test-root-pat",
            "--dry-run",
            "--fail-on-issues",
        ]
    )
    assert rc_clean == 0
    assert json.loads(capsys.readouterr().out)["pricing_issues_count"] == 0

    # 4. Single-channel provider with explicit is_primary_balance_channel=False sets skip_balance_sync=True.
    min_ssot = make_minimal_ssot()
    min_ssot["channels"][0]["is_primary_balance_channel"] = False
    plans = ic.build_and_validate_channel_plans(min_ssot)
    assert len(plans) == 1
    assert plans[0].settings.get("skip_balance_sync") is True


def test_p1_12_p2_13_p2_16_reconcile_sql_and_migration_regressions() -> None:
    """[P1-12, P2-13, P2-16] Regression tests for PG ::jsonb CASE guards, MySQL 72h+ lifecycle Bucket 6/7,
    stream_status end_reason parity, ascending relay image quality_prices sort, and multi-channel all-False skip_balance_sync."""
    sql = RECONCILE_SQL_PATH.read_text(encoding="utf-8")

    # 1. [P1-12] Every PG `column::jsonb` cast (including `l_all.other::jsonb`) MUST sit inside a CASE `THEN` branch
    # so PostgreSQL predicate reordering can never evaluate `''::jsonb` (`22P02`).
    for line_no, line in enumerate(sql.splitlines(), 1):
        stripped = line.strip()
        if stripped.startswith("--"):
            continue
        if re.search(r"\b(?:l|l_all|c|t)\.[a-z_]+::jsonb", stripped):
            assert stripped.startswith("THEN "), (
                f"reconcile_cost.sql:{line_no} has unguarded PG column::jsonb cast outside CASE THEN: {stripped}"
            )

    # 2. [P2-13] MySQL Section 4 Buckets 6 & 7 use the task lifecycle and an exclusive cutoff,
    # MySQL Bucket 6 computes full-lifecycle net_quota via COALESCE(lifecycle.net_quota, td.net_quota),
    # and PG Section 1 + MySQL Relay check end_reason NOT IN ('', 'done', 'eof', 'handler_stop').
    assert "86400" not in sql
    pg_section, mysql_and_rest = sql.split("SECTION 4 (MySQL", 1)
    mysql_section = mysql_and_rest.split("SECTION 5 (SQLite", 1)[0]

    pg_sec1 = pg_section.split("SECTION 2 (PostgreSQL)", 1)[0]
    assert "NOT IN ('', 'done', 'eof', 'handler_stop')" in pg_sec1

    mysql_relay = mysql_section.split("MySQL 8.0+ Task Deduplicated Reconciliation", 1)[0]
    assert "NOT IN ('', 'done', 'eof', 'handler_stop')" in mysql_relay

    mysql_bucket6 = mysql_section.split("Bucket 6:", 1)[1].split("Bucket 7:", 1)[0]
    mysql_bucket7 = mysql_section.split("Bucket 7:", 1)[1]
    assert "COALESCE(lifecycle.net_quota, td.net_quota) AS affected_quota" in mysql_bucket6
    for bucket in (mysql_bucket6, mysql_bucket7):
        assert "COALESCE(NULLIF(origin.submit_time, 0), NULLIF(origin.created_at, 0), p2.start_ts) - 60" in bucket
        assert "l_all.created_at < p2.as_of" in bucket

    # 3. [P2-16a] sync_pricing.build_relay_expression sorts quality_prices ascending by (price, tier_name)
    # so the highest-priced tier is always the fallback `else` branch.
    relay_img_expr = sp.build_relay_expression(
        "demo-relay-image",
        {"modality": "image"},
        {
            "pricing_unit": "image",
            "quality_prices": {
                "4K": "1.46",
                "1K": "0.365",
                "2K": "0.73",
            },
        },
        "CNY",
        Decimal("7.3"),
    )
    assert relay_img_expr == (
        '(param("quality") == "1K" ? tier("1K", fixed(0.05)) : '
        'param("quality") == "2K" ? tier("2K", fixed(0.1)) : '
        'tier("4K", fixed(0.2))) * image_count'
    )

    tie_relay_img_expr = sp.build_relay_expression(
        "demo-relay-image-tie",
        {"modality": "image"},
        {
            "pricing_unit": "image",
            "quality_prices": {
                "z_tier": "0.73",
                "low": "0.365",
                "a_tier": "0.73",
            },
        },
        "CNY",
        Decimal("7.3"),
    )
    assert tie_relay_img_expr == (
        '(param("quality") == "low" ? tier("low", fixed(0.05)) : '
        'param("quality") == "a_tier" ? tier("a_tier", fixed(0.1)) : '
        'tier("z_tier", fixed(0.1))) * image_count'
    )

    # 4. [P2-16b] Multi-channel provider where ALL sub-channels explicitly set is_primary_balance_channel=False
    # preserves skip_balance_sync=True on ALL sub-channels; omitted None defaults group_plans[0] to False.
    multi_false_ssot = make_minimal_ssot()
    multi_false_ssot["models"]["qwen-flash"] = {
        "visibility": "public_plaza",
        "topology": "relay",
        "modality": "text",
        "legacy_lf_names": ["lf/qwen-flash"],
    }
    multi_false_ssot["channels"] = [
        {
            "name": "no-balance-sub1",
            "provider_code": "p_nobal",
            "type": 1,
            "base_url": "https://api.example.com/v1",
            "tag": "p_nobal",
            "group": "default,authorized,internal",
            "cost_multiplier": 0.45,
            "weight": 100,
            "is_primary_balance_channel": False,
            "remark": "sub1",
            "models": ["qwen-max"],
        },
        {
            "name": "no-balance-sub2",
            "provider_code": "p_nobal",
            "type": 1,
            "base_url": "https://api.example.com/v1",
            "tag": "p_nobal",
            "group": "default,authorized,internal",
            "cost_multiplier": 0.60,
            "weight": 100,
            "is_primary_balance_channel": False,
            "remark": "sub2",
            "models": ["qwen-flash"],
        },
    ]
    nobal_secrets = {"p_nobal": ic.ProviderSecret(api_key="sk-test-nobal-shared-key")}
    nobal_plans = ic.build_and_validate_channel_plans(multi_false_ssot, nobal_secrets, require_secrets=True)
    assert len(nobal_plans) == 2
    assert all(p.is_primary_balance_channel is False for p in nobal_plans)
    assert all(p.settings.get("skip_balance_sync") is True for p in nobal_plans)

    # Omitted is_primary_balance_channel (None) on multi-channel provider defaults first sub-channel to primary.
    multi_omitted_ssot = copy.deepcopy(multi_false_ssot)
    for ch_cfg in multi_omitted_ssot["channels"]:
        ch_cfg.pop("is_primary_balance_channel", None)
    omitted_plans = ic.build_and_validate_channel_plans(multi_omitted_ssot, nobal_secrets, require_secrets=True)
    assert omitted_plans[0].is_primary_balance_channel is True
    assert omitted_plans[0].settings.get("skip_balance_sync") is False
    assert omitted_plans[1].is_primary_balance_channel is False
    assert omitted_plans[1].settings.get("skip_balance_sync") is True


@pytest.mark.parametrize("dialect", ["PostgreSQL", "MySQL"])
def test_reconcile_task_facts_and_tier_belong_to_one_event(dialect: str) -> None:
    """Run both reports' classification and projection on normalized event rows."""
    sql = RECONCILE_SQL_PATH.read_text(encoding="utf-8")
    marker = "SECTION 2 (PostgreSQL)" if dialect == "PostgreSQL" else "MySQL 8.0+ Task Deduplicated"
    report = sql.split(marker, 1)[1]
    selection = report[report.index("classified AS ("):report.index("\nSELECT\n  tr.channel_id,")]
    # SQLite JSON1 uses JSON text for these already normalized objects.
    selection = selection.replace("'{}'::jsonb", "'{}'").replace("JSON_LENGTH(task_facts) = 0", "task_facts = '{}'")
    selection = selection.replace("JSON_LENGTH(log_facts) = 0", "log_facts = '{}'")
    selection = selection.replace("CAST(task_facts AS JSON) = CAST(log_facts AS JSON)", "task_facts = log_facts")
    if dialect == "PostgreSQL":
        selection = selection.replace("IS DISTINCT FROM", "IS NOT")
    else:
        assert "IS DISTINCT FROM" not in selection, "MySQL 8.0+ does not support IS DISTINCT FROM"
        selection = re.sub(r"NOT \(([^()]+?) <=> ([^()]+?)\)", r"(\1 IS NOT \2)", selection)
    selection = re.sub(r"c.name AS channel_name,.*? AS channel_cost_multiplier,", "", selection, flags=re.S)
    selection = selection.replace(" LEFT JOIN channels c ON c.id = v.channel_id", "")
    submitted = '{"seconds":20}'
    completed = '{"seconds":10}'
    task = dict(
        channel_id=1, platform="test", task_pk=42, task_status="SUCCESS", log_rows=1,
        nn_models=1, nn_upstream_models=0, nn_upstream_ids=0, nn_sources=0,
        models=1, upstream_ids=0,
        upstream_models=0, origin_model="video", log_model_name="video", upstream_model=None,
        log_upstream_model=None, upstream_id=None, log_upstream_id=None, sources=0, log_source=None,
        task_source=None, submit_time=10, finish_time=19, first_ts=10, submits=1, submitted=100,
        submit_state="settled", submit_errors=0, confirmed=100, final_state="settled", final_pre=100, final_target=100,
        submit_ts=15, final_ts=20, task_quota=100, net_quota=100, last_type=2, reason=None, pre_quota=None,
        actual_quota=None, last_quota=100, consume_log_rows=1, refund_log_rows=0, submit_id=1, last_id=1,
        task_facts=completed, task_tier="high", log_facts=submitted, log_tier="low",
    )
    params = ", ".join(f":{key} AS {key}" for key in task)
    query = f"""WITH params AS (SELECT 1 AS start_ts, 30 AS end_ts), evidence AS (SELECT {params}),
        {selection} SELECT facts_source, terminal_usage_facts, matched_tier, billing_source FROM task_resolved"""
    plus = dict(pre_quota=100, actual_quota=140, last_id=2, last_quota=40, net_quota=140, consume_log_rows=2,
                final_target=140, task_quota=140, log_tier="high", log_facts=completed)
    minus = dict(plus, last_type=6, actual_quota=60, net_quota=60, consume_log_rows=1, refund_log_rows=1,
                 final_target=60, task_quota=60)
    db = sqlite3.connect(":memory:")
    try:
        for changes, source, facts, tier in [
            ({}, "zero_delta", completed, "high"),
            ({"confirmed": 0, "submitted": 0, "task_quota": 0, "final_pre": 0, "final_target": 0,
              "net_quota": 0, "last_quota": 0}, "zero_delta", completed, "high"),
            ({"final_state": None}, "unverified_submit", None, None),
            ({"task_facts": "{}"}, "unverified_submit", None, None),
            ({"task_pk": None}, "identity_unknown", None, None),
            ({"submit_state": "queued"}, "submit_queued", None, None),
            ({"submit_state": "queued", "confirmed": None, "final_state": "unconfirmed_submit_error"},
             "unconfirmed_submit_error", None, None),
            ({"submit_state": "queued", "final_state": "unconfirmed_submit_error", "final_ts": 30},
             "outside_window", None, None),
            ({"submit_state": "pending"}, "submit_pending", None, None),
            ({"submit_errors": 1}, "accounting_error", None, None),
            ({"final_state": "retained"}, "retained", None, None),
            ({"final_state": "queued"}, "final_queued", None, None),
            ({"final_state": "pending"}, "final_pending", None, None),
            ({"final_state": "funding_error"}, "funding_error", None, None),
            ({"final_state": "log_error"}, "accounting_error", None, None),
            ({"final_ts": 30}, "outside_window", None, None),
            ({"submit_ts": 30, "submit_state": "queued"}, "outside_window", None, None),
            (plus, "supplement", completed, "high"),
            (minus, "reduction", completed, "high"),
            (dict(minus, task_status="FAILURE", task_quota=0, net_quota=0, last_quota=100,
                  pre_quota=None, actual_quota=None, reason="failed", final_state=None), "failed_refunded", "{}", None),
            (dict(plus, actual_quota=None), "missing_evidence", None, None),
            (dict(plus, task_tier="low"), "write_conflict", None, None),
            (dict(plus, final_state=None, task_quota=100, task_facts=submitted, task_tier="low"),
             "historical_conflict", completed, "high"),
            ({"log_rows": 2, "upstream_ids": 1, "nn_upstream_ids": 1}, "identity_unknown", None, None),
            ({"origin_model": None}, "identity_unknown", None, None),
        ]:
            assert db.execute(query, {**task, **changes}).fetchone() == (source, facts, tier, "unknown")
        # Mixed NULL vs non-NULL billing source must be flagged as conflict.
        assert db.execute(query, {**task, "task_source": "user", "log_source": None}).fetchone() == (
            "zero_delta", completed, "high", "conflict"
        )
        assert db.execute(query, dict(task, task_source="subscription", log_source="wallet")).fetchone()[3] == "conflict"
    finally:
        db.close()


def test_reconcile_sql_cross_midnight_gating() -> None:
    """Refund-only days change the visible net without adding another task."""
    sql = RECONCILE_SQL_PATH.read_text(encoding="utf-8")
    pg_section, mysql_and_rest = sql.split("SECTION 4 (MySQL", 1)
    pg_sec2 = pg_section.split("SECTION 2 (PostgreSQL)", 1)[1].split("SECTION 3 (PostgreSQL)", 1)[0]
    mysql_task_sec = (
        mysql_and_rest.split("MySQL 8.0+ Task Deduplicated Reconciliation", 1)[1]
        .split("MySQL 8.0+ Section 3: Anomaly & Variance Buckets", 1)[0]
    )

    # 2. PG Section 2: task volume, usage facts, and exact_cost_usd gated on consume_log_rows > 0
    assert "COUNT(*) FILTER (WHERE tr.consume_log_rows > 0)" in pg_sec2
    assert "COUNT(*) FILTER (WHERE tr.consume_log_rows > 0 AND tr.task_status = 'SUCCESS')" in pg_sec2
    assert "COUNT(*) FILTER (WHERE tr.consume_log_rows > 0 AND tr.task_status = 'FAILURE')" in pg_sec2
    assert "WHEN tr.consume_log_rows > 0 AND (tr.task_status <> 'FAILURE' OR tr.net_quota > 0)" in pg_sec2
    # Ensure no ungated task_status <> 'FAILURE' remains in PG Section 2
    assert "WHEN tr.task_status <> 'FAILURE' OR tr.net_quota > 0" not in pg_sec2
    # Net revenue still sums all rows (including Day-2 refund-only Type=6 rows)
    assert "SUM(tr.net_quota)                                                             AS net_revenue_quota" in pg_sec2

    # 4. MySQL Section 4: tracks consume_log_rows and gates task volume/usage on consume_log_rows > 0
    assert "SUM(CASE WHEN tl.type = 2 THEN 1 ELSE 0 END) AS consume_log_rows" in mysql_task_sec
    assert "SUM(CASE WHEN tr.consume_log_rows > 0 THEN 1 ELSE 0 END) AS total_tasks" in mysql_task_sec
    assert "WHEN tr.consume_log_rows > 0 AND (tr.task_status <> 'FAILURE' OR tr.net_quota > 0)" in mysql_task_sec
    assert "WHEN tr.task_status <> 'FAILURE' OR tr.net_quota > 0" not in mysql_task_sec
    assert "SUM(tr.net_quota) AS net_revenue_quota" in mysql_task_sec


def test_read_only_channel_conflict_evidence():
    from audit_snapshot import channel_conflicts

    rows = [
        dict(id=1, models="X,x,Y", provider_code="source", key="fake-secret", tag="display"),
        dict(id=2, models="x", key="other\nfake-secret", provider_code="source"),
        dict(id=3, models="Y", tag="display"),
        dict(id=4, models="Y"),
    ]
    matches = channel_conflicts(rows)
    assert matches == [
        dict(channels=[1, 2], models=["X", "x"], reasons=["same_source", "same_key", "case_only"]),
        dict(channels=[1, 2], models=["x", "x"], reasons=["same_source", "same_key"]),
        dict(channels=[1, 3], models=["Y", "Y"], reasons=["same_display_group"]),
    ]
    assert not any(value in json.dumps(matches) for value in ["fake-secret", '"display"', '"source"'])
    rows[1]["key"] = json.dumps(["fake-secret", "rotated"])
    assert channel_conflicts(rows) == matches


def test_snapshot_lifecycle_cutoff_pricing_and_conflicts():
    from audit_snapshot import reconcile

    event = dict(id=1, user_id=1, channel_id=2, type=2, quota=100, created_at=70,
                 model_name="m", other=dict(is_task=True, task_id="t", billing_source="wallet"))
    change = dict(event, id=2, quota=40, created_at=500000,
                  other=dict(event["other"], pre_consumed_quota=100, actual_quota=140,
                             matched_tier="HD", usage_facts=dict(seconds=7)))
    task = dict(id=7, user_id=1, channel_id=2, task_id="t", status="SUCCESS", quota=140,
                submit_time=0, created_at=70, finish_time=499999, action="video",
                upstream_model_name="m", usage_facts=dict(seconds=7), matched_tier="HD")
    meter = dict(kind="task", row_id=7, provider="p", model="m", action="video", tier="HD",
                 quantity=7, unit="second", at=499999)
    rate = dict(provider="p", model="m", action="video", tier="HD", unit="second",
                start=1, end=500001, price="0.2", currency="CNY")
    fx = dict(currency="CNY", start=1, end=500001, usd_per_unit="0.125")
    data = dict(tasks=[task], logs=[event, change, change], meters=[meter], rates=[rate],
                fx=[fx], quota_per_unit=100, complete_from=0, complete_until=600000)
    def report():
        return reconcile(data, 500000, 500001, 510000)
    def row():
        return report()["tasks"][0]

    assert report()["visible_net_quota"] == 40
    assert report()["duplicates"] == 1
    assert row()["window_delta_quota"] == 100
    assert row()["window_log_ids"] == [2]
    assert row()["submitted_in_window"] is False
    assert row()["lifecycle_net_quota"] == 140
    assert row()["facts_source"] == "supplement"
    assert row()["usage_facts"] == {"seconds": 7}
    assert Decimal(row()["exact_cost_usd"]) == Decimal("0.175")
    assert Decimal(row()["exact_gross_margin_usd"]) == Decimal("1.225")
    cutoff = reconcile(data, 1, 500000, 500000)["tasks"][0]
    assert cutoff["facts_source"] == "unverified_submit"
    assert cutoff["log_ids"] == [1]
    assert cutoff["usage_facts"] is None and cutoff["exact_cost_usd"] is None
    earlier = reconcile(data, 1, 500000, 510000)
    assert earlier["visible_net_quota"] == 100
    assert earlier["tasks"][0]["adjusted_after_window"]
    assert earlier["cost_coverage"] == {"covered": 1, "total": 1}
    for key, value, reason in [
        ("rates", [], "missing_rate"), ("rates", [rate, rate], "overlapping_rates"),
        ("rates", [dict(rate, unit="token")], "unit_mismatch"), ("fx", [], "missing_fx"),
        ("meters", [], "missing_meter"), ("complete_until", 500000, "incomplete"),
        ("meters", [meter, meter], "ambiguous_meter"), ("complete_from", None, "incomplete"),
        ("tasks", [task, dict(task, id=42)], "identity_unknown"),
        ("tasks", [dict(task, upstream_model_name="other")], "meter_mismatch"),
    ]:
        altered = reconcile(dict(data, **{key: value}), 500000, 500001, 510000)["tasks"][0]
        assert altered["cost_reason"] == reason
        assert altered["exact_cost_usd"] is None and altered["exact_gross_margin_usd"] is None
    change.update(type=6, other=dict(change["other"], actual_quota=60))
    task.update(quota=60)
    assert row()["facts_source"] == "reduction"
    assert row()["visible_net_quota"] == -40
    assert row()["usage_facts"] == {"seconds": 7}
    task["billing_source"] = "subscription"
    assert row()["billing_source"] == "conflict"
    assert row()["exact_gross_margin_usd"] is None
    change.update(type=6, quota=100, other=dict(event["other"], reason="failed"))
    task.update(status="FAILURE", quota=0)
    assert row()["facts_source"] == "failed_refunded"
    assert row()["usage_facts"] == {}
    assert row()["exact_cost_usd"] is not None
    data["logs"] = [dict(event, other="{broken")]
    missing = reconcile(data, 1, 500000, 510000)
    assert missing["invalid_json"] == 1 and missing["visible_net_quota"] == 100
    assert missing["tasks"][0]["facts_source"] == "missing_evidence"


def test_snapshot_zero_delta_needs_confirmation_and_isolates_malformed_logs():
    from audit_snapshot import reconcile

    event = dict(id=1, user_id=1, channel_id=2, type=2, quota=100, created_at=70,
                 model_name="m", other={"task_id": "t", "is_task": True})
    task = dict(id=7, user_id=1, channel_id=2, task_id="t", status="SUCCESS", quota=100,
                submit_time=70, finish_time=80, usage_facts={"seconds": 5}, matched_tier="HD")
    bad = [{"root_info": [1]}, {"task_id": {}}, {"billing_source": []}, "{broken"]
    data = dict(tasks=[task], complete_from=0, complete_until=100,
                logs=[event] + [dict(event, id=i, other=v) for i, v in enumerate(bad, 2)])
    report = reconcile(data, 60, 90, 100)
    assert report["invalid_json"] == 4
    assert report["funding_quota"] == {"unknown": 500}
    assert report["facts_counts"] == {"unverified_submit": 1}
    task["final_billing"] = dict(state="settled", target_quota=100, pre_consumed_quota=100, updated_at=80)
    assert reconcile(data, 60, 90, 100)["facts_counts"] == {"zero_delta": 1}
    task["final_billing"]["updated_at"] = 100
    assert reconcile(data, 60, 90, 100)["facts_counts"] == {"outside_window": 1}
    task["final_billing"]["updated_at"] = 80
    task["final_billing"]["target_quota"] = 90
    assert reconcile(data, 60, 90, 100)["facts_counts"] == {"write_conflict": 1}
    task["final_billing"]["target_quota"] = 100
    task["usage_facts"] = dict(image_count=2, images_up_to_1_5k=2)
    assert reconcile(data, 60, 90, 100)["facts_counts"] == {"ambiguous_images": 1}


def test_snapshot_damaged_refund_blocks_margin_and_counts_unassigned():
    from audit_snapshot import reconcile

    dims = dict(provider="p", model="m", tier="HD", unit="second", action="video")
    event = dict(id=1, type=2, quota=100, created_at=70, user_id=1, channel_id=2,
                 model_name="m", other=dict(is_task=True, task_id="t", billing_source="wallet"))
    task = dict(id=7, task_id="t", user_id=1, channel_id=2, submit_time=70, finish_time=80,
                status="SUCCESS", action="video", matched_tier="HD", quota=100, usage_facts=dict(seconds=5),
                final_billing=dict(state="settled", target_quota=100, pre_consumed_quota=100, updated_at=80))
    data = dict(tasks=[task], logs=[event], complete_from=0, complete_until=100, quota_per_unit=100,
                meters=[dict(dims, kind="task", row_id=7, at=80, quantity=5)],
                rates=[dict(dims, start=1, end=100, currency="USD", price="0.1")])
    assert reconcile(data, 60, 90, 100)["tasks"][0]["exact_gross_margin_usd"] == "0.5"
    damaged = dict(event, id=2, type=6, created_at=82, other=dict(event["other"], reason="refund", root_info=[]))
    data["logs"].append(damaged)
    report = reconcile(data, 60, 90, 100)
    row = report["tasks"][0]
    assert row["facts_source"] == "invalid_evidence"
    assert row["lifecycle_net_quota"] == report["visible_net_quota"] == 0
    assert row["log_ids"] == [1, 2]
    assert row["exact_cost_usd"] is None and row["exact_gross_margin_usd"] is None
    assert report["invalid_json"] == 1
    assert report["cost_coverage"] == dict(covered=0, total=1)
    assert report["visible_abs_quota_coverage"] == dict(covered=0, total=200)
    assert reconcile(data, 60, 81, 100)["tasks"][0]["exact_gross_margin_usd"] is None
    assert reconcile(data, 60, 81, 81)["tasks"][0]["exact_gross_margin_usd"] == "0.5"

    data["logs"] = [event, dict(event, id=3, quota=900, other="{broken"),
                    dict(event, id=4, quota=300, other=dict(is_task=True))]
    report = reconcile(data, 60, 90, 100)
    assert report["visible_net_quota"] == 1300 and report["unassigned_net_quota"] == 1200
    assert report["cost_coverage"] == dict(covered=1, total=3)
    assert report["visible_log_coverage"] == dict(covered=1, total=3)
    assert report["visible_abs_quota_coverage"] == dict(covered=100, total=1300)
    assert report["cost_reasons"] == dict(invalid_evidence=1, missing_task_id=1)
    assert report["margin_coverage"] == dict(covered=1, total=3)
    assert "{broken" not in json.dumps(report)


def test_snapshot_review_states_do_not_imply_conflicting_writes():
    from audit_snapshot import reconcile

    event = dict(id=1, type=2, quota=100, created_at=70, user_id=1, channel_id=2,
                 model_name="m", other=dict(is_task=True, task_id="t"))
    task = dict(id=7, task_id="t", user_id=1, channel_id=2, submit_time=70, finish_time=80,
                status="SUCCESS", quota=100, matched_tier="HD", usage_facts=dict(seconds=5))
    for key, state, expected in [
        ("submit_billing", "queued", "submit_queued"),
        ("submit_billing", "pending", "submit_pending"),
        ("submit_billing", "funding_error", "submit_funding_error"),
        ("submit_billing", "token_error", "submit_token_error"),
        ("final_billing", "queued", "final_queued"),
        ("final_billing", "pending", "final_pending"),
        ("final_billing", "funding_error", "funding_error"),
        ("final_billing", "retained", "retained"),
        ("final_billing", "unconfirmed_submit_error", "unconfirmed_submit_error"),
        ("final_billing", "token+log_error", "accounting_error"),
    ]:
        data = dict(tasks=[dict(task, **{key: dict(state=state, updated_at=80)})], logs=[event],
                    complete_from=0, complete_until=100)
        row = reconcile(data, 60, 90, 100)["tasks"][0]
        assert row["facts_source"] == row["cost_reason"] == expected
        assert row["exact_cost_usd"] is None and row["exact_gross_margin_usd"] is None
        data["tasks"][0][key]["updated_at"] = 100
        assert reconcile(data, 60, 90, 100)["facts_counts"] == {"outside_window": 1}


def test_snapshot_invalid_billing_markers_never_confirm_cost():
    from audit_snapshot import reconcile

    task = dict(id=7, task_id="t", user_id=1, channel_id=2, submit_time=70, finish_time=80,
                status="SUCCESS", quota=1, matched_tier="HD", usage_facts=dict(seconds=5))
    event = dict(id=1, type=2, quota=1, created_at=70, user_id=1, channel_id=2,
                 model_name="m", other=dict(is_task=True, task_id="t"))
    final = dict(state="settled", target_quota=1, pre_consumed_quota=1, updated_at=80)
    for submit, marker in [
        ([], final), (None, dict(final, target_quota=True)), (None, dict(final, updated_at="80")),
        (dict(state="settled", confirmed_quota=True), final), (None, dict(final, state=[])),
    ]:
        data = dict(tasks=[dict(task, submit_billing=submit, final_billing=marker)], logs=[event],
                    complete_from=0, complete_until=100)
        assert reconcile(data, 60, 90, 100)["facts_counts"] == {"invalid_evidence": 1}


def test_snapshot_queued_submission_does_not_mask_final_failure():
    from audit_snapshot import reconcile

    task = dict(id=7, task_id="t", user_id=1, channel_id=2, submit_time=70, finish_time=80,
                status="SUCCESS", quota=1, submit_billing=dict(state="queued", updated_at=70),
                final_billing=dict(state="unconfirmed_submit_error", updated_at=80))
    data = dict(tasks=[task], logs=[], complete_from=0, complete_until=100)
    row = reconcile(data, 60, 90, 100)["tasks"][0]
    assert row["facts_source"] == row["cost_reason"] == "unconfirmed_submit_error"
    assert row["submit_state"] == "queued"
    assert row["exact_cost_usd"] is None and row["exact_gross_margin_usd"] is None
    outside = reconcile(data, 60, 80, 80)["tasks"][0]
    assert outside["facts_source"] == "outside_window" and outside["submit_state"] is None


def test_snapshot_token_quantities_and_damaged_task_isolation():
    from audit_snapshot import reconcile

    dims = dict(provider="p", model="m", tier="omni", action="video", unit="video_tokens")
    facts = dict(input_tokens=20, output_tokens=0, video_tokens=1000)
    task = dict(id=7, task_id="ok", user_id=1, channel_id=2, submit_time=70, finish_time=80,
                status="SUCCESS", quota=100, action="video", matched_tier="omni",
                usage_facts=dict(facts, ignored="private-marker"), billing_source="wallet",
                final_billing=dict(state="settled", target_quota=100, pre_consumed_quota=100, updated_at=80))
    event = dict(id=1, type=2, quota=100, created_at=70, user_id=1, channel_id=2,
                 model_name="m", other=dict(is_task=True, task_id="ok"))
    data = dict(tasks=[task], logs=[event], complete_from=0, complete_until=100, quota_per_unit=100,
                meters=[dict(dims, kind="task", row_id=7, at=80, quantity=1000)],
                rates=[dict(dims, start=1, end=100, currency="USD", price="0.0005")])
    row = reconcile(data, 60, 90, 100)["tasks"][0]
    assert row["facts_source"] == "zero_delta" and row["usage_facts"] == facts
    assert Decimal(row["exact_cost_usd"]) == Decimal("0.5")
    for bad in [True, -1, "20", None, float("inf")]:
        broken = dict(task, usage_facts=dict(facts, input_tokens=bad))
        result = reconcile(dict(data, tasks=[broken]), 60, 90, 100)
        assert result["facts_counts"] == {"invalid_usage": 1}
        assert result["cost_coverage"] == dict(covered=0, total=1)

    broken_fields = [dict(billing_source=["private-marker"]), dict(origin_model_name={"key": "private-marker"}),
                     dict(upstream_model_name=[]), dict(upstream_task_id={}), dict(submit_time="70"),
                     dict(finish_time=False), dict(quota={}), dict(action=[]), dict(status={})]
    for i, fields in enumerate(broken_fields, start=2):
        tid = f"bad-{i}"
        data["tasks"].append(dict(task, id=10+i, task_id=tid, **fields))
        data["logs"].append(dict(event, id=i, other=dict(is_task=True, task_id=tid)))
    report = reconcile(data, 60, 90, 100)
    count = len(broken_fields)
    assert report["invalid_json"] == count
    assert report["facts_counts"] == {"zero_delta": 1, "invalid_evidence": count}
    assert report["funding_quota"] == {"wallet": 100, "unknown": count * 100}
    assert report["visible_net_quota"] == (count + 1) * 100
    assert report["cost_coverage"] == dict(covered=1, total=count + 1)
    assert "private-marker" not in json.dumps(report)
    data["logs"][0] = dict(event, model_name={"bad": "private-marker"})
    report = reconcile(data, 60, 90, 100)
    assert report["facts_counts"] == {"invalid_evidence": count + 1}
    assert report["visible_net_quota"] == (count + 1) * 100


# ---------------------------------------------------------------------------
# Model & Vendor Metadata Sync Tests (sync_metadata.py + model_metadata.yaml)
# ---------------------------------------------------------------------------


def make_synthetic_upstream_catalog(ssot: dict[str, Any], overlay: dict[str, Any]) -> dict[str, dict[str, Any]]:
    """Build deterministic offline upstream models.json covering exact + alias models."""
    custom_models = set(overlay.get("custom_models") or {})
    upstream_aliases = overlay.get("upstream_aliases") or {}
    vendor_by_prefix = [
        ("gpt-", ("OpenAI", "OpenAI")),
        ("claude-", ("Anthropic", "Claude.Color")),
        ("gemini-", ("Google", "Gemini.Color")),
        ("doubao-", ("Volcengine Ark Coding Plan", "Doubao.Color")),
        ("happyhorse-", ("Alibaba Token Plan", "Qwen.Color")),
        ("qwen", ("Alibaba (China)", "Qwen.Color")),
        ("MiniMax-", ("MiniMax (minimax.io)", "Minimax.Color")),
        ("minimax-", ("MiniMax (minimax.io)", "Minimax.Color")),
        ("deepseek-", ("DeepSeek", "DeepSeek.Color")),
        ("glm-", ("Z.AI", "Zhipu.Color")),
        ("kimi-", ("Moonshot AI", "Kimi.Color")),
        ("mimo-", ("Xiaomi", "XiaomiMiMo")),
    ]
    catalog: dict[str, dict[str, Any]] = {}
    for model_name in sorted(ssot["models"]):
        if model_name in custom_models:
            continue
        alias_cfg = upstream_aliases.get(model_name)
        up_name = alias_cfg["upstream"] if isinstance(alias_cfg, dict) else (alias_cfg or model_name)
        vendor_name, icon = "OpenAI", "OpenAI"
        for prefix, pair in vendor_by_prefix:
            if up_name.startswith(prefix) or model_name.startswith(prefix):
                vendor_name, icon = pair
                break
        catalog[up_name] = {
            "model_name": up_name,
            "vendor_name": vendor_name,
            "icon": icon,
            "description": f"Upstream description for {up_name}",
            "tags": "文本,多模态",
            "endpoints": None,
            "status": 1,
            "name_rule": 0,
        }
    return catalog


def test_metadata_overlay_100_percent_coverage_and_verified_icons() -> None:
    ssot = ic.load_ssot(SSOT_PATH)
    overlay = sm.load_metadata_overlay(METADATA_OVERLAY_PATH)
    upstream = make_synthetic_upstream_catalog(ssot, overlay)

    vendor_plans, model_plans, vendor_aliases = sm.build_metadata_plans(ssot, overlay, upstream)
    assert len(model_plans) == len(ssot["models"]) == 138
    assert len(vendor_plans) == 16

    by_name = {p.model_name: p for p in model_plans}
    # Alias resolution + vendor normalization + icon overrides
    assert by_name["claude-opus-4.6"].source == "upstream_alias"
    assert by_name["claude-opus-4.6"].upstream_name == "claude-opus-4-6"
    assert by_name["claude-opus-4.6"].vendor == "Anthropic"
    assert by_name["minimax-m4"].upstream_name == "MiniMax-M4"
    assert by_name["minimax-m4"].vendor == "MiniMax"
    assert by_name["qwen-long"].vendor == "Alibaba"
    assert by_name["doubao-seed-2.1-pro"].vendor == "Volcengine"
    assert by_name["glm-5.4"].vendor == "Zhipu"
    assert by_name["kimi-k3"].vendor == "Moonshot"
    # Custom models & visibility -> status derivation
    assert by_name["wan3.0-video"].source == "custom"
    assert by_name["wan3.0-video"].icon == "Wan"
    assert by_name["wan3.0-video"].vendor == "Alibaba"
    assert by_name["wan3.0-video"].status == 1
    assert by_name["wan2.7-videoedit"].status == 0  # internal_only -> hidden on plaza
    assert "Alibaba Token Plan" in vendor_aliases

    # Every icon in vendors + all 132 models must exist in LobeHub toc.json or CUSTOM_ICONS
    if LOBE_TOC_PATH.exists():
        icon_errors = sm.validate_icons_against_toc(vendor_plans, model_plans, LOBE_TOC_PATH)
        assert icon_errors == []

        # Guard catches invalid icon names and unsupported variants (e.g. OpenAI.Color)
        bad_errors = sm.validate_icons_against_toc(
            [sm.VendorPlan(name="Bad", icon="OpenAI.Color")],
            [
                sm.ModelMetadataPlan(
                    model_name="bad-model",
                    vendor="Bad",
                    icon="DefinitelyNotAnIcon",
                    description="desc",
                    tags="",
                    status=1,
                )
            ],
            LOBE_TOC_PATH,
        )
        assert len(bad_errors) == 2


def test_metadata_plan_fail_fast_gates() -> None:
    ssot = ic.load_ssot(SSOT_PATH)
    overlay = sm.load_metadata_overlay(METADATA_OVERLAY_PATH)
    upstream = make_synthetic_upstream_catalog(ssot, overlay)

    # 1. Missing model fails 100% coverage gate
    missing_up = dict(upstream)
    missing_up.pop("gpt-6-sol")
    with pytest.raises(ic.ValidationError, match="100% coverage gate failed"):
        sm.build_metadata_plans(ssot, overlay, missing_up)

    # 2. Orphan entry in custom_models fails fast
    bad_overlay = copy.deepcopy(overlay)
    bad_overlay["custom_models"]["non-existent-ssot-model"] = {
        "vendor": "OpenAI",
        "icon": "OpenAI",
        "description": "Orphan",
    }
    with pytest.raises(ic.ValidationError, match="not in SSOT"):
        sm.build_metadata_plans(ssot, bad_overlay, upstream)


class FakeMetadataServer:
    """In-memory mock of new-api `/api/vendors/*` and `/api/models/*` endpoints."""

    def __init__(self, *, support_unused_endpoint: bool = True) -> None:
        self.support_unused_endpoint = support_unused_endpoint
        self.next_vendor_id = 10
        self.next_model_id = 100
        self.vendors: dict[int, dict[str, Any]] = {}
        self.models: dict[int, dict[str, Any]] = {}
        self.delete_payloads: list[dict[str, Any]] = []
        self.writes: list[tuple[str, str]] = []

    def add_vendor(self, name: str, icon: str = "", description: str = "") -> int:
        vid = self.next_vendor_id
        self.next_vendor_id += 1
        self.vendors[vid] = {"id": vid, "name": name, "icon": icon, "description": description, "status": 1, "version": f"v{vid}"}
        return vid

    def add_model(
        self,
        model_name: str,
        *,
        vendor_id: int = 0,
        icon: str = "",
        description: str = "",
        tags: str = "",
        endpoints: str = "",
        status: int = 1,
        sync_official: int = 1,
        name_rule: int = 0,
        configured_channel_count: int = 0,
    ) -> int:
        mid = self.next_model_id
        self.next_model_id += 1
        self.models[mid] = {
            "id": mid,
            "model_name": model_name,
            "vendor_id": vendor_id,
            "icon": icon,
            "description": description,
            "tags": tags,
            "endpoints": endpoints,
            "status": status,
            "sync_official": sync_official,
            "name_rule": name_rule,
            "configured_channel_count": configured_channel_count,
        }
        return mid

    def _vendor_model_count(self, vid: int) -> int:
        return sum(1 for m in self.models.values() if m["vendor_id"] == vid)

    def __call__(self, method: str, url: str, headers: dict[str, str], body: bytes | None) -> tuple[int, bytes]:
        parsed = ic.urllib.parse.urlparse(url)
        path = parsed.path
        query = ic.urllib.parse.parse_qs(parsed.query)
        payload = json.loads(body.decode("utf-8")) if body else None
        if method != "GET":
            self.writes.append((method, path))

        if method == "GET" and path == "/api/vendors/":
            items = [dict(v, model_count=self._vendor_model_count(v["id"])) for v in self.vendors.values()]
            return 200, json.dumps({"success": True, "data": {"items": items, "total": len(items)}}).encode("utf-8")
        if method == "POST" and path == "/api/vendors/":
            if any(v["name"].casefold() == payload["name"].casefold() for v in self.vendors.values()):
                return 400, json.dumps({"success": False, "message": "vendor name already exists"}).encode("utf-8")
            vid = self.add_vendor(payload["name"], payload.get("icon", ""), payload.get("description", ""))
            return 200, json.dumps({"success": True, "data": self.vendors[vid]}).encode("utf-8")
        if method == "PUT" and path == "/api/vendors/":
            vid = int(payload["id"])
            self.vendors[vid].update(
                {
                    "name": payload.get("name", self.vendors[vid]["name"]),
                    "icon": payload.get("icon", ""),
                    "description": payload.get("description", ""),
                }
            )
            return 200, json.dumps({"success": True, "data": self.vendors[vid]}).encode("utf-8")
        if method == "DELETE" and path.startswith("/api/vendors/"):
            vid = int(path.rsplit("/", 1)[-1])
            if self._vendor_model_count(vid) > 0:
                return 409, json.dumps({"success": False, "message": "vendor referenced"}).encode("utf-8")
            self.vendors.pop(vid, None)
            return 200, json.dumps({"success": True, "data": None}).encode("utf-8")

        if method == "GET" and path == "/api/models/":
            items = list(self.models.values())
            return 200, json.dumps({"success": True, "data": {"items": items, "total": len(items)}}).encode("utf-8")
        if method == "GET" and path == "/api/models/unused":
            if not self.support_unused_endpoint:
                # Match real pre-S01 new-api behavior where Gin routes `/api/models/unused`
                # to `GET /api/models/:id` and `strconv.Atoi("unused")` returns HTTP 200 + success:false.
                return 200, json.dumps(
                    {"success": False, "message": 'strconv.Atoi: parsing "unused": invalid syntax'}
                ).encode("utf-8")
            include_locked = query.get("include_locked", ["false"])[0] == "true"
            unused_items = []
            for m in self.models.values():
                if m["name_rule"] != 0 or m["configured_channel_count"] > 0:
                    continue
                if not include_locked and m["sync_official"] == 0:
                    continue
                unused_items.append({"id": m["id"], "model_name": m["model_name"]})
            return 200, json.dumps({"success": True, "data": {"items": unused_items, "total": len(unused_items)}}).encode("utf-8")
        if method == "POST" and path == "/api/models/":
            mid = self.add_model(
                payload["model_name"],
                vendor_id=payload["vendor_id"],
                icon=payload.get("icon", ""),
                description=payload.get("description", ""),
                tags=payload.get("tags", ""),
                endpoints=payload.get("endpoints", ""),
                status=payload.get("status", 1),
                sync_official=payload.get("sync_official", 1),
                name_rule=payload.get("name_rule", 0),
                configured_channel_count=1,
            )
            return 200, json.dumps({"success": True, "data": self.models[mid]}).encode("utf-8")
        if method == "PUT" and path == "/api/models/":
            mid = int(payload["id"])
            self.models[mid].update(
                {
                    "vendor_id": payload["vendor_id"],
                    "icon": payload.get("icon", ""),
                    "description": payload.get("description", ""),
                    "tags": payload.get("tags", ""),
                    "endpoints": payload.get("endpoints", ""),
                    "status": payload.get("status", 1),
                }
            )
            return 200, json.dumps({"success": True, "data": self.models[mid]}).encode("utf-8")
        if method == "POST" and path == "/api/models/delete":
            self.delete_payloads.append(payload)
            ids = payload["model_ids"]
            assert payload["remove_from_channels"] is False
            assert payload["remove_pricing"] is False
            for mid in ids:
                self.models.pop(mid, None)
            return 200, json.dumps({"success": True, "data": {"deleted_count": len(ids), "updated_channels": 0}}).encode("utf-8")
        return 404, json.dumps({"success": False, "message": f"unhandled {method} {path}"}).encode("utf-8")


@pytest.mark.parametrize("support_unused_endpoint", [True, False])
def test_reconcile_metadata_dry_run_apply_idempotent_and_safe_prune(support_unused_endpoint: bool) -> None:
    vendor_plans = [
        sm.VendorPlan(name="Alibaba", icon="Qwen.Color", description="Ali"),
        sm.VendorPlan(name="Anthropic", icon="Claude.Color", description="Anth"),
    ]
    model_plans = [
        sm.ModelMetadataPlan(
            model_name="wan3.0-video",
            vendor="Alibaba",
            icon="Wan",
            description="Wan 3.0 video",
            tags="视频生成",
            status=1,
            source="custom",
        ),
        sm.ModelMetadataPlan(
            model_name="claude-opus-4.6",
            vendor="Anthropic",
            icon="Claude.Color",
            description="Claude 4.6",
            tags="推理",
            status=1,
            source="upstream_alias",
            upstream_name="claude-opus-4-6",
        ),
        sm.ModelMetadataPlan(
            model_name="locked-ssot",
            vendor="Alibaba",
            icon="Qwen.Color",
            description="Should stay untouched",
            tags="",
            status=1,
            source="custom",
        ),
    ]
    vendor_aliases = {"Alibaba Token Plan": "Alibaba", "Alibaba (China)": "Alibaba"}

    server = FakeMetadataServer(support_unused_endpoint=support_unused_endpoint)
    legacy_vid = server.add_vendor("Alibaba Token Plan", icon="Qwen.Color")
    empty_alias_vid = server.add_vendor("Alibaba (China)", icon="Qwen.Color")
    # Existing SSOT model on legacy vendor with custom endpoints to preserve
    server.add_model(
        "claude-opus-4.6",
        vendor_id=legacy_vid,
        icon="OldIcon",
        description="Old desc",
        endpoints='{"anthropic":"/v1/messages"}',
        configured_channel_count=1,
    )
    # Admin-locked SSOT model (sync_official=0) must be skipped by default
    server.add_model(
        "locked-ssot",
        vendor_id=legacy_vid,
        icon="CustomIcon",
        description="Admin manual edit",
        sync_official=0,
        configured_channel_count=1,
    )
    # Extra non-SSOT models to test pruning safety boundaries:
    server.add_model("extra-unused-a", vendor_id=legacy_vid, configured_channel_count=0, sync_official=1)
    server.add_model("extra-unused-on-empty-alias", vendor_id=empty_alias_vid, configured_channel_count=0, sync_official=1)
    server.add_model("extra-in-use", vendor_id=legacy_vid, configured_channel_count=1, sync_official=1)
    server.add_model("extra-locked", vendor_id=legacy_vid, configured_channel_count=0, sync_official=0)
    server.add_model("extra-prefix-", vendor_id=legacy_vid, configured_channel_count=0, sync_official=1, name_rule=1)

    client = sm.NewAPIMetadataClient("https://example.test", "sk-test-token", transport=server)

    # 1. Dry-run performs zero remote writes and matches apply vendor-pruning parity
    dry = sm.reconcile_metadata(
        client, vendor_plans, model_plans, vendor_aliases, apply=False, prune=True, prune_vendors=True
    )
    assert server.writes == []
    assert dry.models_created == ["wan3.0-video"]
    assert dry.models_updated == ["claude-opus-4.6"]
    assert dry.models_locked_skipped == ["locked-ssot"]
    assert dry.models_pruned == ["extra-unused-a", "extra-unused-on-empty-alias"]
    assert dry.models_prune_protected_in_use == ["extra-in-use"]
    assert dry.models_prune_protected_locked == ["extra-locked"]
    assert dry.models_prune_protected_rules == ["extra-prefix-"]
    # `Alibaba (China)` becomes empty after pruning `extra-unused-on-empty-alias`;
    # `Alibaba Token Plan` stays referenced by protected models so MUST NOT appear in dry-run.
    assert dry.vendors_pruned == ["Alibaba (China)"]

    # 2. Apply creates/updates SSOT models, preserves endpoints & locked records, prunes only safe unused
    applied = sm.reconcile_metadata(
        client, vendor_plans, model_plans, vendor_aliases, apply=True, prune=True, prune_vendors=True
    )
    assert applied.models_created == ["wan3.0-video"]
    assert applied.models_updated == ["claude-opus-4.6"]
    assert applied.models_locked_skipped == ["locked-ssot"]
    assert applied.models_pruned == ["extra-unused-a", "extra-unused-on-empty-alias"]
    assert applied.vendors_pruned == dry.vendors_pruned == ["Alibaba (China)"]
    assert legacy_vid in server.vendors
    assert empty_alias_vid not in server.vendors

    by_name = {m["model_name"]: m for m in server.models.values()}
    assert by_name["claude-opus-4.6"]["endpoints"] == '{"anthropic":"/v1/messages"}'
    assert by_name["locked-ssot"]["description"] == "Admin manual edit"
    assert "extra-unused-a" not in by_name
    assert "extra-unused-on-empty-alias" not in by_name
    assert "extra-in-use" in by_name
    assert "extra-locked" in by_name
    assert "extra-prefix-" in by_name

    # 3. Second run is completely idempotent (0 writes)
    server.writes.clear()
    second = sm.reconcile_metadata(
        client, vendor_plans, model_plans, vendor_aliases, apply=True, prune=True, prune_vendors=True
    )
    assert server.writes == []
    assert second.models_created == []
    assert second.models_updated == []
    assert second.models_pruned == []
    assert second.vendors_pruned == []
    assert second.models_unchanged == 2
    assert second.models_locked_skipped == ["locked-ssot"]


def test_sync_metadata_cli_dry_run_flag_and_pagination_dedup() -> None:
    parser = sm.build_arg_parser()
    args = parser.parse_args(["--dry-run", "--prune"])
    assert args.dry_run is True
    assert args.apply is False
    assert args.prune is True

    with pytest.raises(SystemExit):
        parser.parse_args(["--dry-run", "--apply"])

    # Simulate ORDER BY id DESC page shift with duplicate ID across page 1 & page 2
    pages = {
        1: {"items": [{"id": 3, "model_name": "m3"}, {"id": 2, "model_name": "m2"}], "total": 3},
        2: {"items": [{"id": 2, "model_name": "m2"}, {"id": 1, "model_name": "m1"}], "total": 3},
    }

    def transport(method: str, url: str, headers: dict[str, str], body: bytes | None) -> tuple[int, bytes]:
        query = ic.urllib.parse.parse_qs(ic.urllib.parse.urlparse(url).query)
        assert query["page_size"] == [str(sm.DEFAULT_PAGE_SIZE)] == ["100"]
        page = int(query["p"][0])
        return 200, json.dumps({"success": True, "data": pages.get(page, {"items": [], "total": 3})}).encode("utf-8")

    client = sm.NewAPIMetadataClient("https://example.test", "sk-test-token", transport=transport)
    rows = client.list_models()
    assert [r["id"] for r in rows] == [3, 2, 1]


def test_sync_metadata_fail_closed_prune_case_insensitive_vendor_and_partial_error() -> None:
    vendor_plans = [sm.VendorPlan(name="Alibaba", icon="Qwen.Color", description="Ali")]
    model_plans = [
        sm.ModelMetadataPlan(
            model_name="wan3.0-video",
            vendor="Alibaba",
            icon="Wan",
            description="Wan 3.0",
            tags="",
            status=1,
            source="custom",
        ),
        sm.ModelMetadataPlan(
            model_name="wan2.7-i2v",
            vendor="Alibaba",
            icon="Wan",
            description="Wan 2.7",
            tags="",
            status=1,
            source="custom",
        ),
    ]

    # 1. P0 Fail-Closed: older server lacks /api/models/unused AND omits configured_channel_count -> MUST refuse --prune
    old_server = FakeMetadataServer(support_unused_endpoint=False)
    old_vid = old_server.add_vendor("alibaba", icon="OldIcon")
    in_use_mid = old_server.add_model("active-non-ssot", vendor_id=old_vid, configured_channel_count=1)
    # Simulate v1.0.0-rc.34..rc.35 where configured_channel_count key is absent from GET /api/models/
    del old_server.models[in_use_mid]["configured_channel_count"]

    client = sm.NewAPIMetadataClient("https://example.test", "sk-test-token", transport=old_server)
    with pytest.raises(ic.ValidationError, match="fail-closed"):
        sm.reconcile_metadata(client, vendor_plans, model_plans, {}, apply=True, prune=True)
    assert old_server.delete_payloads == []
    assert in_use_mid in old_server.models

    # 2. P1 Case-insensitive vendor match: existing lowercase "alibaba" is updated via PUT instead of crashing POST 400
    assert old_server.vendors[old_vid]["name"] == "Alibaba"
    assert old_server.vendors[old_vid]["icon"] == "Qwen.Color"

    # 3. P2 PartialMetadataSyncError: failure on 2nd model reports ONLY 1st completed model (never over-counts failed)
    fail_server = FakeMetadataServer(support_unused_endpoint=True)
    orig_call = fail_server.__call__

    def failing_transport(method: str, url: str, headers: dict[str, str], body: bytes | None) -> tuple[int, bytes]:
        if method == "POST" and url.endswith("/api/models/") and body and b"wan2.7-i2v" in body:
            return 500, json.dumps({"success": False, "message": "db write failure"}).encode("utf-8")
        return orig_call(method, url, headers, body)

    fail_client = sm.NewAPIMetadataClient("https://example.test", "sk-test-token", transport=failing_transport)
    with pytest.raises(sm.PartialMetadataSyncError) as exc_info:
        sm.reconcile_metadata(fail_client, vendor_plans, model_plans, {}, apply=True)
    assert exc_info.value.failed_item == "model:wan2.7-i2v"
    assert exc_info.value.report.models_created == ["wan3.0-video"]
    assert "wan2.7-i2v" not in exc_info.value.report.models_created

    # 4. P3 YAML `tags: null` resolves to empty string, never literal "None"
    ssot = {"models": {"gpt-test": {"visibility": "public_plaza"}}}
    overlay = {
        "vendors": {"OpenAI": {"icon": "OpenAI", "description": "OpenAI"}},
        "model_overrides": {"gpt-test": {"tags": None}},
    }
    up = {"gpt-test": {"model_name": "gpt-test", "vendor_name": "OpenAI", "icon": "OpenAI", "description": "Test", "tags": "x"}}
    _, plans, _ = sm.build_metadata_plans(ssot, overlay, up)
    assert plans[0].tags == ""


def test_batch3_markdown_parser_asr_token_tiers_and_new_models(tmp_path: Path) -> None:
    # 1. P1-15: markdown parser resets current_code on unmatched/disabled headings,
    # skips any disabled section, ignores duplicate empty keys, and rejects conflicts.
    md = tmp_path / "synthetic_channels.md"
    md.write_text(
        "\n".join(
            [
                "## 一、启用渠道",
                "### 渠道A（`prov_a`）",
                "- **API Key**：`sk-secret-aaa-111111`",
                "### 未识别标题没有括号",
                "- **API Key**：`sk-must-not-bleed-000`",
                "### 渠道B (`prov_b`)",
                "- **API Key**: `sk-secret-bbb-222222`",
                "### 渠道A（`prov_a`）",
                "- **API Key**：``",
                "### 渠道C（`prov_c`）（已停用）",
                "- **API Key**：`sk-disabled-inline-333`",
                "## 四、已停用渠道",
                "### 渠道D（`prov_d`）",
                "- **API Key**：`sk-disabled-sec-444`",
            ]
        ),
        encoding="utf-8",
    )
    parsed = ic.parse_upstream_markdown_secrets(md)
    assert set(parsed.keys()) == {"prov_a", "prov_b"}
    assert parsed["prov_a"].api_key == "sk-secret-aaa-111111"
    assert parsed["prov_b"].api_key == "sk-secret-bbb-222222"

    conflict_md = tmp_path / "conflict.md"
    conflict_md.write_text(
        "## 一、启用\n### 渠道A（`prov_a`）\n- **API Key**：`sk-111111`\n### 渠道A（`prov_a`）\n- **API Key**：`sk-222222`\n",
        encoding="utf-8",
    )
    with pytest.raises(ic.ValidationError, match="conflicting duplicate"):
        ic.parse_upstream_markdown_secrets(conflict_md)

    # Hyphenated header redaction & known_secrets sanitization
    sanitized = ic.sanitize_for_log(
        {
            "header_override": {
                "X-Api-Key": "sk-raw-secret-123456",
                "X-Auth-Token": "tok-raw-secret-123456",
                "Authorization": "Bearer sk-auth-123456",
            },
            "error": "GET failed with pat_super_secret_token_987654",
        },
        known_secrets={"pat_super_secret_token_987654"},
    )
    assert "sk-raw-secret-123456" not in json.dumps(sanitized)
    assert "tok-raw-secret-123456" not in json.dumps(sanitized)
    assert "pat_super_secret_token_987654" not in json.dumps(sanitized)

    # 2. P1-16: qwen-audio-3.1-asr-flash honors SSOT pricing_unit=token and rejects audio_second conflict
    ssot = ic.load_ssot(SSOT_PATH)
    asr_meta = ssot["models"]["qwen-audio-3.1-asr-flash"]
    assert asr_meta["pricing_unit"] == "token"
    asr_expr = sp.build_relay_expression(
        "qwen-audio-3.1-asr-flash",
        asr_meta,
        {"input_per_1m": "7.3", "output_per_1m": "14.6"},
        "CNY",
        Decimal("7.3"),
    )
    assert asr_expr == 'tier("base", p * 1 + c * 2)'
    with pytest.raises(sp.PricingValidationError, match="conflicts with SSOT pricing_unit"):
        sp.build_relay_expression(
            "qwen-audio-3.1-asr-flash",
            asr_meta,
            {"pricing_unit": "audio_second", "image_unit_price": "0.005"},
            "CNY",
            Decimal("7.3"),
        )

    # 3. P1-17: context pricing_tiers inherit top-level cache/image/audio rates
    #    while preserving explicit per-tier overrides (including explicit "0").
    tiered_expr = sp.build_relay_expression(
        "claude-opus-4.7",
        ssot["models"]["claude-opus-4.7"],
        {
            "pricing_unit": "token",
            "cache_read_per_1m": "1.5",
            "cache_write_per_1m": "18.75",
            "cache_write_1h_per_1m": "20",
            "image_input_per_1m": "12",
            "modality_prices": {"audio_input_per_1m": "20", "audio_output_per_1m": "40"},
            "pricing_tiers": {
                "0_200000": {"input_per_1m": "15", "output_per_1m": "75"},
                "200000_inf": {
                    "input_per_1m": "30",
                    "output_per_1m": "112.5",
                    "cache_read_per_1m": "3",
                    "cache_write_1h_per_1m": "40",
                    "image_input_per_1m": "24",
                    "audio_input_per_1m": "0",
                    "audio_output_per_1m": "80",
                },
            },
        },
        "USD",
        Decimal("7.3"),
    )
    assert 'tier("ctx_0_200000", p * 15 + c * 75 + cr * 1.5 + cc * 18.75 + cc1h * 20 + img * 12 + ai * 20 + ao * 40)' in tiered_expr
    assert 'tier("ctx_200000_inf", p * 30 + c * 112.5 + cr * 3 + cc * 18.75 + cc1h * 40 + img * 24 + ao * 80)' in tiered_expr

    # 4. End-to-end SSOT / channel / pricing / metadata plans for chemcloud-video,
    #    kling-4.5-preview, magi-2.0, and qwen-audio-3.1-asr-flash
    channel_plans = ic.build_and_validate_channel_plans(ssot, require_secrets=False)
    chem_channels = [
        cp
        for cp in channel_plans
        if cp.setting.get("task_plugin_key") == "chemcloud-video"
        or cp.settings.get("task_plugin_key") == "chemcloud-video"
    ]
    assert chem_channels
    assert {"kling-4.5-preview", "magi-2.0"}.issubset(set(chem_channels[0].models))
    assert any("qwen-audio-3.1-asr-flash" in cp.models for cp in channel_plans)

    pricing_plans = {
        p.model_name: p
        for p in sp.build_pricing_plans(
            ssot,
            {
                "currency": "USD",
                "fx_usd_cny": 7.2,
                "models": {
                    "kling-4.5-preview": {"pricing_unit": "video_second", "per_second": "0.10"},
                    "magi-2.0": {"pricing_unit": "video_second", "per_second": "0.20"},
                    "qwen-audio-3.1-asr-flash": {"pricing_unit": "token", "input_per_1m": "1.0", "output_per_1m": "2.0"},
                },
            },
            model_filter={"kling-4.5-preview", "magi-2.0", "qwen-audio-3.1-asr-flash"},
        )
    }
    assert "chemcloud-video" in pricing_plans["kling-4.5-preview"].plugin_billing_expr
    assert "chemcloud-video" in pricing_plans["magi-2.0"].plugin_billing_expr
    assert pricing_plans["qwen-audio-3.1-asr-flash"].billing_expr == 'tier("base", p * 1 + c * 2)'

    overlay = sm.load_metadata_overlay(Path(__file__).resolve().parent / "model_metadata.yaml")
    custom_models = overlay["custom_models"]
    vendors = overlay["vendors"]
    for mname in ("kling-4.5-preview", "magi-2.0", "qwen-audio-3.1-asr-flash"):
        assert mname in custom_models
        assert custom_models[mname]["vendor"] in vendors

