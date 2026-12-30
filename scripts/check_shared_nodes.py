#!/usr/bin/env python3
# Copyright (c) 2026 The OBTC developers
# Use of this source code is governed by an ISC license.

"""Test actual node processes with OBTC testnet rules on disposable, isolated forks.

No data path, address or peer is supplied by the caller. Every outbound connection
is pinned to a single loopback endpoint. No DNS seeds or public listeners.
"""

import base64
from collections import Counter
from concurrent.futures import ThreadPoolExecutor
from contextlib import ExitStack
import hashlib
import http.client
import json
import os
from pathlib import Path
import secrets
import shutil
import signal
import socket
import subprocess
import sys
import tempfile
import threading
import time

GENESIS = "5fdf98278194b7cd5d70d41e847318f09d36efccbd598ecb807c97b52ab2a963"
# Testnet pubkey hashes ending in 00 and 01 with all other bytes zero.
PAYOUTS = ("nUCAGGgZEPN1QyknmQe1oAku817bQAFKFt", "nUCAGGgZEPN1QyknmQe1oAku817bVsKPPk")
TEMPLATE = {"capabilities": ["coinbasevalue"]}


class RPCError(Exception):
    def __init__(self, method, error):
        self.code = error["code"]
        self.message = error["message"]
        super().__init__(method, self.code, self.message)


def digest(value):
    return hashlib.sha256(json.dumps(value, sort_keys=True).encode()).hexdigest()


def wait(predicate, timeout=90):
    deadline = time.monotonic() + timeout
    while not predicate():
        if time.monotonic() > deadline:
            raise TimeoutError(f"condition at line {predicate.__code__.co_firstlineno}")
        time.sleep(0.1)


def port():
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        return sock.getsockname()[1]


class Lab:
    def __init__(self, binaries, root, stack):
        self.binaries = binaries
        self.root = root
        self.stack = stack
        # A bound but non-listening socket keeps isolated nodes offline.
        inert = stack.enter_context(socket.socket())
        inert.bind(("127.0.0.1", 0))
        self.offline = inert.getsockname()[1]
        self.listen = port()


class Node:
    def __init__(self, lab, mode, *, source=None, server=False, payout=0):
        self.lab = lab
        self.mode = mode
        self.server = server
        self.home = Path(tempfile.mkdtemp(dir=lab.root))
        self.db = self.home / "data/obtctestnet/blocks_ffldb"
        self.process = None
        self.log = self.home / "console.log"
        self.pruned = mode != "indexed"
        self.payout = PAYOUTS[payout]
        if source:
            assert source.lab is lab and source.process is None
            assert not any(p.is_symlink() for p in source.db.rglob("*"))
            shutil.copytree(source.db, self.db)
        lab.stack.callback(self.shutdown)

    def start(self, variant, *, reject=(), offline=False):
        assert self.process is None
        self.variant = variant
        self.rpc_port = port()
        while self.rpc_port == self.lab.listen:
            self.rpc_port = port()
        target = self.lab.offline if self.server or offline else self.lab.listen
        user, password = secrets.token_hex(8), secrets.token_hex(24)
        self.auth = base64.b64encode(f"{user}:{password}".encode()).decode()
        config = self.home / "node.conf"
        settings = [
            "rpcuser=" + user, "rpcpass=" + password, "notls=1",
            f"rpclisten=127.0.0.1:{self.rpc_port}", "nodnsseed=1", "maxpeers=1",
            f"connect=127.0.0.1:{target}", "expiryindex=1", "miningaddr=" + self.payout,
            f"listen=127.0.0.1:{self.lab.listen}" if self.server else "nolisten=1",
        ]
        if self.pruned:
            settings.extend(("prune=1536", "nocfilters=1"))
        else:
            settings.append("txindex=1")
        if self.mode == "shared":
            settings.append("sharedutxo=1")
        config.write_text("\n".join(settings) + "\n")
        command = [self.lab.binaries / variant, "--obtctestnet", f"--configfile={config}",
                   f"--datadir={self.home / 'data'}", f"--logdir={self.home / 'logs'}"]
        if reject:
            command.extend(reject[1:])
        with self.log.open("wb") as stream:
            self.process = subprocess.Popen(
                command, cwd=self.home, env=dict(os.environ, HOME=str(self.home)),
                stdin=subprocess.DEVNULL, stdout=stream, stderr=subprocess.STDOUT)
        if reject:
            assert self.process.wait(timeout=30) == 1
            self.process = None
            assert reject[0].lower() in self.log.read_text().lower(), (variant, reject)
            return
        wait(self.ready)
        info = self.rpc("getblockchaininfo")
        assert info["chain"] == "obtctestnet" and info["pruned"] == self.pruned
        assert not self.rpc("getgenerate")
        if offline:
            assert not self.connected()

    def ready(self):
        if self.process.poll() is not None:
            raise RuntimeError(f"{self.variant} exited before readiness: {self.process.returncode}")
        try:
            return self.rpc("getblockhash", 0) == GENESIS
        except OSError:
            return False

    def rpc(self, method, *params):
        body = json.dumps(dict(jsonrpc="1.0", id="local", method=method, params=params))
        client = http.client.HTTPConnection("127.0.0.1", self.rpc_port, timeout=60)
        try:
            client.request("POST", "/", body, headers={
                "Content-Type": "application/json", "Authorization": "Basic " + self.auth})
            reply = json.load(client.getresponse())
        finally:
            client.close()
        if reply.get("error"):
            raise RPCError(method, reply["error"])
        return reply["result"]

    def connected(self):
        peers = self.rpc("getpeerinfo")
        assert len(peers) <= 1 and all(p["addr"].startswith("127.0.0.1:") for p in peers)
        return bool(peers) and self.rpc("getconnectioncount") == 1

    def stop(self, sig=None):
        assert self.process.poll() is None
        if sig:
            self.process.send_signal(sig)
        else:
            self.rpc("stop")
        code = self.process.wait(timeout=90)
        assert code == (-signal.SIGKILL if sig == signal.SIGKILL else 0), (self.variant, code)
        self.process = None

    def shutdown(self):
        # Exception path. Terminate only a child owned by this test.
        if self.process is None:
            return
        if self.process.poll() is None:
            self.process.terminate()
            try:
                self.process.wait(timeout=30)
            except subprocess.TimeoutExpired:
                self.process.kill()
                self.process.wait()
        with self.log.open("rb") as stream:
            stream.seek(max(0, self.log.stat().st_size - 2400))
            print(stream.read().decode(errors="replace"), file=sys.stderr)


def reach(a, b, tip):
    def same_tip():
        return (a.ready() and b.ready() and a.connected() and b.connected()
                and a.rpc("getbestblockhash") == b.rpc("getbestblockhash") == tip)
    wait(same_tip)
    assert not a.rpc("getgenerate") and not b.rpc("getgenerate")


def state(node):
    root = node.rpc("getexpirycommitment")
    stats = node.rpc("getexpiryindexstats")
    tip = node.rpc("getbestblockhash")
    assert root["tip_hash"] == stats["tip_hash"] == tip
    assert root["tip_height"] == stats["tip_height"] == node.rpc("getblockcount")
    assert root["active"] and not stats["disabled"]
    return dict(height=stats["tip_height"], tip=tip, root=root["root"],
                rows=stats["total_utxos"], keys=stats["total_expiry_keys"])


def snapshot(node):
    """Check all expiry pages and their corresponding unspent outputs."""
    info = state(node)
    tip = info["tip"]
    rows, coins, args = [], [], (0, 2147483647, 37)
    while True:
        result = node.rpc("listexpiring", *args)
        assert result["tip_hash"] == tip
        page = result["expiring_utxos"] or []
        rows.extend(page)
        assert len(rows) <= info["rows"]
        if not result.get("next_outpoint"):
            break
        assert page
        args = (result["next_height"], 2147483647, 37, result["next_outpoint"])
    assert info["rows"] == len(rows) == len({(row["txid"], row["vout"]) for row in rows})
    for row in rows:
        coin = node.rpc("gettxout", row["txid"], row["vout"], False)
        assert coin and coin["bestblock"] == tip
        assert round(1e8 * coin["value"]) == row["amount_sat"]
        assert coin["confirmations"] == 1 + info["height"] - row["create_height"]
        coins.append(coin)
    assert any(row["create_height"] == 1 for row in rows) == (info["height"] < 145)
    plan = node.rpc("getreapplan")
    assert plan["parent_hash"] == tip and plan["height"] == info["height"] + 1
    assert plan["active"] and plan["enabled"]
    eligible = sorted((row for row in rows if row["expiry_height"] <= plan["height"]),
                      key=lambda row: (row["expiry_height"], row["amount_sat"],
                                       bytes.fromhex(row["txid"])[::-1], row["vout"]))
    points = eligible[:plan["picked"]]
    tax = sum(row["amount_sat"] if row["amount_sat"] < 720
              else row["amount_sat"] * 30 // 100 for row in points)
    assert len(points) == plan["picked"] and tax == plan["tax_total"]
    assert sum(row["amount_sat"] for row in points) - tax == plan["refund_total"]
    if points:
        data = b"".join(bytes.fromhex(r["txid"])[::-1] + r["vout"].to_bytes(4, "little")
                        for r in points)
        assert plan["marker_hash"] == hashlib.sha256(data).hexdigest()
    assert node.rpc("getbestblockhash") == tip
    return dict(**info, coins=digest(coins), amounts=digest(rows), plan=digest(plan))


def verify(a, b, height):
    reach(a, b, a.rpc("getbestblockhash"))
    current = snapshot(a)
    assert current == snapshot(b) and current["height"] == height
    for i in [1, 99, 100, 120, 130, 144, height]:
        block = a.rpc("getblockhash", i)
        assert b.rpc("getblockhash", i) == block
        if a.mode == "indexed":
            for tx in a.rpc("getblock", block, 2)["rawtx"]:
                assert a.rpc("getrawtransaction", tx["txid"], 0) == tx["hex"]
    return current


def mine(a, b, count):
    blocks = []
    for _ in range(count):
        parent = state(a)
        assert parent == state(b) and a.connected() and b.connected()
        tpl = a.rpc("getblocktemplate", TEMPLATE)
        assert tpl["previousblockhash"] == parent["tip"] and tpl["height"] == parent["height"] + 1
        assert tpl["default_expiry_commitment"] == "6a254f45585001" + parent["root"]
        block, = a.rpc("generate", 1)
        reach(a, b, block)
        raw = bytes.fromhex(b.rpc("getblock", block, 0))
        assert raw.hex() == a.rpc("getblock", block, 0)
        assert raw[4:36][::-1].hex() == parent["tip"]
        assert int(block, 16) <= int(tpl["target"], 16)
        assert hashlib.sha256(hashlib.sha256(raw[:80]).digest()).digest()[::-1].hex() == block
        blocks.append(block)
    return blocks


def rolling(lab):
    a = Node(lab, "indexed", server=True)
    b = Node(lab, "shared")
    a.start("base")
    assert a.rpc("getbestblockhash") == GENESIS and not a.connected()
    prefix = a.rpc("generate", 99)
    assert len(prefix) == 99
    a.stop()
    a.start("current")
    b.start("shared")
    reach(a, b, prefix[-1])
    for height in (100, 120, 130, 144):
        count = height - len(prefix)
        blocks = a.rpc("generate", count)
        assert len(blocks) == count
        prefix.extend(blocks)
        reach(a, b, prefix[-1])
    common = verify(a, b, 144)
    b.stop()
    a.stop()
    # Protect the stopped sources. Every subsequent exercise uses a copy.
    original = Node(lab, "indexed", source=a)
    shared = Node(lab, "shared", source=b)
    a.start("base")
    b.start("combined")
    assert verify(a, b, 144) == common
    tail = mine(b, a, 1)
    verify(a, b, 145)
    tail.extend(mine(a, b, 2))
    extended = verify(a, b, 147)
    for node in b, a:
        node.rpc("invalidateblock", tail[0])
    assert verify(a, b, 144) == common
    b.stop()
    a.stop()
    a.start("current")
    b.start("shared")
    assert verify(a, b, 144) == common
    for node in a, b:
        node.rpc("reconsiderblock", tail[0])
    assert verify(a, b, 147) == extended
    b.stop()
    a.stop()
    a.start("base")
    b.start("combined")
    assert verify(a, b, 147) == extended
    b.stop()
    a.stop()

    # Supply a competing higher-work branch entirely via P2P. The client
    # already has the three shorter blocks and must detach them on its own.
    longer = Node(lab, "indexed", server=True, source=original, payout=1)
    longer.start("current")
    branch = longer.rpc("generate", 5)
    assert len(branch) == 5 and branch[0] != tail[0]
    b.start("shared")
    reach(longer, b, branch[-1])
    switched = verify(longer, b, 149)
    assert b.rpc("getblockhash", 145) == branch[0]
    b.stop()
    longer.stop()
    longer.start("base")
    b.start("combined")
    assert verify(longer, b, 149) == switched
    b.stop()
    longer.stop()
    print("Verified cold sync, activation, first expiry, rollback, replay and automatic reorg")
    return original, shared, common


def ordinary_upgrades(lab, original, common):
    for mode in ("indexed", "pruned"):
        peer = Node(lab, "indexed", server=True, source=original)
        client = Node(lab, mode)
        peer.start("base")
        client.start("base")
        assert verify(peer, client, 144) == common
        client.stop()
        client.start("current")
        assert verify(peer, client, 144) == common
        tail = mine(client, peer, 2)
        client.stop()
        client.start("base")
        verify(peer, client, 146)
        mine(client, peer, 1)
        extended = verify(peer, client, 147)
        client.stop()
        client.start("current")
        reach(peer, client, extended["tip"])
        for node in client, peer:
            node.rpc("invalidateblock", tail[0])
        assert verify(peer, client, 144) == common
        client.stop()
        client.start("base")
        assert verify(peer, client, 144) == common
        for node in peer, client:
            node.rpc("reconsiderblock", tail[0])
        assert verify(peer, client, 147) == extended
        for variant in ("shared", "snapshot", "combined", "base"):
            client.stop()
            client.start(variant)
            assert verify(peer, client, 147) == extended
            assert not (client.db / "obtc-test-shared-v1").exists()
        client.stop()
        peer.stop()
        print(f"Verified ordinary {mode} upgrade, downgrade, replay and inactive flags")


def storage_guards(lab, original, shared, common):
    guarded = "shared test database requires"
    missing = "missing shared database format marker"
    conflict = "--sharedutxo requires"
    cases = [
        ("current", shared, "pruned", (guarded,), ""),
        ("shared", shared, "pruned", (guarded,), ""),
        ("combined", shared, "pruned", (guarded,), ""),
        ("shared", original, "shared", (missing,), ""),
        ("current", original, "pruned", ("unknown flag", "--sharedutxo"), ""),
        ("shared", shared, "shared", (conflict, "--generate"), ""),
        ("shared", shared, "shared", ("--prune and --txindex", "--txindex"), ""),
        ("shared", shared, "shared", (conflict, "--reindex-expiry"), ""),
        ("combined", shared, "shared", (conflict, "--snapshotpin=unused"), ""),
        ("current", shared, "pruned", (guarded,), "remove"),
        ("shared", shared, "shared", (missing,), "remove"),
        ("current", original, "pruned", (guarded,), "add"),
        ("base", shared, "pruned", ("unable to start server",), ""),
    ]
    for version, source, mode, refusal, change in cases:
        clone = Node(lab, mode, source=source)
        marker = clone.db / "obtc-test-shared-v1"
        if change == "remove":
            marker.unlink()
        if change == "add":
            assert not marker.exists()
            marker.write_bytes(b"foreign format")
        bodies = {p.name: p.read_bytes() for p in clone.db.glob("*.fdb")}
        assert bodies
        clone.start(version, offline=True, reject=refusal)
        assert bodies == {p.name: p.read_bytes() for p in clone.db.glob("*.fdb")}
        if version == "base":
            reopened = Node(lab, "shared", source=clone)
            reopened.start("shared", offline=True)
            assert snapshot(reopened) == common
            reopened.stop()
    for version in ("current", "shared", "combined"):
        managed = version != "current"
        client = Node(lab, "shared" if managed else "indexed",
                      source=shared if managed else original)
        client.start(version, offline=True)
        assert snapshot(client) == common
        try:
            client.rpc("setgenerate", True, 1)
        except RPCError as error:
            assert managed and error.code == -1 and "Continuous CPU mining" in error.message
        else:
            assert not managed
        assert client.rpc("getgenerate") == (not managed)
        client.rpc("setgenerate", False)
        assert not client.rpc("getgenerate") and snapshot(client) == common
        client.stop()
    print(f"Verified {len(cases)} rejected configurations, block files and mining controls")


def shutdowns(lab, original, shared, common):
    variants = [("base", "base"), ("base", "current"), ("current", "base"),
                ("current", "current"), ("shared", "combined"), ("combined", "shared")]
    for sig in (signal.SIGTERM, signal.SIGKILL):
        for writer, reader in variants:
            source = shared if writer in ("shared", "combined") else original
            server = Node(lab, "indexed", server=True, source=original)
            client = Node(lab, source.mode, source=source)
            server.start("current")
            client.start(writer)
            reach(server, client, common["tip"])
            tip, = mine(client, server, 1)
            client.stop(sig)
            target = snapshot(server)
            client.start(reader, offline=True)
            recovered = snapshot(client)
            if sig == signal.SIGTERM or source is shared:
                assert recovered == target
            else:
                # The ordinary store can have a buffered, unflushed last block.
                assert recovered in (common, target)
            client.stop()
            client.start(reader)
            reach(server, client, tip)
            assert verify(server, client, 145) == target
            client.stop()
            server.stop()
            print(f"{sig.name} {writer} -> {reader}, cold {recovered['height']}, peer verified 145")


def concurrent_reads(lab, source, follower, mode):
    """Match successful concurrent reads to a stable response at the same tip."""
    a = Node(lab, "indexed", server=True)
    b = Node(lab, mode)
    for name in {source, follower}:
        build = subprocess.check_output(
            ["go", "version", "-m", lab.binaries / (name + "-race")], text=True)
        assert "-race=true" in build
    a.start(source + "-race")
    prefix = a.rpc("generate", 144)
    assert len(prefix) == 144
    b.start(follower + "-race")
    reach(a, b, prefix[-1])
    before = verify(a, b, 144)
    tx = a.rpc("getblock", prefix[141], 2)["rawtx"][0]
    anchor = next(o["n"] for o in tx["vout"] if o["value"] > 0)
    methods = {
        "getexpirycommitment": ((), "tip_hash"),
        "getexpiryindexstats": ((), "tip_hash"),
        "listexpiring": ((0, 2147483647, 37), "tip_hash"),
        "gettxout": ((tx["txid"], anchor, False), "bestblock"),
        "getreapplan": ((), "parent_hash"),
        "getblocktemplate": ((TEMPLATE,), "previousblockhash"),
    }

    def sample(node, method):
        args, key = methods[method]
        view = node.rpc(method, *args)
        assert view and view[key]
        if method == "getblocktemplate":
            # The time and long poll identifier can change at the same tip.
            view = {k: view[k] for k in ("previousblockhash", "height", "version", "bits",
                                         "coinbasevalue", "default_expiry_commitment",
                                         "target", "transactions")}
        return view[key], digest(view)

    expected = {}

    def stable(tip):
        reach(a, b, tip)
        for method in methods:
            actual, result = sample(a, method)
            assert actual == tip
            assert sample(b, method) == (tip, result), method
            assert expected.setdefault((tip, method), result) == result

    stop = threading.Event()
    phase = "connect"

    def reader(node, names):
        good, retries = Counter(), Counter()
        while not stop.is_set():
            for method in names:
                label = phase
                try:
                    tip, result = sample(node, method)
                except RPCError as error:
                    message = error.message.lower()
                    if method == "getblocktemplate" and error.code == -10:
                        retries["sync"] += 1
                    elif "retry" in message and "tip changed" in message:
                        retries["changed"] += 1
                    else:
                        raise
                else:
                    good[label, method, tip, result] += 1
                if stop.wait(0.005):
                    break
        return node.mode, good, retries

    stable(prefix[-1])
    hashes = []
    with ThreadPoolExecutor(max_workers=4) as pool:
        workers = [pool.submit(reader, node, tuple(methods)[i::2])
                   for node in (a, b) for i in range(2)]
        try:
            for i in range(64):
                assert a.connected() and b.connected()
                one, = (a if i % 2 == 0 else b).rpc("generate", 1)
                hashes.append(one)
                stable(one)
                for worker in workers:
                    if worker.done():
                        worker.result()
            after = verify(a, b, 208)
            for i in range(4):
                phase = "undo"
                order = (b, a) if i % 2 == 0 else (a, b)
                for node in order:
                    node.rpc("invalidateblock", hashes[0])
                reach(a, b, prefix[-1])
                assert verify(a, b, 144) == before
                phase = "replay"
                for node in reversed(order):
                    node.rpc("reconsiderblock", hashes[0])
                reach(a, b, hashes[-1])
                assert verify(a, b, 208) == after
        finally:
            stop.set()

    assert len(expected) == 65 * len(methods)
    matched, phases, retries = Counter(), Counter(), Counter()
    seen = {a.mode: set(), b.mode: set()}
    for worker in workers:
        name, good, transient = worker.result()
        for (stage, method, tip, result), number in good.items():
            assert expected[tip, method] == result, (name, method, stage, tip)
            matched[name, method] += number
            phases[name, stage] += number
            seen[name].add(tip)
        for reason, count in transient.items():
            retries[name, reason] += count
    for node in (a, b):
        assert all(matched[node.mode, method] for method in methods)
        assert all(phases[node.mode, stage] for stage in ("connect", "undo", "replay"))
        assert len(seen[node.mode]) >= 16
    b.stop()
    a.stop()
    a.start(source + "-race")
    b.start(follower + "-race")
    stable(hashes[-1])
    assert verify(a, b, 208) == after
    b.stop()
    a.stop()
    print(f"{source} to {follower}/{mode}: {sum(matched.values())} concurrent reads matched,"
          f" 65 stable tips, 4 replays, transient responses {dict(retries)}")


def main():
    if not __debug__:
        raise RuntimeError("Python assertions must be enabled")
    os.umask(0o077)
    binaries = Path(sys.argv[1]).resolve(strict=True)
    with tempfile.TemporaryDirectory(prefix="obtc-nodes-") as root, ExitStack() as stack:
        lab = Lab(binaries, Path(root).resolve(), stack)
        original, shared, common = rolling(lab)
        storage_guards(lab, original, shared, common)
        ordinary_upgrades(lab, original, common)
        shutdowns(lab, original, shared, common)
        for source, client, mode in [("base", "base", "pruned"), ("current", "current", "pruned"),
                                     ("current", "shared", "shared")]:
            concurrent_reads(lab, source, client, mode)
    print("All isolated node comparisons passed")


if __name__ == "__main__":
    main()
