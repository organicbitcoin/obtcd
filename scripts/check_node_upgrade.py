#!/usr/bin/env python3
# Copyright (c) 2026 The OBTC developers
# Use of this source code is governed by an ISC license.

"""Exercise packaged obtcd binaries on a disposable, loopback-only OBTC regtest."""

import argparse
from contextlib import contextmanager
import json
import os
from pathlib import Path
import shutil
import signal
import socket
import subprocess
import sys
import tempfile
import time


# First coinbase expires at 145. Distinct devnetsim regtest addresses
# keep refunds to different miners separate without a wallet on the test host.
WINDOW = 144
PAYOUTS = {
    "observer": "o3iNAJ4XT2c2g6raCCjwWaZZefGXSZgfjR",
    "target": "oFUiKVwaAHierMgt2VdmxjBhTC7wVBnRQp",
    "fresh": "oAyTPAknxLVQ8yYTdK1SZ4vnT9hG1MaS5T",
}


def executable(value):
    path = Path(value).resolve()
    if not path.is_file() or not os.access(path, os.X_OK):
        raise argparse.ArgumentTypeError(f"expected an executable file: {value}")
    return path


def endpoint():
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        return f"127.0.0.1:{sock.getsockname()[1]}"


class Node:
    def __init__(self, directory, version, ctl, timeout):
        self.home = directory
        self.name = f"{directory.name} ({version})"
        self.version = version
        self.timeout = timeout
        self.env = dict(os.environ, HOME=str(directory), APPDATA=str(directory))
        directory.mkdir(exist_ok=True)
        config = directory / "regtest.conf"
        config.touch()
        self.rpc = endpoint()
        self.options = [
            "--obtcregtest", f"--configfile={config}", "--notls",
            f"--rpcuser={directory.parent.name}", "--rpcpass=regtest",
        ]
        self.ctl = [ctl, *self.options, f"--rpcserver={self.rpc}"]

    def call(self, method, *params):
        if self.process.poll() is not None:
            raise RuntimeError(f"{self.name} exited with {self.process.returncode}")
        result = subprocess.run(
            [*self.ctl, method, *map(str, params)], cwd=self.home, env=self.env,
            capture_output=True, text=True, timeout=self.timeout, check=True,
        )
        output = result.stdout.strip()
        if method in ("getbestblockhash", "getblockhash", "stop", "addnode"):
            return output
        return json.loads(output)

    def wait(self, method, expected=None):
        deadline = time.monotonic() + self.timeout
        while True:
            try:
                current = self.call(method)
                if expected is None or current == expected:
                    return current
            except subprocess.CalledProcessError as error:
                # The RPC listener may still be starting.
                if expected is not None:
                    raise
                current = error.stderr.strip()
            if time.monotonic() >= deadline:
                raise RuntimeError(f"{self.name} timed out waiting for {method} "
                                   f"({expected}), last result {current}")
            time.sleep(0.2)

    def join(self, source):
        self.call("addnode", source.address, "add")
        self.wait("getconnectioncount", 1)

    def mine(self, count):
        while count:
            batch = min(count, WINDOW)
            if len(self.call("generate", batch)) != batch:
                raise RuntimeError(f"{self.name} did not generate {batch} blocks")
            count -= batch


@contextmanager
def running(directory, options, version, *, height=0, listen=False, reindex=False):
    """Stop gracefully before copying or reusing this node's database."""
    node = Node(directory, version, getattr(options, version + "_ctl"), options.timeout)
    payout = PAYOUTS["target" if directory.name == "restored" else directory.name]
    args = [
        getattr(options, version + "_node"), *node.options,
        f"--datadir={directory / 'data'}", f"--logdir={directory / 'logs'}",
        f"--rpclisten={node.rpc}", "--nodnsseed",
        f"--miningaddr={payout}",
        "--addrindex", "--txindex", "--expiryindex",
    ]
    if listen:
        node.address = endpoint()
        while node.address == node.rpc:
            node.address = endpoint()
        args.append(f"--listen={node.address}")
    else:
        args.append("--nolisten")
    if reindex:
        args.append("--reindex-expiry")

    print(f"Starting {node.name}", flush=True)
    with tempfile.TemporaryFile() as log:
        node.process = subprocess.Popen(
            args, cwd=directory, env=node.env, stdout=log, stderr=subprocess.STDOUT,
        )
        try:
            # Verify local recovery before a peer can repair missing history.
            recovered = node.wait("getblockcount")
            if node.call("getconnectioncount") != 0:
                raise RuntimeError(f"{node.name} connected before local recovery was verified")
            if recovered != height:
                raise RuntimeError(f"{node.name} expected offline height {height}, got {recovered}")
            yield node
            node.call("stop")
            if node.process.wait(timeout=options.timeout):
                raise RuntimeError(f"{node.name} shutdown failed")
        except BaseException:
            if node.process.poll() is None:
                node.process.terminate()
                try:
                    node.process.wait(timeout=10)
                except subprocess.TimeoutExpired:
                    node.process.kill()
                    node.process.wait()
            log.seek(max(0, log.tell() - 1500))
            print(f"Last output from {node.name}:\n{log.read().decode(errors='replace')}",
                  file=sys.stderr)
            raise


def snapshot(node, height):
    tip = node.call("getbestblockhash")
    stats = node.call("getexpiryindexstats")
    commitment = node.call("getexpirycommitment")
    plan = node.call("getreapplan")
    if (stats["disabled"] or stats["tip_height"] != height or
            not 0 < stats["total_expiry_keys"] <= stats["total_utxos"]):
        raise RuntimeError(f"{node.name} inconsistent expiry index: {stats}")
    if (not commitment["enabled"] or not commitment["active"] or
            not commitment["root"] or commitment["tip_hash"] != tip or
            commitment["tip_height"] != height):
        raise RuntimeError(f"{node.name} inconsistent commitment: {commitment}")
    if (plan["height"] != height + 1 or not plan["enabled"] or not plan["active"] or
            plan["picked"] <= 0 or not plan["marker_hash"]):
        raise RuntimeError(f"{node.name} inconsistent REAP plan: {plan}")
    # The first mainnet candidate did not report these two hashes.
    fallback = tip if node.version == "old" else None
    if stats.get("tip_hash", fallback) != tip or plan.get("parent_hash", fallback) != tip:
        raise RuntimeError(f"{node.name} index or REAP plan does not match {tip}")

    block = node.call("getblock", tip)
    tx = node.call("getrawtransaction", block["tx"][0], 1)
    if (block["height"] != height or block["hash"] != tip or
            tx["txid"] != block["tx"][0] or tx["blockhash"] != tip):
        raise RuntimeError(f"{node.name} transaction index does not match {tip}")
    if height == WINDOW + 1:
        first = node.call("getblock", node.call("getblockhash", 1))
        if len(block["tx"]) != 2:
            raise RuntimeError(f"{node.name} expected a coinbase and first REAP")
        reap = node.call("getrawtransaction", block["tx"][1], 1)
        if (reap["txid"] != block["tx"][1] or reap["blockhash"] != tip or
                reap["version"] != 3 or
                len(reap["vin"]) != 1 or reap["vin"][0]["vout"] != 0 or
                reap["vin"][0]["txid"] != first["tx"][0]):
            raise RuntimeError(f"{node.name} first REAP did not spend the first coinbase")
    return {
        "height": height, "tip": tip, "root": commitment["root"],
        "utxos": stats["total_utxos"], "expiry_keys": stats["total_expiry_keys"],
        "plan": {key: plan[key] for key in
                 ("picked", "tax_total", "refund_total", "est_weight", "marker_hash")},
    }


def check(stage, height, *nodes, expected=None):
    for node in nodes:
        node.wait("getblockcount", height)
        actual = snapshot(node, height)
        if expected is None:
            expected = actual
        elif actual != expected:
            raise RuntimeError(f"{stage}: {node.name} disagrees at {height}\n"
                               f"expected {expected}\nreceived {actual}")
    print(stage, json.dumps(expected), flush=True)
    return expected


def check_monitor(root, options, first, second, height):
    """Use two running candidate processes to check the operator data format."""
    from phase6.check_observation import check_sample

    run_id = f"regtest-{height}"
    commit = options.monitor_commit
    monitor = Path(__file__).resolve().parent / "phase6" / "monitor_mainnet72h_sync.sh"
    # Keep host configuration and operator output destinations out of the lab.
    env = dict(first.env, BTCCTL_CONFIG="", S3_URI="")
    subprocess.run([
        "bash", monitor, "--strict", "--network=obtcregtest",
        "--btcctl", options.new_ctl, "--notls", f"--rpcuser={root.name}",
        "--rpcpass=regtest", "--outdir", root, "--run-id", run_id,
        f"--node={first.home.name}|{first.rpc}|validator|{commit}",
        f"--node={second.home.name}|{second.rpc}|validator|{commit}",
    ], env=env, cwd=root, text=True, capture_output=True, check=True, timeout=options.timeout)
    sample, = (root / run_id / "automation").iterdir()
    _, state, _ = check_sample(sample, run_id, "obtcregtest", commit)
    if state.height != height or state.tip != first.call("getblockhash", height):
        raise RuntimeError(f"monitor did not capture the expected block at {height}")
    print(f"Verified one two-node regtest sample at height {height}.", flush=True)


def check_activation(root, options):
    """Sample inactive, active-next and active RPC responses before expiry."""
    root.mkdir()
    with running(root / "observer", options, "new", listen=True) as source, \
            running(root / "fresh", options, "new") as peer:
        peer.join(source)
        previous = 0
        # The regtest commitment activates at 110. No output expires until 145.
        for height in (108, 109, 110):
            source.mine(height - previous)
            peer.wait("getblockcount", height)
            check_monitor(root, options, source, peer, height)
            previous = height


def check_late_upgrade(root, options, observer, fresh, restored, before):
    """Upgrade an MC1 database that already processed several expiry periods."""
    # The first upgrade was before the first REAP spend. Keep a second
    # closed MC1 database intact and only upgrade its copy this time.
    height = before["height"]
    target = root / "late" / "target"
    shutil.copytree(restored / "data", target / "data")
    with running(target, options, "new", height=height) as upgraded:
        check("Reopened existing expiry history", height, upgraded, expected=before)
        upgraded.join(observer)
        upgraded.mine(WINDOW)
        height += WINDOW
        after = check("After another expiry period", height, upgraded, fresh, observer)

    with running(restored, options, "old", height=before["height"]) as old:
        check("Reopened late backup", before["height"], old, expected=before)
        old.join(observer)
        check("Late rollback caught up", height, old, expected=after)
        old.mine(1)
        with running(target, options, "new", height=height) as restarted:
            check("Offline candidate restart", height, restarted, expected=after)
            restarted.join(observer)
            check("Old miner extended chain", height + 1, old, observer, fresh, restarted)


def exercise(root, options):
    if options.monitor_commit:
        check_activation(root / "activation", options)

    target = root / "target"
    backup = root / "backup"
    restored = root / "restored"
    with running(root / "observer", options, "old", listen=True) as observer:
        observer.mine(WINDOW)
        with running(target, options, "old") as old:
            old.join(observer)
            before = check("Before upgrade", WINDOW, observer, old)
            if before["plan"]["picked"] != 1:
                raise RuntimeError("expected a single expiring output before upgrade")
        shutil.copytree(target / "data", backup)

        with running(target, options, "new", height=WINDOW) as upgraded:
            check("Reopened old database", WINDOW, upgraded, expected=before)
            upgraded.join(observer)
            upgraded.mine(1)
            check("First expiry", WINDOW + 1, upgraded, observer)
            observer.mine(WINDOW - 1)
            check("Mixed versions", 2 * WINDOW, observer, upgraded)
            upgraded.mine(options.height - 2 * WINDOW)
            last = check("Before cold sync", options.height, upgraded, observer)

        with running(root / "fresh", options, "new") as fresh:
            fresh.join(observer)
            check("Cold sync", options.height, fresh, expected=last)
            with running(target, options, "new", height=options.height, reindex=True) as rebuilt:
                check("Rebuilt expiry index", options.height, rebuilt, expected=last)
                if options.monitor_commit:
                    rebuilt.join(observer)
                    check_monitor(root, options, fresh, rebuilt, options.height)

            # Never open upgraded data with the old binary. Verify the backup
            # before connecting so a fresh download cannot hide a bad restore.
            shutil.copytree(backup, restored / "data")
            with running(restored, options, "old", height=WINDOW) as old:
                check("Restored old backup", WINDOW, old, expected=before)
                old.join(observer)
                check("Caught up", options.height, old, expected=last)
                fresh.mine(1)
                mature = check("After rollback", options.height + 1, fresh, observer, old)

            check_late_upgrade(root, options, observer, fresh, restored, mature)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for version in ("old", "new"):
        for program in ("node", "ctl"):
            parser.add_argument(f"--{version}-{program}", type=executable, required=True)
    parser.add_argument("--height", type=int, default=3 * WINDOW,
                        help="height for cold sync and index rebuild (default: 432)")
    parser.add_argument("--monitor-commit", help="collect two-node samples tagged with this candidate commit")
    parser.add_argument("--timeout", type=int, default=120,
                        help="seconds per RPC, shutdown or synchronization wait")
    options = parser.parse_args()
    if options.height <= 2 * WINDOW or options.timeout < 1:
        parser.error("--height must exceed 288 and --timeout must be positive")
    if options.old_node.samefile(options.new_node):
        parser.error("select distinct old and new node executables")
    try:
        with tempfile.TemporaryDirectory(prefix="obtc-upgrade-") as directory:
            exercise(Path(directory), options)
    except subprocess.CalledProcessError as error:
        sys.exit(f"{error.cmd[0]} failed: {error.stderr.strip()}")
    except subprocess.TimeoutExpired as error:
        sys.exit(f"Timed out after {error.timeout} seconds waiting for {error.cmd[0]}")
    except (RuntimeError, OSError, ValueError, KeyError, TypeError, IndexError) as error:
        sys.exit(f"Upgrade check failed: {error}")
    print("Node upgrade and rollback passed.")


def interrupted(signum, frame):
    # Unwind running() and TemporaryDirectory when a job is cancelled.
    sys.exit(128 + signum)


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, interrupted)
    main()
