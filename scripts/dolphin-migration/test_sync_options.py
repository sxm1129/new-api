"""Focused regression tests for scripts/dolphin-migration/sync_options.py."""

from __future__ import annotations

import json
import sys
from pathlib import Path
from typing import Any

import pytest

SCRIPT_DIR = Path(__file__).resolve().parent
if str(SCRIPT_DIR) not in sys.path:
    sys.path.insert(0, str(SCRIPT_DIR))

import import_channels as ic
import sync_options as so


class FakeOptionServer:
    """In-memory fake of new-api GET/PUT /api/option/ enforcing S01 auto-group rules."""

    def __init__(self, initial: dict[str, str]):
        self.options: dict[str, str] = dict(initial)
        self.calls: list[tuple[str, str, dict[str, Any] | None]] = []

    def __call__(
        self,
        method: str,
        url: str,
        headers: dict[str, str],
        body: bytes | None,
    ) -> tuple[int, bytes]:
        payload = json.loads(body.decode("utf-8")) if body else None
        self.calls.append((method, url, payload))

        if method == "GET" and url.endswith("/api/option/"):
            data = [{"key": k, "value": v} for k, v in sorted(self.options.items())]
            return 200, json.dumps({"success": True, "data": data}).encode("utf-8")

        if method == "PUT" and url.endswith("/api/option/"):
            assert isinstance(payload, dict)
            key = str(payload["key"])
            val = str(payload["value"])
            # Mirror strict 4-key auto-group consistency guard across GroupRatio,
            # UserUsableGroups, AutoGroups, and DefaultUseAutoGroup.
            if key in {
                so.OPTION_DEFAULT_USE_AUTO_GROUP,
                so.OPTION_USER_USABLE_GROUPS,
                so.OPTION_AUTO_GROUPS,
                so.OPTION_GROUP_RATIO,
            }:
                candidate = dict(self.options)
                candidate[key] = val
                if candidate.get(so.OPTION_DEFAULT_USE_AUTO_GROUP) == "true":
                    usable = json.loads(candidate.get(so.OPTION_USER_USABLE_GROUPS, "{}"))
                    auto_groups = json.loads(candidate.get(so.OPTION_AUTO_GROUPS, "[]"))
                    ratios = json.loads(candidate.get(so.OPTION_GROUP_RATIO, "{}"))
                    if "auto" not in usable:
                        return 200, json.dumps({"success": False, "message": "auto missing from UserUsableGroups"}).encode("utf-8")
                    if not any(g in usable and g in ratios and g != "auto" for g in auto_groups):
                        return 200, json.dumps({"success": False, "message": "AutoGroups has no selectable group"}).encode("utf-8")
            self.options[key] = val
            return 200, json.dumps({"success": True, "message": ""}).encode("utf-8")

        return 404, json.dumps({"success": False, "message": "not found"}).encode("utf-8")


def _load_real_ssot() -> dict[str, Any]:
    return ic.load_ssot(SCRIPT_DIR / "canonical_models.yaml")


def test_mode_a_additive_merge_preserves_custom_settings_and_isolates_privileged_groups() -> None:
    ssot = _load_real_ssot()
    remote = {
        so.OPTION_GROUP_RATIO: json.dumps({"default": 1.2, "vip": 0.8}),
        so.OPTION_USER_USABLE_GROUPS: json.dumps({"default": "Public", "vip": "VIP Tier"}),
        so.OPTION_GROUP_SPECIAL_USABLE_GROUP: json.dumps({"vip": {"vip_fast": "VIP Fast"}}),
        so.OPTION_AUTO_GROUPS: json.dumps(["default"]),
        so.OPTION_DEFAULT_USE_AUTO_GROUP: "false",
        so.OPTION_THINKING_BLACKLIST: json.dumps(["custom/keep-thinking", "kimi-k2-thinking"]),
        so.OPTION_EFFORT_TAIL_IDS: json.dumps(["custom-model-max", "qwen-max"]),
    }

    plan = so.build_option_sync_plan(ssot, remote)
    changes_by_key = {c.key: c for c in plan.changes}

    # Existing custom ratios and groups must be preserved untouched.
    ratios = json.loads(changes_by_key[so.OPTION_GROUP_RATIO].new_value)
    assert ratios == {"default": 1.2, "vip": 0.8, "authorized": 1, "internal": 1}

    # Global UserUsableGroups already has "default"; privileged groups MUST NEVER be added.
    assert so.OPTION_USER_USABLE_GROUPS not in changes_by_key
    assert "authorized" not in json.loads(remote[so.OPTION_USER_USABLE_GROUPS])
    assert "internal" not in json.loads(remote[so.OPTION_USER_USABLE_GROUPS])

    # Special usable groups preserve existing "vip" rule and add tiered grants.
    special = json.loads(changes_by_key[so.OPTION_GROUP_SPECIAL_USABLE_GROUP].new_value)
    assert special["vip"] == {"vip_fast": "VIP Fast"}
    assert special["authorized"] == {"authorized": "Authorized group"}
    assert special["internal"] == {"authorized": "Authorized group", "internal": "Internal group"}

    # Suffix blacklists append SSOT entries while preserving operator entries & order.
    thinking = json.loads(changes_by_key[so.OPTION_THINKING_BLACKLIST].new_value)
    assert thinking[0] == "custom/keep-thinking"
    assert "MiniMax-H3-Max" in thinking
    assert "minimax/MiniMax-H3-Max" in thinking

    effort = json.loads(changes_by_key[so.OPTION_EFFORT_TAIL_IDS].new_value)
    assert effort[0] == "custom-model-max"
    assert {"qwen3.7-max", "qwen3.8-max", "qwen4-max", "MiniMax-H3-Max"}.issubset(set(effort))

    # Mode A default does not alter DefaultUseAutoGroup or AutoGroups.
    assert so.OPTION_DEFAULT_USE_AUTO_GROUP not in changes_by_key
    assert so.OPTION_AUTO_GROUPS not in changes_by_key


def test_warns_if_remote_globally_exposes_privileged_group_or_inconsistent_auto_group() -> None:
    ssot = _load_real_ssot()
    remote = {
        so.OPTION_GROUP_RATIO: json.dumps({"default": 1, "authorized": 1, "internal": 1}),
        so.OPTION_USER_USABLE_GROUPS: json.dumps({"default": "Default", "internal": "Oops"}),
        so.OPTION_GROUP_SPECIAL_USABLE_GROUP: json.dumps(
            {"authorized": {"authorized": "Authorized"}, "internal": {"authorized": "Authorized", "internal": "Internal"}}
        ),
        so.OPTION_DEFAULT_USE_AUTO_GROUP: "true",
    }

    plan = so.build_option_sync_plan(ssot, remote)
    assert any("privileged group 'internal'" in w for w in plan.warnings)
    assert any("DefaultUseAutoGroup is 'true'" in w for w in plan.warnings)


def test_dry_run_makes_zero_put_calls_and_apply_is_idempotent_with_verify(tmp_path: Path) -> None:
    ssot = _load_real_ssot()
    server = FakeOptionServer(
        {
            so.OPTION_GROUP_RATIO: json.dumps({"default": 1}),
            so.OPTION_USER_USABLE_GROUPS: json.dumps({}),
            so.OPTION_GROUP_SPECIAL_USABLE_GROUP: json.dumps({}),
            so.OPTION_AUTO_GROUPS: json.dumps(["default"]),
            so.OPTION_DEFAULT_USE_AUTO_GROUP: "false",
            so.OPTION_THINKING_BLACKLIST: json.dumps(["kimi-k2-thinking"]),
            so.OPTION_EFFORT_TAIL_IDS: json.dumps(["qwen-max"]),
            so.OPTION_SMART_ROUTING_STRATEGY: "weighted_random",
            so.OPTION_RETRY_TIMES: "0",
        }
    )
    client = so.NewAPIOptionClient("https://example.invalid", "sk-secret-token", transport=server)

    snapshot_file = tmp_path / "snapshot.json"
    dry_report = so.sync_options(
        ssot,
        client,
        apply=False,
        routing_strategy="cost_first",
        retry_times=2,
        snapshot_out=snapshot_file,
    )
    assert not dry_report.applied
    assert len(dry_report.changes) > 0
    assert all(method == "GET" for method, _, _ in server.calls)
    assert json.loads(snapshot_file.read_text(encoding="utf-8"))[so.OPTION_RETRY_TIMES] == "0"

    apply_report = so.sync_options(
        ssot,
        client,
        apply=True,
        verify=True,
        routing_strategy="cost_first",
        retry_times=2,
    )
    assert apply_report.applied
    assert apply_report.verified is True
    assert apply_report.remaining_diffs_after_verify == 0
    assert server.options[so.OPTION_SMART_ROUTING_STRATEGY] == "cost_first"
    assert server.options[so.OPTION_RETRY_TIMES] == "2"

    # Re-running apply produces zero PUT calls (idempotency).
    put_count_before = sum(1 for m, _, _ in server.calls if m == "PUT")
    second_report = so.sync_options(
        ssot,
        client,
        apply=True,
        verify=True,
        routing_strategy="cost_first",
        retry_times=2,
    )
    put_count_after = sum(1 for m, _, _ in server.calls if m == "PUT")
    assert second_report.changes == []
    assert second_report.applied_keys == []
    assert second_report.verified is True
    assert put_count_after == put_count_before


def test_mode_b_writes_dependencies_before_enabling_default_use_auto_group() -> None:
    ssot = _load_real_ssot()
    server = FakeOptionServer(
        {
            so.OPTION_GROUP_RATIO: json.dumps({}),
            so.OPTION_USER_USABLE_GROUPS: json.dumps({}),
            so.OPTION_AUTO_GROUPS: json.dumps([]),
            so.OPTION_DEFAULT_USE_AUTO_GROUP: "false",
        }
    )
    client = so.NewAPIOptionClient("https://example.invalid", "sk-secret-token", transport=server)

    report = so.sync_options(ssot, client, apply=True, verify=True, enable_auto_group=True)
    assert report.verified is True
    assert server.options[so.OPTION_DEFAULT_USE_AUTO_GROUP] == "true"

    put_keys = [payload["key"] for method, _, payload in server.calls if method == "PUT" and payload]
    assert put_keys.index(so.OPTION_GROUP_RATIO) < put_keys.index(so.OPTION_DEFAULT_USE_AUTO_GROUP)
    assert put_keys.index(so.OPTION_USER_USABLE_GROUPS) < put_keys.index(so.OPTION_DEFAULT_USE_AUTO_GROUP)
    assert put_keys.index(so.OPTION_AUTO_GROUPS) < put_keys.index(so.OPTION_DEFAULT_USE_AUTO_GROUP)
    # Even in Mode B, privileged groups remain absent from global UserUsableGroups.
    usable = json.loads(server.options[so.OPTION_USER_USABLE_GROUPS])
    assert "auto" in usable
    assert "default" in usable
    assert "authorized" not in usable
    assert "internal" not in usable


def test_invalid_inputs_rejected() -> None:
    ssot = _load_real_ssot()
    with pytest.raises(so.ValidationError):
        so.build_option_sync_plan(ssot, {}, enable_auto_group=True, disable_auto_group=True)
    with pytest.raises(so.ValidationError):
        so.build_option_sync_plan(ssot, {}, routing_strategy="invalid")
    with pytest.raises(so.ValidationError):
        so.build_option_sync_plan(ssot, {}, retry_times=-1)
    with pytest.raises(so.ValidationError):
        so.build_option_sync_plan(ssot, {so.OPTION_GROUP_RATIO: "{bad json"})
    with pytest.raises(so.ValidationError, match="conflicting exclusion"):
        so.build_option_sync_plan(
            ssot,
            {
                so.OPTION_GROUP_SPECIAL_USABLE_GROUP: json.dumps(
                    {"internal": {"-:authorized": "Blocked"}}
                )
            },
        )


def test_mode_b_reconciles_preexisting_broken_default_use_auto_group_under_strict_server() -> None:
    ssot = _load_real_ssot()
    server = FakeOptionServer(
        {
            so.OPTION_GROUP_RATIO: json.dumps({"default": 1}),
            so.OPTION_USER_USABLE_GROUPS: json.dumps({"default": "Default group"}),
            so.OPTION_AUTO_GROUPS: json.dumps([]),
            so.OPTION_DEFAULT_USE_AUTO_GROUP: "true",
        }
    )
    client = so.NewAPIOptionClient("https://example.invalid", "sk-secret-token", transport=server)

    report = so.sync_options(ssot, client, apply=True, verify=True, enable_auto_group=True)
    assert report.verified is True
    assert server.options[so.OPTION_DEFAULT_USE_AUTO_GROUP] == "true"

    put_ops = [(payload["key"], payload["value"]) for method, _, payload in server.calls if method == "PUT" and payload]
    assert put_ops[0] == (so.OPTION_DEFAULT_USE_AUTO_GROUP, "false")
    assert (so.OPTION_DEFAULT_USE_AUTO_GROUP, "true") in put_ops[1:]


def test_main_preserves_option_keys_and_redacts_admin_token_on_success_and_partial_failure(
    tmp_path: Path, capsys: pytest.CaptureFixture[str]
) -> None:
    token = "sk-super-secret-root-token-999"
    server = FakeOptionServer(
        {
            so.OPTION_GROUP_RATIO: json.dumps({"default": 1}),
            so.OPTION_USER_USABLE_GROUPS: json.dumps({"default": "Default"}),
            so.OPTION_GROUP_SPECIAL_USABLE_GROUP: json.dumps({}),
            so.OPTION_THINKING_BLACKLIST: json.dumps([]),
            so.OPTION_EFFORT_TAIL_IDS: json.dumps([]),
        }
    )
    report_path = tmp_path / "report.json"

    exit_code = so.main(
        [
            "--base-url",
            "https://example.invalid",
            "--admin-token",
            token,
            "--report-json",
            str(report_path),
        ],
        transport=server,
    )
    assert exit_code == 0
    stdout_payload = json.loads(capsys.readouterr().out)
    assert stdout_payload["changes"]
    assert all(ch["option_name"] != "***REDACTED***" for ch in stdout_payload["changes"])
    assert any(ch["option_name"] == so.OPTION_GROUP_RATIO for ch in stdout_payload["changes"])
    assert token not in report_path.read_text(encoding="utf-8")

    # Simulate partial failure (transport error on 2nd PUT) echoing secret in exception text.
    put_seen = 0

    def failing_transport(method: str, url: str, headers: dict[str, str], body: bytes | None) -> tuple[int, bytes]:
        nonlocal put_seen
        if method == "PUT":
            put_seen += 1
            if put_seen == 2:
                raise OSError(f"connection reset while sending {token}")
        return server(method, url, headers, body)

    fail_report_path = tmp_path / "fail_report.json"
    fail_code = so.main(
        [
            "--base-url",
            "https://example.invalid",
            "--admin-token",
            token,
            "--apply",
            "--report-json",
            str(fail_report_path),
        ],
        transport=failing_transport,
    )
    assert fail_code == 1
    captured = capsys.readouterr()
    assert token not in captured.err
    fail_payload = json.loads(fail_report_path.read_text(encoding="utf-8"))
    assert fail_payload["success"] is False
    assert fail_payload["applied_keys"] == [so.OPTION_GROUP_RATIO]
    assert fail_payload["failed_option"] == so.OPTION_GROUP_SPECIAL_USABLE_GROUP
    assert token not in json.dumps(fail_payload)
