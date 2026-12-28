"""Read-only reconciliation of restricted, projected JSON exports. No database writes.

Usage: python3 audit_snapshot.py report snapshot.json --start N --end N --as-of N
       python3 audit_snapshot.py conflicts channels.json

Use an owner-only file. For conflicts supply a list of id, models, optional
provider_code, tag, and key (newline-separated or list). Never publish the input.
Report input is one object with tasks and logs arrays from a single source each.
Use the task columns id/user_id/channel_id/task_id/submit_time/created_at/finish_time/
status/action/quota, project origin_model_name/upstream_model_name from properties,
and ONLY billing_source, upstream_task_id, submit_billing, final_billing, and the
tiered snapshot's usage_facts and estimated_tier (as matched_tier). Never export
private_data. Use log id/type/user_id/channel_id/created_at/model_name/quota plus
other projected to task and billing fields. All timestamps are UTC Unix seconds.
Supply complete_from/complete_until for the verified half-open log coverage.
Optional quota_per_unit is the verified historical conversion for this snapshot.
Independent supplier meters: kind (task or relay), row_id (task PK or log ID),
provider, model, action, tier, at, unit, quantity. One complete meter per unit.
Rates: provider, model, action, tier, unit, start, end, currency, price per unit.
FX: currency, start, end, usd_per_unit. Use decimal strings. Missing evidence
leaves exact fields null. Margin uses wallet quota-equivalent revenue only,
not cash received. Subscription coverage and cross-day ownership are undecided.
Rows are lifecycle diagnostics, never daily accruals. window_delta_quota shows
what the visible-log window omits relative to the full lifecycle as of cutoff.
Version 3 cost/margin coverage includes every scoped task, visible relay and
unassigned visible row. Visible log coverage counts individual events with
known supplier cost. Its amount counterpart uses absolute quota so refunds
cannot cancel charges in the denominator. Unassigned IDs carry no raw data.
"""
import argparse
import json
import os
import stat
from collections import Counter, defaultdict
from decimal import Decimal, InvalidOperation
from itertools import combinations


def channel_conflicts(channels):
    buckets = defaultdict(list)
    for ch in sorted(channels, key=lambda row: row["id"]):
        keys = ch.get("key") or []
        if isinstance(keys, str):
            if keys.lstrip().startswith("["):
                try:
                    keys = json.loads(keys)
                except ValueError:
                    keys = keys.splitlines()
            else:
                keys = keys.splitlines()
        identity = set()
        for key in keys:
            if isinstance(key, dict):
                key = json.dumps(key, sort_keys=True)
            if key and key.strip():
                identity.add(key.strip())
        for model in sorted({m.strip() for m in ch["models"].split(",") if m.strip()}):
            buckets[model.casefold()].append((ch, model, identity))
    result = []
    for group in buckets.values():
        for (left, a, keys), (right, b, other) in combinations(group, 2):
            if left["id"] == right["id"]:
                continue
            reasons = []
            if left.get("provider_code") and left["provider_code"] == right.get("provider_code"):
                reasons.append("same_source")
            if keys & other:
                reasons.append("same_key")
            if left.get("tag") and left["tag"] == right.get("tag"):
                reasons.append("same_display_group")
            if reasons:
                if a != b:
                    reasons.append("case_only")
                result.append(dict(channels=[int(left["id"]), int(right["id"])],
                                   models=[a, b], reasons=reasons))
    return result


def amount(value):
    try:
        number = Decimal(str(value))
        if number.is_finite() and 0 <= number and abs(number.adjusted()) <= 40:
            return number
    except InvalidOperation:
        pass
    return None


def supplier_cost(data, meters, model, action, tier, cutoff):
    if not meters:
        return None, "missing_meter"
    total = Decimal(0)
    seen = set()
    for item in meters:
        at = item.get("at")
        if type(at) is not int or not 0 < at < cutoff:
            return None, "meter_time_unknown"
        if not all(item.get(k) for k in ("provider", "model", "action", "tier", "unit")):
            return None, "missing_dimensions"
        if not model or model != item["model"] or (action and action != item["action"]) or (tier and tier != item["tier"]):
            return None, "meter_mismatch"
        if item["unit"] in seen or any(item[k] != meters[0][k] for k in ("provider", "action", "tier")):
            return None, "ambiguous_meter"
        seen.add(item["unit"])
        rates = [r for r in data.get("rates", []) if r["start"] <= at < r["end"]
                 and all(r.get(k) == item[k] for k in ("provider", "model", "action", "tier"))]
        if not rates:
            return None, "missing_rate"
        matches = [r for r in rates if r.get("unit") == item["unit"]]
        if not matches:
            return None, "unit_mismatch"
        if len(matches) != 1:
            return None, "overlapping_rates"
        rate = matches[0]
        price, quantity = amount(rate.get("price")), amount(item.get("quantity"))
        if price is None or quantity is None or not rate.get("currency"):
            return None, "invalid_price_or_quantity"
        fx = Decimal(1)
        if rate["currency"] != "USD":
            rates_fx = [x for x in data.get("fx", []) if x["currency"] == rate["currency"]
                        and x["start"] <= at < x["end"]]
            if len(rates_fx) != 1:
                return None, "overlapping_fx" if rates_fx else "missing_fx"
            fx = amount(rates_fx[0].get("usd_per_unit"))
            if not fx:
                return None, "missing_fx"
        total += quantity * price * fx
    return str(total), None


def funding(sources):
    known = {s for s in sources if s}
    if len(known) > 1:
        return "conflict"
    return next(iter(known)) if known in ({"wallet"}, {"subscription"}) else "unknown"


def completion(task, events, net, cutoff):
    if not task:
        return "missing_evidence", None, None
    for marker in (task.get("submit_billing"), task.get("final_billing")):
        if marker is None:
            continue
        if (not isinstance(marker, dict) or not isinstance(marker.get("state"), str)
                or any(marker.get(k) is not None and type(marker[k]) is not int
                       for k in ("updated_at", "target_quota", "pre_consumed_quota", "confirmed_quota"))):
            return "invalid_evidence", None, None
        if (marker.get("updated_at") or 0) >= cutoff:
            return "outside_window", None, None
    submit = task.get("submit_billing") or {}
    final = task.get("final_billing") or {}
    state = final.get("state")
    # Terminal failures need operator review even if an earlier submission
    # was queued. Keep the original submission state separately in the row.
    if state in ("funding_error", "unconfirmed_submit_error"):
        return state, None, None
    if isinstance(state, str) and state.endswith("_error"):
        return "accounting_error", None, None
    if submit.get("state") in ("pending", "queued", "funding_error", "token_error"):
        return "submit_" + submit["state"], None, None
    if submit.get("accounting_errors"):
        return "accounting_error", None, None
    if state in ("pending", "queued"):
        return "final_" + state, None, None
    if state == "retained":
        return state, None, None
    if not events:
        return "missing_evidence", None, None
    first, last = events[0], events[-1]
    meta = last["other"]
    if (first["type"] != 2 or any(k in first["other"] for k in ("reason", "pre_consumed_quota", "actual_quota"))
            or (submit and (submit.get("state") != "settled" or submit.get("confirmed_quota") != first["quota"]))):
        return "missing_evidence", None, None
    finish = task.get("finish_time") or 0
    submitted = task.get("submit_time") or task.get("created_at") or 1
    if not submitted <= finish < cutoff:
        return "unresolved", None, None
    if len(events) > 1 and first["id"] >= last["id"]:
        return "missing_evidence", None, None
    if final and (final.get("state") != "settled" or final.get("target_quota") != net
                  or final.get("pre_consumed_quota") != first["quota"] or task["quota"] != net
                  or not submitted <= (final.get("updated_at") or 0) < cutoff):
        return "write_conflict", None, None
    if (task["status"] == "FAILURE" and len(events) == 2 and last["type"] == 6 and meta.get("reason")
            and net == task["quota"] == 0 and "actual_quota" not in meta and "pre_consumed_quota" not in meta):
        return "failed_refunded", {}, None
    if task["status"] != "SUCCESS":
        return "unresolved", None, None
    if len(events) == 1 and not final:
        return "unverified_submit", None, None
    if len(events) == 1:
        source, evidence = "zero_delta", task
    elif (len(events) == 2 and last["quota"] > 0 and net >= 0 and not meta.get("reason")
          and meta.get("pre_consumed_quota") == first["quota"] and meta.get("actual_quota") == net):
        source, evidence = ("reduction" if last["type"] == 6 else "supplement"), meta
        if task["quota"] != net or any(task.get(k) != meta.get(k) for k in ("usage_facts", "matched_tier")):
            if final:
                return "write_conflict", None, None
            source = "historical_conflict"
    else:
        return "unresolved", None, None
    facts, tier = evidence.get("usage_facts"), evidence.get("matched_tier")
    if not isinstance(facts, dict) or not facts or not isinstance(tier, str) or not tier:
        return "missing_evidence", None, None
    # Limit output to quantities, never emit arbitrary plugin fields or request data.
    usage = {}
    for key in ("seconds", "tokens", "input_tokens", "output_tokens", "video_tokens",
                "count", "image_count", "images_up_to_1_5k", "images_above_1_5k"):
        if key in facts:
            value = facts[key]
            if type(value) not in (int, float) or amount(value) is None:
                return "invalid_usage", None, None
            usage[key] = value
    if not usage:
        return "missing_evidence", None, None
    if "image_count" in usage and any(k.startswith("images_") for k in usage):
        return "ambiguous_images", None, None
    return source, usage, tier


def reconcile(data, start, end, as_of):
    if not 0 <= start < end <= as_of:
        raise ValueError("invalid UTC interval")
    tasks, events, meters = defaultdict(list), defaultdict(list), defaultdict(list)
    scoped, seen, totals = set(), {}, Counter()
    relay, rows, unassigned = [], [], []
    damaged = set()
    visible_amounts = {}
    duplicates = invalid = missing_id = 0
    for meter in data.get("meters", []):
        meters[meter["kind"], meter["row_id"]].append(meter)
    public_ids = Counter()
    primary_ids = Counter()
    for task in data["tasks"]:
        if not isinstance(task, dict):
            invalid += 1
            continue
        if "private_data" in task:
            raise ValueError("project task fields before export")
        # Count every usable identifier before discarding invalid rows. A
        # malformed duplicate must not make the other task look unique.
        pk, tid = task.get("id"), task.get("task_id")
        if type(pk) is int:
            primary_ids[pk] += 1
        if isinstance(tid, str):
            public_ids[tid] += 1
        if (not isinstance(tid, str) or type(task.get("user_id")) is not int
                or type(task.get("channel_id")) is not int):
            invalid += 1
            continue
        key = task["user_id"], task["channel_id"], tid
        if (type(pk) is not int or type(task.get("quota")) is not int or task["quota"] < 0
                or not isinstance(task.get("status"), str)
                or any(task.get(k) is not None and type(task[k]) is not int
                       for k in ("submit_time", "created_at", "finish_time"))
                or any(task.get(k) is not None and not isinstance(task[k], str)
                       for k in ("billing_source", "origin_model_name", "upstream_model_name",
                                 "upstream_task_id", "action", "matched_tier"))):
            invalid += 1
            damaged.add(key)
            # Preserve only safe identifiers and timestamps for attribution.
            # Associated ledger entries must still count toward visible net.
            task = {k: task[k] for k in ("id", "submit_time", "created_at") if type(task.get(k)) is int}
        tasks[key].append(task)
        if start <= (task.get("submit_time") or task.get("created_at") or 0) < end:
            scoped.add(key)
    unit = amount(data.get("quota_per_unit"))
    begin, until = data.get("complete_from"), data.get("complete_until")
    complete = (type(begin) is int and type(until) is int and 0 <= begin <= start and until >= as_of)

    def price(kind, pk, model, action, tier, source, net, reason):
        cost = margin = None
        if not reason:
            cost, reason = supplier_cost(data, meters[kind, pk], model, action, tier, as_of)
        if cost is not None:
            if source != "wallet":
                reason = "funding_" + source
            elif not unit:
                reason = "missing_quota_unit"
            else:
                margin = str(Decimal(net) / unit - Decimal(cost))
        return dict(exact_cost_usd=cost, exact_gross_margin_usd=margin, cost_reason=reason)

    for log in data["logs"]:
        if log["type"] not in (2, 6) or log["created_at"] >= as_of:
            continue
        if log["id"] in seen:
            if log != seen[log["id"]]:
                raise ValueError("conflicting log identity")
            duplicates += 1
            continue
        seen[log["id"]] = log
        if type(log["quota"]) is not int or log["quota"] < 0:
            raise ValueError("invalid unsigned quota")
        visible = start <= log["created_at"] < end
        signed = log["quota"] if log["type"] == 2 else -log["quota"]
        if visible:
            visible_amounts[log["id"]] = log["quota"]
        meta = log.get("other")
        if isinstance(meta, str):
            try:
                meta = json.loads(meta)
            except (ValueError, RecursionError):
                meta = None
        root = meta.get("root_info") if isinstance(meta, dict) else None
        if (not isinstance(meta, dict) or not isinstance(log.get("model_name"), str)
                or (root is not None and not isinstance(root, dict))
                or (root and not isinstance(root.get("upstream_task_id", ""), (str, type(None))))
                or any(meta.get(k) is not None and not isinstance(meta[k], str)
                       for k in ("task_id", "billing_source", "upstream_model_name", "matched_tier", "action", "reason"))
                or any(meta.get(k) is not None and type(meta[k]) is not int
                       for k in ("pre_consumed_quota", "actual_quota"))
                or ("is_task" in meta and type(meta["is_task"]) is not bool)):
            invalid += 1
            # Keep the minimal identity even when another field is corrupt.
            # An unreadable adjustment cannot prove a zero-delta settlement.
            task_id = meta.get("task_id") if isinstance(meta, dict) else None
            if isinstance(task_id, str) and task_id.strip():
                key = log["user_id"], log["channel_id"], task_id
                damaged.add(key)
                if visible:
                    scoped.add(key)
                events[key].append(dict(log, other={}, model_name=None, signed=signed, visible=visible))
            elif visible:
                totals["unknown"] += signed
                unassigned.append(dict(log_id=log["id"], visible_net_quota=signed, cost_reason="invalid_evidence"))
            continue
        if meta.get("is_task") is True or meta.get("task_id"):
            key = log["user_id"], log["channel_id"], meta.get("task_id")
            if not key[2] or not key[2].strip():
                missing_id += 1
                if visible:
                    totals["unknown"] += signed
                    unassigned.append(dict(log_id=log["id"], visible_net_quota=signed, cost_reason="missing_task_id"))
                continue
            if visible:
                scoped.add(key)
            events[key].append(dict(log, other=meta, signed=signed, visible=visible))
        elif visible:
            source = funding([meta.get("billing_source")])
            totals[source] += signed
            model = meta.get("upstream_model_name") or log["model_name"]
            relay.append(dict(log_id=log["id"], visible_net_quota=signed, billing_source=source,
                              **price("relay", log["id"], model, meta.get("action"), meta.get("matched_tier"),
                                      source, signed, None if complete else "incomplete")))

    for key in sorted(scoped):
        group = sorted(events[key], key=lambda row: (row["created_at"], row["id"]))
        task = tasks[key][0] if public_ids[key[2]] == len(tasks[key]) == 1 and key[2] else {}
        origin = task.get("submit_time") or task.get("created_at")
        lower = max(0, (origin or start) - 60)
        net = sum(e["signed"] for e in group)
        visible = sum(e["signed"] for e in group if e["visible"])
        source = funding([task.get("billing_source")] + [e["other"].get("billing_source") for e in group])
        models = {e["model_name"] for e in group} | {task.get("origin_model_name")}
        upstream = {e["other"].get("upstream_model_name") for e in group} | {task.get("upstream_model_name")}
        ids = {(e["other"].get("root_info") or {}).get("upstream_task_id") for e in group} | {task.get("upstream_task_id")}
        if (not task or primary_ids[task.get("id")] != 1
                or any(len(values - {None, ""}) > 1 for values in (models, upstream, ids))):
            facts, usage, tier = "identity_unknown", None, None
            source = "unknown"
        elif key in damaged:
            facts, usage, tier = "invalid_evidence", None, None
            source = "unknown"
        elif not origin or not complete or lower < begin or (group and group[0]["created_at"] < lower):
            facts, usage, tier = "incomplete", None, None
        else:
            facts, usage, tier = completion(task, group, net, as_of)
        totals[source] += visible
        model = next(iter(upstream - {None, ""} or models - {None, ""}), None)
        reason = None if facts in ("zero_delta", "reduction", "supplement", "failed_refunded") else facts
        submit = task.get("submit_billing")
        submit_state = None
        if (facts not in ("outside_window", "identity_unknown")
                and isinstance(submit, dict) and type(submit.get("updated_at", 0)) is int
                and submit.get("updated_at", 0) < as_of
                and submit.get("state") in ("settled", "queued", "pending", "funding_error", "token_error")):
            submit_state = submit["state"]
        rows.append(dict(task_pk=task.get("id"), log_ids=[e["id"] for e in group], lifecycle_from=lower,
                         submit_state=submit_state,
                         submitted_in_window=bool(origin and start <= origin < end),
                         window_log_ids=[e["id"] for e in group if e["visible"]],
                         adjusted_after_window=any(e["created_at"] >= end for e in group),
                         visible_net_quota=visible, lifecycle_net_quota=net, window_delta_quota=net - visible,
                         billing_source=source,
                         facts_source=facts, usage_facts=usage, matched_tier=tier,
                         **price("task", task.get("id"), model, task.get("action"), tier, source, net, reason)))
    priced = rows + relay
    total = len(priced) + len(unassigned)
    covered = [r for r in priced if r["exact_cost_usd"] is not None]
    covered_ids = {i for r in covered for i in (r["window_log_ids"] if "window_log_ids" in r else [r["log_id"]])}
    return dict(version=3, start=start, end=end, as_of=as_of, snapshot="latest_restatement",
                visible_net_quota=sum(totals.values()), funding_quota=dict(totals), tasks=rows, relay=relay,
                unassigned=unassigned, unassigned_net_quota=sum(r["visible_net_quota"] for r in unassigned),
                duplicates=duplicates, invalid_json=invalid, missing_task_id=missing_id,
                facts_counts=dict(Counter(t["facts_source"] for t in rows)),
                funding_counts=dict(Counter(r.get("billing_source", "unknown") for r in priced + unassigned)),
                cost_reasons=dict(Counter(r["cost_reason"] for r in priced + unassigned if r["cost_reason"])),
                cost_coverage=dict(covered=len(covered), total=total),
                margin_coverage=dict(covered=sum(r["exact_gross_margin_usd"] is not None for r in priced), total=total),
                visible_log_coverage=dict(covered=len(covered_ids), total=len(visible_amounts)),
                visible_abs_quota_coverage=dict(covered=sum(visible_amounts[i] for i in covered_ids),
                                                total=sum(visible_amounts.values())))


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    commands = parser.add_subparsers(dest="command", required=True)
    report = commands.add_parser("report")
    for name in ("start", "end", "as-of"):
        report.add_argument("--" + name, type=int, required=True)
    for command in (report, commands.add_parser("conflicts")):
        command.add_argument("file")
    args = parser.parse_args()
    try:
        with open(args.file, encoding="utf-8") as handle:
            info = os.fstat(handle.fileno())
            if not stat.S_ISREG(info.st_mode) or info.st_uid != os.getuid() or info.st_mode & 0o077:
                parser.error("use an owner-only regular file (mode 0600)")
            snapshot = json.load(handle)
        output = (channel_conflicts(snapshot) if args.command == "conflicts"
                  else reconcile(snapshot, args.start, args.end, args.as_of))
        print(json.dumps(output, ensure_ascii=False, allow_nan=False))
    except (ValueError, OSError, TypeError, KeyError, AttributeError, RecursionError):
        parser.error("invalid or inconsistent snapshot; review the projected fields and permissions")
