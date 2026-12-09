# Bitcoin Exposed Keys

Scan the active Bitcoin chain from genesis and build a SQLite database of
public-key observations, related addresses, and confirmed UTXO balances. The
database includes observed scripts with zero balance, bare scripts without an
address, the first evidence transaction for each relationship, and individual
unspent outpoints. Amounts are exact integer satoshis.

[Project documentation](https://plan-b.foundation/bitcoin-exposed-keys/)

## Install on Linux x86_64

```sh
curl -fsSL https://plan-b.foundation/bitcoin-exposed-keys/install.sh | sh
```

The installer verifies the release archive's SHA-256 checksum and installs the
static executable, man page, and license notices under `~/.local`.
Set `PREFIX=/your/path` for the shell on the right side of the pipe to override
the destination. Use `sh -s -- v0.1.0` for a specific package version. Add
`~/.local/bin` to your `PATH` if needed and run `man bitcoin-exposed-keys`.
The [release page](https://github.com/LuganoPlanB/bitcoin-exposed-keys/releases)
also has the archive, checksum, and installer as separate downloads.

To build from source, use Go 1.24 or newer and a C compiler for CGO. The SQLite Go
driver builds its bundled SQLite.

```sh
go build -trimpath -o bitcoin-exposed-keys .
```

## Run on Bitcoin Roots or Bitcoin Core

Use a fully synced **archival** node with JSON-RPC 2.0 support. The same mainnet
`bitcoin.conf` settings work for Bitcoin Roots and Bitcoin Core.

```ini
server=1
prune=0
# Optional for faster local block transfer.
# rest=1
```

After starting `bitcoind`, check `bitcoin-cli getblockchaininfo`. For a fully
synced archival node, `pruned` and `initialblockdownload` should both be false.
A previously pruned node needs to reacquire the full chain before it can serve
the scan. Run the same command against either node.

```sh
bitcoin-exposed-keys scan -chain main -db /path/on/ssd/exposed-keys.sqlite \
  -rpc http://127.0.0.1:8332 -cookie "$HOME/.bitcoin/.cookie"
```

Choose the RPC port and data-directory cookie for the selected network or
configuration. For example, a default regtest node uses RPC port 18443 and
`~/.bitcoin/regtest/.cookie`. Alternatively, supply both `BITCOIN_RPC_USER`
and `BITCOIN_RPC_PASSWORD` in the environment and omit `-cookie`. For a remote
node, use HTTPS or forward its loopback RPC port over SSH. The scanner uses
`getblockchaininfo`, `getblockhash` and `getblock` at verbosity 0. Electrum,
transaction indexes, wallet access and private-key RPCs are unnecessary.
See the [Bitcoin Core JSON-RPC interface](https://github.com/bitcoin/bitcoin/blob/master/doc/JSON-RPC-interface.md).

For faster bulk transfer, enable `rest=1` on your local Roots or Core node and
add `-transport rest` to the scan command. RPC still supplies the active-chain
hashes. The block payloads arrive as binary through `/rest/block/<hash>.bin`
without RPC's hex expansion. Keep REST on a trusted local interface because the
REST routes are unauthenticated. See the [Roots REST interface](https://plan-b.foundation/bitcoin-roots/doc/REST-interface)
and [Core REST interface](https://github.com/bitcoin/bitcoin/blob/master/doc/REST-interface.md).

The Roots.4 Electrum listener is useful for history or balances of a **known**
script hash. Discovering previously unknown keys requires traversing every
confirmed transaction and its witness data. Electrum serves headers and
script-index queries. The block interface gives the scanner whole transactions
in chain order without one query per transaction or script. See the
[Roots Electrum documentation in the release tree](https://github.com/luganoplanb/bitcoin-roots/blob/v32.1-roots.4/doc/roots-electrum.md).

### First run, restart, and tuning

- By default the scan stops at the validated block height the node reports at
  startup. Use `-end-height 10000` for a small first run, then omit that option
  to extend the same file. `scan_status` records the committed block and hash.
- Interrupt with Ctrl-C and rerun the same command to continue from the last
  committed batch. Each batch commits balances and key observations together.
  A later run rolls back recent orphaned blocks and indexes their replacements.
  By default it keeps undo for up to 288 blocks. A fork below the recorded
  `undo_floor` requires a fresh database. Increasing `-undo-depth` retains
  more future history.
- Use an SSD with ample free space. SQLite keeps a working set of **all**
  confirmed UTXOs plus observed keys and compact derived digest indexes.
  The mainnet size and duration depend on your chain height and storage
  performance. Measure both before allocating a fixed budget.
- The defaults use 4 concurrent block readers, 8 blocks per SQLite transaction,
  and a 256 MiB SQLite page cache. On a dedicated node with fast storage, try
  `-workers 8 -batch 16 -cache-mib 1024`. SQLite has one writer. The scanner
  prefetches the next batch during writes and keeps transaction data bounded
  by the batch size. Readers can use the database during a scan. Keep the
  SQLite WAL sidecar with the database while the writer is running and use the
  SQLite backup command if copying a live database.
- For an independent check, run `SELECT count(*), sum(sats) FROM coins;` and
  compare with `gettxoutsetinfo none` at the **same block hash**. The RPC
  reports BTC for `total_amount`. Its scan also incurs disk I/O.

## What counts as exposure

- **Locking script** evidence includes P2PK, bare multisig, and literal
  public keys adjacent to signature-check opcodes. A valid x-only Taproot
  output key is public as soon as the output appears.
- **Spend** evidence includes hash-matched P2PKH, P2WPKH, and wrapped P2WPKH
  keys, as well as keys in revealed P2SH redeem scripts and P2WSH witness
  scripts. The scanner checks each wrapper's commitment against the spent
  output. A Taproot script-path spend can reveal the internal key and
  literal x-only signature keys in a committed tapscript. The scanner
  verifies the Taproot control block and supports an annex.
- **Key reuse** is recorded separately. For each exposed x-coordinate, the
  scanner checks standard single-key hash scripts derived from both parities
  and supported encodings. A reused script is recorded if it has an unspent
  output at key discovery or receives an output afterwards. The two
  parities represent opposite curve points sharing the same x-coordinate.
  Query the exact on-chain encoding in `key_observations.key_bytes`.
- Analysis covers these recognized patterns. Arbitrary script execution and
  stack analysis, public-key recovery from signatures, keys hidden in
  arbitrary data, unexecuted Taproot branches, and off-chain keys are outside
  its scope. A script commitment can expose a key in a branch without telling
  you whether that branch executed. A P2SH or P2WSH script that was never
  revealed can still contain unknown keys. History includes only blocks on the
  active chain, including coinbase outputs, with the genesis subsidy excluded
  from the UTXO set.
- A balance belongs to a **locking script**. A key observation does not
  establish wallet ownership or unilateral signing authority. In particular,
  several keys can be associated with the same multisig or Taproot output.
  Use `exposed_balances` for deduplicated script totals. It includes immature
  coinbase outputs and breaks them out separately. Other script conditions
  such as timelocks are outside the balance calculation.

## JSON commands

Query commands read an existing database without connecting to a node.
`status` emits one JSON object. The list commands emit JSON arrays and accept
`-limit` and `-offset`. The default limit is 100. Use `-limit 0` for all matching
rows. Amounts are integer satoshis and transaction IDs use the same byte order
as `bitcoin-cli`. Query and scan errors are written to standard error.

| Command | Result |
| --- | --- |
| `status` | Network, genesis hash, committed tip and undo floor. |
| `addresses [-address ADDRESS] [-min-sats N]` | Exposed addresses, highest confirmed balance first, including unspent counts and immature coinbase amounts. |
| `keys [-address ADDRESS] [-x HEX]` | Unique exposed x-coordinates and first observed height. The address filter includes observed and reuse matches. |
| `observations [-address ADDRESS] [-x HEX]` | On-chain evidence with exact key bytes, script, evidence kind, height, transaction and position. The address filter matches direct evidence. Use the x-coordinate to trace reuse to evidence on another address. |
| `utxos -address ADDRESS` or `utxos -script HEX` | Confirmed outpoints for an exposed address or for any exact locking script, newest first. |

```sh
bitcoin-exposed-keys status -db exposed-keys.sqlite
bitcoin-exposed-keys addresses -db exposed-keys.sqlite -min-sats 1 -limit 20
bitcoin-exposed-keys keys -db exposed-keys.sqlite -address "$address"
bitcoin-exposed-keys observations -db exposed-keys.sqlite -x "$key_x" -limit 0
bitcoin-exposed-keys utxos -db exposed-keys.sqlite -address "$address"
```

Use a specific address or key when investigating a single result. Sorting all
mainnet addresses by balance can take substantially longer than a targeted
lookup. Pagination is ordered by the query's sort keys within each snapshot.
Pause scans or query a backup if exporting multiple pages of a moving tip.

## SQLite schema

`script`, hashes, and keys are BLOBs. Scripts and keys have their original byte
order. `txid`, genesis and block hashes use Bitcoin wire order, so reverse their
bytes before comparing to the hex strings displayed by `bitcoin-cli`.
`height`, `vout`, and evidence positions are zero-based. Block time is Unix
seconds. Addresses use the node's network encoding.

| Table or view | Contents |
| --- | --- |
| `scan_status` | View with network, genesis hash, committed tip height/hash/time, and undo floor. |
| `blocks` | One row per indexed block with its height, hash and header time. |
| `public_keys` | One row per observed 32-byte x-coordinate, with a joinable `id` and its first evidence height. |
| `key_observations` | First evidence per locking `script`, exact `key_bytes` and `kind`. Includes `key_id`, address when standardized, height, and transaction. `position` is a vout for `output_script` and `taproot_output`, and a vin for the other kinds. |
| `key_aliases` | On-chain funding matches derived from observed keys. `script` and `address` identify the funded lock. `height` is when the relationship was first recognized. |
| `coins` | All current confirmed UTXOs at the database tip. Each row has an outpoint, exact script, satoshis, creation height and a coinbase flag. |
| `exposed_scripts` | Distinct locking scripts with an observation or recognized reuse. Bare P2PK and bare multisig have a null address. |
| `exposed_balances` | One row per exposed locking script with address, UTXO count, total satoshis, immature coinbase satoshis at the next block, and oldest unspent coin height. |
| `key_candidates` | Digest index for derived single-key formats. `wrapped=1` means a P2SH-P2WPKH script hash. Rows are candidates for reuse and can exist even when their addresses have no chain activity. |
| `chain_state`, `coin_undo` | Scan identity, retained rewind floor, and recent per-outpoint before-images used to recover from reorganizations. |

### Queries

Open the file read-only for analysis.

```sh
sqlite3 -readonly /path/on/ssd/exposed-keys.sqlite
```

```sql
.headers on
.mode column
SELECT network, tip_height, tip_time, undo_floor FROM scan_status;

-- Largest confirmed balances at exposed addresses.
SELECT address, balance_sats, utxos, immature_coinbase_sats
FROM exposed_balances
WHERE address IS NOT NULL AND balance_sats > 0
ORDER BY balance_sats DESC
LIMIT 20;

-- A targeted lookup uses the address and script indexes.
WITH scripts AS (
    SELECT script FROM key_observations WHERE address = 'REPLACE_WITH_ADDRESS'
    UNION
    SELECT script FROM key_aliases WHERE address = 'REPLACE_WITH_ADDRESS'
)
SELECT hex(s.script) AS script_hex, count(c.txid) AS utxos,
       coalesce(sum(c.sats), 0) AS balance_sats
FROM scripts s LEFT JOIN coins c ON c.script = s.script
GROUP BY s.script;

-- Public evidence for a particular address in chain order.
SELECT o.height, o.kind, hex(k.key_x) AS x_coordinate,
       hex(o.key_bytes) AS observed_key, hex(o.txid) AS txid_wire_order, o.position
FROM key_observations o JOIN public_keys k ON k.id = o.key_id
WHERE o.address = 'REPLACE_WITH_ADDRESS'
ORDER BY o.height, o.position;
```

An alias-only address has evidence on a different script. Join
`key_aliases.key_id` to `key_observations.key_id` to trace it.

## Export to PostgreSQL

Export one committed SQLite checkpoint to a new schema in an existing
PostgreSQL database. The export stores balances and builds indexes for
address lookups, txid lookups, and pagination by satoshi amount.

```sh
PGDATABASE=bitcoin_analytics bitcoin-exposed-keys export-to-pgsql \
  -db /path/to/exposed-keys.sqlite
```

Use `-schema` for a new snapshot name and `-exposed-only` for a smaller
set of UTXOs that preserves exposure evidence and balances. The
[PostgreSQL guide](https://plan-b.foundation/bitcoin-exposed-keys/postgresql.html)
covers connection settings, the exported schema, refreshes, and SQL examples.
The [guide source](docs/postgresql.md) is in this repository.

### Scan directly into PostgreSQL

Pass a PostgreSQL URL as `-db` to skip the local SQLite database. For example,
connect over a local PostgreSQL socket using your normal client credentials.

```sh
bitcoin-exposed-keys scan -chain main -db 'postgresql:///bitcoin_analytics'
```

The CLI creates a scanner schema named `bitcoin_exposed_keys_live` by default.
Use `-schema` to select another name. A fresh schema starts at genesis. After
Ctrl-C, rerun with the same database and schema to resume from the last
committed batch. See the [direct scan guide](docs/scan.md#scan-directly-into-postgresql)
for permissions, status and query examples.

## Local fixtures

`go test ./...` runs an offline chain fixture, including key templates,
numeric balances, malformed block handling, restart, and reorgs. An optional
integration fixture mines and spends on a disposable offline regtest node,
compares the database with `gettxoutsetinfo`, and checks a real rollback and
rescan over JSON-RPC and binary REST.

```sh
go build -trimpath -o bitcoin-exposed-keys .
python3 tests/regtest.py ./bitcoin-exposed-keys /path/to/bitcoind /path/to/bitcoin-cli
```

To run the PostgreSQL fixtures, set `BITCOIN_EXPOSED_KEYS_TEST_PG_DSN` to a
`postgresql://` URL for a test database that permits schema creation, then
run `go test -run TestPostgres -v ./...`.


## Release process

Main-branch releases use [ietf-tools/semver-action](https://github.com/ietf-tools/semver-action)
to derive the next tag from Conventional Commits. The initial comparison
starts at `v0.0.0`. The release workflow tests the source, packages a static
musl Linux x86_64 build, and publishes the archive, checksum, and installer.
Run `scripts/package-linux.sh v0.1.0 dist` to build the package locally using
`musl-gcc`. Set `CC` and `MUSL_LICENSE` for a custom musl toolchain. Set
`GO_LICENSE` if your Go distribution stores its license outside of `GOROOT`.

## Documentation site

Use Node.js 24 and run `npm ci` followed by `npm run docs:dev` for local edits.
Run `npm run docs:build` and `npm run docs:preview` to review the production
output, including `/bitcoin-exposed-keys/install.sh`. The build copies the
repository's `install.sh` to the root of the Pages artifact.

The [Pages workflow](.github/workflows/pages.yml) publishes site changes on
`main`. GitHub Pages uses the **GitHub Actions** publishing source.

## License

Copyright (C) 2026 by Plan-B foundation

Designed and maintained by Jaromil

Distributed under the [MIT License](LICENSE), matching Bitcoin Roots.
