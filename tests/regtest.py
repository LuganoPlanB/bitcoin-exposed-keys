"""Exercise the CLI against a disposable, offline Bitcoin Roots or Core regtest node."""

import json
from decimal import Decimal
import os
from pathlib import Path
import socket
import sqlite3
import subprocess
import sys
import tempfile


def fixture(scanner, bitcoind, bitcoin_cli, root):
    datadir = root / "node"
    datadir.mkdir()
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        port = sock.getsockname()[1]
    command = [f"-datadir={datadir}", "-regtest", f"-rpcport={port}"]
    with (root / "node.log").open("w") as log:
        node = subprocess.Popen(
            [bitcoind, *command, "-listen=0", "-networkactive=0", "-rest=1",
             "-fallbackfee=0.00002000", "-printtoconsole"],
            stdout=log, stderr=subprocess.STDOUT,
        )

        def cli(*args):
            result = subprocess.check_output(
                [bitcoin_cli, *command, "-rpcwait", "-rpcwaittimeout=20", *map(str, args)],
                text=True, timeout=30,
            ).strip()
            try:
                return json.loads(result, parse_float=Decimal)
            except json.JSONDecodeError:
                return result

        try:
            cli("createwallet", "fixture")
            version = cli("getnetworkinfo")["subversion"]
            mining = cli("getnewaddress", "", "legacy")
            funded_key = cli("getnewaddress", "", "bech32")
            destination = cli("getnewaddress", "", "bech32m")
            cli("generatetoaddress", 105, mining)
            funding = cli("sendtoaddress", funded_key, 5)
            cli("sendtoaddress", funded_key, 3)
            block = cli("generatetoaddress", 1, mining)[0]
            prev = cli("getrawtransaction", funding, "true", block)
            output = next(out for out in prev["vout"] if out["scriptPubKey"].get("address") == funded_key)
            inputs = json.dumps([{"txid": funding, "vout": output["n"]}])
            raw = cli("createrawtransaction", inputs, json.dumps({destination: 4.99}))
            signed = cli("signrawtransactionwithwallet", raw)
            assert signed["complete"]
            cli("sendrawtransaction", signed["hex"])

            db = root / "scan.sqlite"

            def scan(transport, expected_witness_sats, expected_taproot_sats):
                env = os.environ.copy()
                env.pop("BITCOIN_RPC_USER", None)
                env.pop("BITCOIN_RPC_PASSWORD", None)
                subprocess.run([
                    scanner, "scan", "-db", str(db), "-chain", "regtest", "-undo-depth", "10",
                    "-rpc", f"http://127.0.0.1:{port}", "-cookie", str(datadir / "regtest" / ".cookie"),
                    "-transport", transport,
                ], env=env, check=True, timeout=60)
                stats = cli("gettxoutsetinfo", "none")
                status = json.loads(subprocess.check_output([scanner, "status", "-db", str(db)], text=True))
                assert status["tip_height"] == stats["height"] and status["tip_hash"] == stats["bestblock"]
                with sqlite3.connect(f"{db.as_uri()}?mode=ro", uri=True) as conn:
                    height, wire_hash = conn.execute("SELECT tip_height, tip_hash FROM scan_status").fetchone()
                    assert height == stats["height"] and wire_hash[::-1].hex() == stats["bestblock"]
                    sats, count = conn.execute("SELECT sum(sats), count(*) FROM coins").fetchone()
                    assert sats == int(stats["total_amount"] * 100_000_000) and count == stats["txouts"]
                    for address, expected in ((funded_key, expected_witness_sats), (destination, expected_taproot_sats)):
                        row = conn.execute(
                            "SELECT balance_sats FROM exposed_balances WHERE address = ?", (address,)
                        ).fetchone()
                        assert row == (None if expected is None else (expected,)), (address, row, expected)
                        rows = json.loads(subprocess.check_output(
                            [scanner, "addresses", "-db", str(db), "-address", address], text=True,
                        ))
                        assert [row["balance_sats"] for row in rows] == ([] if expected is None else [expected])
                    assert conn.execute("PRAGMA integrity_check").fetchone() == ("ok",)

            scan("rpc", None, None)
            spent_block = cli("generatetoaddress", 1, mining)[0]
            scan("rest", 300_000_000, 499_000_000)
            cli("invalidateblock", spent_block)
            scan("rest", None, None)
            cli("reconsiderblock", spent_block)
            scan("rpc", 300_000_000, 499_000_000)
            print(f"{version} fixture passed: RPC and REST, mempool exclusion, UTXO parity, reorg and resume")
        finally:
            node.terminate()
            try:
                node.wait(timeout=20)
            except subprocess.TimeoutExpired:
                node.kill()
                node.wait()


if __name__ == "__main__":
    if len(sys.argv) != 4:
        sys.exit("usage: regtest.py SCANNER BITCOIND BITCOIN_CLI")
    binaries = [str(Path(binary).resolve(strict=True)) for binary in sys.argv[1:]]
    with tempfile.TemporaryDirectory(prefix="exposed-keys-regtest-") as directory:
        fixture(*binaries, Path(directory))
