#!/usr/bin/env python3
# Copyright (c) 2026 The OBTC developers
# Use of this source code is governed by an ISC license.

"""Review one continuous series of multi-node monitor summaries offline."""

import argparse
from datetime import datetime, timedelta, timezone
import ipaddress
import json
from pathlib import Path
import re
import sys
from typing import NamedTuple
from urllib.parse import urlsplit


WINDOW = timedelta(hours=72)
MAX_GAP = timedelta(hours=12)
# Node ports used by btcctl.normalizeAddress when --rpcserver omits the port.
RPC_PORTS = {"obtcmainnet": 9528, "obtcmainnet72h": 39528,
             "obtctestnet": 19528, "obtcregtest": 29528}


def require(condition, message):
    if not condition:
        raise ValueError(message)


def timestamp(value, pattern="%Y-%m-%dT%H:%M:%SZ"):
    return datetime.strptime(value, pattern).replace(tzinfo=timezone.utc)


def number(value):
    return type(value) is int and value >= 0


def endpoint_key(endpoint, network):
    # Match btcctl's handling of bare IPv6 and paths without resolving DNS.
    authority, _, path = endpoint.partition("/")
    if authority.count(":") > 1 and not authority.startswith("["):
        authority = f"[{authority}]"
    parsed = urlsplit("//" + authority)
    host = parsed.hostname
    require(host and not authority.endswith(":") and parsed.username is None,
            "missing or invalid RPC endpoint")
    if ":" in host:
        host = str(ipaddress.IPv6Address(host))
    port = parsed.port if parsed.port is not None else RPC_PORTS[network]
    return host, port, path


class IndexState(NamedTuple):
    height: int
    tip: str
    root: str
    utxos: int
    keys: int


def check_node(node, network, commit, activation):
    require(node["ok"] is True, "failed RPC sample")
    require(node["chain"] == network, "unexpected chain")
    require(node["commit"] == commit, "unexpected node commit")
    height, tip = node["height"], node["best_hash"]
    require(number(height) and re.fullmatch("[0-9a-f]{64}", tip) and int(tip, 16),
            "missing or invalid chain tip")

    # The monitor performs sequential calls. A block can arrive partway
    # through collection, even if each individual result is correct.
    index = node["expiry_commitment"]
    require(node["expiry_disabled"] is False and index["enabled"] is True and
            node["expiry_tip_height"] == index["tip_height"] == height and
            node["expiry_tip_hash"] == index["tip_hash"] == tip,
            "expiry stats or commitment do not match the sampled block")
    require(re.fullmatch("[0-9a-f]{64}", index["root"]), "invalid expiry root")
    require(index["enable_at_height"] == activation and
            index["active"] is (height >= activation) and
            index["active_at_next_height"] is (height + 1 >= activation),
            "expiry commitment disagrees with activation height")
    utxos, keys = node["expiry_total_utxos"], node["expiry_total_keys"]
    require(number(utxos) and number(keys) and
            (0 < keys <= utxos or utxos == keys == 0), "invalid expiry counts")
    require(node["reap_enabled"] is True and node["reap_height"] == height + 1 and
            node["reap_parent_hash"] == tip, "REAP plan does not match the sampled block")
    require(node["reap_active"] is (height + 1 >= activation),
            "REAP status disagrees with next block height")
    # Two previews can refer to the same parent but select different outputs.
    picked, tax, refund, weight = (node["reap_" + key] for key in
                                    ("picked", "tax_total", "refund_total", "est_weight"))
    marker = node["reap_marker_hash"]
    require(all(number(n) for n in (picked, tax, refund, weight)), "invalid REAP totals")
    if picked:
        require(node["reap_active"] and picked <= utxos and weight > 0 and
                re.fullmatch("[0-9a-f]{64}", marker), "invalid REAP selection")
    else:
        require(tax == refund == weight == 0 and marker == "", "nonempty idle REAP plan")
    state = IndexState(height, tip, index["root"], utxos, keys)
    return state, (picked, tax, refund, weight, marker)


def check_sample(path, run_id, network, commit):
    report = json.loads((path / "summary.json").read_text(encoding="utf-8"))
    require(report["run_id"] == run_id and report["network"] == network,
            "unexpected run or network")
    require(report["no_go"] is False, "monitor reported a no-go condition")
    activation = report["activation_height"]
    require(number(activation), "invalid activation height")
    nodes = report["nodes"]
    require(len(nodes) >= 2 and report["node_count"] == len(nodes),
            "need at least two observed nodes and an accurate node count")
    start = timestamp(path.name, "%Y%m%dT%H%M%SZ")
    end = timestamp(report["captured_at"])
    require(end <= datetime.now(timezone.utc), "snapshot is in the future")
    captures = {}
    names = set()
    endpoints = set()
    states = set()
    for node in nodes:
        name = node["name"]
        endpoint = endpoint_key(node["rpcserver"], network)
        require(name.strip() and name not in names and endpoint not in endpoints,
                "duplicate or missing node")
        names.add(name)
        endpoints.add(endpoint)
        when = timestamp(node["captured_at"])
        require(start <= when <= end, "node capture outside the snapshot")
        captures[name, endpoint] = when
        states.add(check_node(node, network, commit, activation))
    require(len(states) == 1, "nodes disagree on height, block, expiry state or REAP plan")
    return captures, states.pop()[0], activation


def check_window(run_dir, network, commit):
    require(re.fullmatch("[0-9a-f]{40}", commit), "expected a full source commit ID")
    # Include interrupted directories. Looking only for summary.json would
    # silently discard a collector failure.
    snapshots = sorted(p for p in (run_dir / "automation").iterdir() if p.is_dir())
    require(snapshots, "no monitor snapshots")
    seen_blocks = {}
    previous = None
    for path in snapshots:
        try:
            captures, state, activation = check_sample(path, run_dir.name, network, commit)
            # A change of branch may revisit a height or even an earlier tip.
            # Only the exact same block must reproduce the same index state.
            require(seen_blocks.setdefault(state.tip, state) == state,
                    "inconsistent expiry state for the same block")
            height = state.height
            if previous is None:
                first, first_height, first_activation = captures, height, activation
            else:
                require(activation == first_activation, "activation height changed")
                require(captures.keys() == previous.keys(), "observed node set changed")
                for identity, when in captures.items():
                    gap = when - previous[identity]
                    require(timedelta(0) < gap <= MAX_GAP,
                            "timestamps out of order or samples over 12h apart")
            previous = captures
        except (ValueError, KeyError, TypeError, AttributeError, OSError) as exc:
            raise ValueError(f"{path.name}: {exc}") from exc

    # Count only the interval covered by every node.
    span = min(previous.values()) - max(first.values())
    require(span >= WINDOW, f"common observation period shorter than 72h ({span})")
    return (f"{len(snapshots)} snapshots, {len(first)} nodes, common span {span}, "
            f"first height {first_height}, last height {height}")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("run_dir", type=Path, help="run ID directory containing automation/")
    parser.add_argument("--network", required=True,
                        choices=["obtcmainnet72h", "obtcmainnet", "obtctestnet"])
    parser.add_argument("--commit", required=True, help="expected full node source commit ID")
    args = parser.parse_args()
    try:
        result = check_window(args.run_dir.resolve(), args.network, args.commit)
    except (OSError, ValueError) as exc:
        print(f"Observation check failed: {exc}", file=sys.stderr)
        return 1
    print(f"Observation check passed for {args.network} at {args.commit}. {result}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
