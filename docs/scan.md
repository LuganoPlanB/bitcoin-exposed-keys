# Scan guide

Scan against a fully synced archival Bitcoin Roots or Bitcoin Core node with JSON-RPC 2.0 support. The scanner reads blocks in chain order and writes the index to SQLite or PostgreSQL.

## Configure the node

Set these options in `bitcoin.conf` and start `bitcoind`:

```ini
server=1
prune=0
```

In `bitcoin-cli getblockchaininfo`, check that `pruned` and `initialblockdownload` are both `false`. A previously pruned node needs to reacquire the full chain. The scan uses `getblockchaininfo`, `getblockhash`, and `getblock` at verbosity `0`. It needs neither a transaction index nor access to a wallet.

## Start the scan

```sh
bitcoin-exposed-keys scan -chain main -db /path/on/ssd/exposed-keys.sqlite \
  -rpc http://127.0.0.1:8332 -cookie "$HOME/.bitcoin/.cookie"
```

Change the RPC URL and cookie path to match your node. For username and password authentication, set `BITCOIN_RPC_USER` and `BITCOIN_RPC_PASSWORD` and omit `-cookie`. Use HTTPS or an SSH tunnel when the node is remote.

For a small first run, add `-end-height 10000`. Omit it on a later run to extend the same database to the validated height reported by the node at startup.

## Scan directly into PostgreSQL

Use an existing PostgreSQL database and a role with `CONNECT`, `CREATE`,
and `TEMPORARY` privileges on it. The scanner uses one PostgreSQL session
for an entire run, so connect directly or use a pool with session affinity.

```sh
bitcoin-exposed-keys scan -chain main \
  -db 'postgresql:///bitcoin_analytics' -schema bitcoin_exposed_keys_live
```

Both `postgresql://` and `postgres://` URLs work. The example uses a local
socket and the usual PostgreSQL client authentication. The Bitcoin node
settings are the same as for SQLite. PostgreSQL's `-schema` option defaults
to `bitcoin_exposed_keys_live`, and `-cache-mib` applies only to SQLite.
Use a password file via `PGPASSFILE` for password authentication. For a remote
server, set `sslmode=verify-full` and configure its CA.

Each block batch writes the UTXOs, key evidence, reorg undo records, and
checkpoint in one transaction. One scanner can write to a schema at a time.
After Ctrl-C, rerun with the same database and schema to resume at the next
block after the last commit. The same `-undo-depth` setting and retained
reorg floor apply as with SQLite. Use a fresh scanner schema to start at
genesis, including when a separate export schema already exists.

Use PostgreSQL to inspect the live checkpoint and page through the coins.
Hashes in PostgreSQL use the display byte order of `bitcoin-cli`.

```sql
SELECT network, tip_height, encode(tip_hash, 'hex') AS tip_hash, undo_floor
FROM bitcoin_exposed_keys_live.scan_status;

SELECT encode(txid, 'hex') AS txid_hex, vout, address, sats
FROM bitcoin_exposed_keys_live.coins
ORDER BY sats DESC, txid DESC, vout DESC
LIMIT 50;
```

The live schema has the same indexed evidence and outpoint tables as an
export. Its `exposed_balances` view computes balances from the current
UTXOs. A full live balance ranking aggregates those rows at query time.
For recurring global rankings, you can materialize and index that view
separately. The SQLite JSON query commands continue to take SQLite files.

Direct scanning avoids keeping an intermediate SQLite copy. Plan PostgreSQL
space for the UTXO and exposure tables, indexes, retained undo, and WAL. The
scan still reads each block from the archival node.

## Resume and validate a SQLite scan

Interrupt with Ctrl-C and rerun the same command to continue from the last committed batch. The scanner rolls back reorganized blocks within its retained undo history, which defaults to 288 blocks. A fork below the database's `undo_floor` requires a fresh scan.

```sh
bitcoin-exposed-keys status -db /path/on/ssd/exposed-keys.sqlite
```

Compare `SELECT count(*), sum(sats) FROM coins;` with your node's `gettxoutsetinfo none` at the **same block hash**. SQLite reports satoshis and the node reports `total_amount` in BTC.

## Storage and transport

Use an SSD with space for all confirmed UTXOs, observed keys and their indexes. The default configuration runs 4 block readers, commits 8 blocks per SQLite transaction, and uses a 256 MiB SQLite page cache. Keep the WAL sidecar with an active database and use SQLite backup to copy it while the writer runs.

For faster local block transfer, enable `rest=1` and add `-transport rest` to the scan command. RPC still supplies chain hashes and REST serves the binary blocks. Keep the REST interface local to a trusted network because it is unauthenticated.

See the [reference](./reference.md) to interpret the database and query a committed snapshot.
Use the [PostgreSQL export](./postgresql.md) to query a snapshot from PostgreSQL.
