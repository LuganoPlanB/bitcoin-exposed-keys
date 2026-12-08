# Scan guide

Scan against a fully synced archival Bitcoin Roots or Bitcoin Core node with JSON-RPC 2.0 support. The scanner reads blocks in chain order and writes the index to a local SQLite file.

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

## Resume and validate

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
