# Export to PostgreSQL

Use `export-to-pgsql` to take a queryable snapshot of a database created by
`bitcoin-exposed-keys scan`. The export runs without a Bitcoin node and opens
the SQLite file read-only. PostgreSQL 17 is covered by the integration fixture.

For an index that updates directly in PostgreSQL and resumes scanning there,
see the [direct PostgreSQL scan guide](./scan.md#scan-directly-into-postgresql).

## Connect and export

Use an existing PostgreSQL database and a role with `CONNECT` and `CREATE`
privileges on that database. The connecting role owns the new schema.

```sh
PGHOST=localhost PGUSER=bitcoin_exporter PGDATABASE=bitcoin_analytics \
  bitcoin-exposed-keys export-to-pgsql \
  -db /path/to/exposed-keys.sqlite -schema bitcoin_exposed_keys
```

| Option | Behavior |
| --- | --- |
| `-db FILE` | Path to the existing scanner database. Defaults to `exposed-keys.sqlite`. |
| `-dsn CONNECTION` | PostgreSQL URI or keyword/value connection string. A nonempty flag takes precedence over `DATABASE_URL`. PostgreSQL connection variables such as `PGHOST`, `PGPORT`, `PGUSER`, and `PGDATABASE` supply defaults. |
| `-schema NAME` | New schema in the target database. Defaults to `bitcoin_exposed_keys`. |
| `-exposed-only` | Include only UTXOs locked to exposed scripts. Both modes retain the same public keys, evidence, and exposed balances. |

For password authentication, you can use a PostgreSQL password file selected by
`PGPASSFILE`. For remote connections, set `PGSSLMODE=verify-full` or the
equivalent in the connection string and configure the server CA. See the
[PostgreSQL connection environment](https://www.postgresql.org/docs/17/libpq-envars.html).

The exporter pins one committed SQLite checkpoint and streams rows using
PostgreSQL binary COPY. It computes balances and builds the query indexes
before committing the schema. Progress and the exported height are printed to
standard error. A copy or index failure rolls back the new schema.

## Check the snapshot

```sql
SELECT network, tip_height, encode(tip_hash, 'hex') AS tip_hash,
       to_timestamp(tip_time) AS block_time, exposed_only, exported_at
FROM bitcoin_exposed_keys.scan_status;
```

Compare the tip hash with `bitcoin-exposed-keys status -db /path/to/exposed-keys.sqlite`
when both refer to the same committed checkpoint. On a full export, you can also
compare `SELECT count(*), sum(sats) FROM bitcoin_exposed_keys.coins;` with the
equivalent SQLite query. Use the same checkpoint for both totals.

## Tables and formats

| Table | Contents |
| --- | --- |
| `scan_status` | Chain, genesis hash, committed tip height/hash/time, source undo floor, whether `-exposed-only` was used, and when the export started. |
| `blocks` | Indexed block height, hash, and Unix header time. |
| `public_keys` | Numeric key ID, 32-byte x-coordinate, and first observed height. |
| `key_observations` | First evidence per locking script, exact key bytes, and evidence kind. Includes key ID, address when available, height, txid, and position. The position is a vout for output evidence and a vin for spend evidence. |
| `key_aliases` | On-chain funding matches derived from observed keys. The height is when the relationship was first recognized. |
| `coins` | Confirmed outpoints by `(txid, vout)` with script, address when recognized, satoshis, creation height, and coinbase flag. A full export includes unexposed outpoints. |
| `exposed_balances` | One precomputed row per exposed locking script with address, UTXO count, total satoshis, immature coinbase satoshis at the next block, and oldest unspent height. |

The export keeps zero-balance exposed scripts. Bare scripts can have a null
address. Amounts are integer satoshis, heights and positions are zero-based, and
`oldest_utxo_height` is null at scripts without UTXOs. Balances belong to
locking scripts. See [Reading balances](./reference.md#reading-balances) for
how to interpret an association between a key and a balance.

PostgreSQL stores hashes and txids as `bytea` in the display order used by
`bitcoin-cli`. SQLite stores them in wire order. Public keys and scripts retain
their original bytes. Use `decode(hex_value, 'hex')` on query inputs and
`encode(txid, 'hex')` for display. Internal reuse candidates and reorg undo
records stay in the scanner database.

## Look up an address or txid

Bind the canonical address or the display-order transaction ID as `$1`. Amounts
are in satoshis. Use exact addresses, including their case.

```sql
SELECT balance_sats, utxos, immature_coinbase_sats
FROM bitcoin_exposed_keys.exposed_balances
WHERE address = $1;

SELECT encode(txid, 'hex') AS txid_hex, vout, sats, height
FROM bitcoin_exposed_keys.coins
WHERE address = $1
ORDER BY sats DESC, txid DESC, vout DESC
LIMIT 50;

SELECT vout, address, sats, height
FROM bitcoin_exposed_keys.coins
WHERE txid = decode($1, 'hex')
ORDER BY vout;

SELECT kind, address, height, position, encode(key_bytes, 'hex') AS public_key
FROM bitcoin_exposed_keys.key_observations
WHERE txid = decode($1, 'hex');
```

The txid searches cover current outpoints and recorded first observations.
For an address linked through key reuse, join `key_aliases.key_id` to
`key_observations.key_id` to find evidence on other scripts.

## Page by satoshi amount

For named exposed balances, use the last row's `balance_sats` and `id` as the
next-page cursor. The ID breaks ties at the same amount. Keep the same schema
and filters for every page.

```sql
-- First page
SELECT id, address, balance_sats, utxos
FROM bitcoin_exposed_keys.exposed_balances
WHERE address IS NOT NULL
ORDER BY balance_sats DESC, id DESC
LIMIT 50;

-- Later pages, with the previous page's last amount and ID
SELECT id, address, balance_sats, utxos
FROM bitcoin_exposed_keys.exposed_balances
WHERE address IS NOT NULL AND (balance_sats, id) < ($1, $2)
ORDER BY balance_sats DESC, id DESC
LIMIT 50;
```

To page through UTXOs for one address, bind the address as `$1`, then use the
previous page's last satoshi amount, display-order txid, and vout as `$2`,
`$3`, and `$4`. For the first page, start with the address lookup above.

```sql
SELECT encode(txid, 'hex') AS txid_hex, vout, sats, height
FROM bitcoin_exposed_keys.coins
WHERE address = $1 AND (sats, txid, vout) < ($2, decode($3, 'hex'), $4)
ORDER BY sats DESC, txid DESC, vout DESC
LIMIT 50;
```

The export builds B-tree indexes for address and txid lookups and for both sort
orders. The UTXO order also has a global index for pages across all addresses.
Use the indexed binary column in filters and sort expressions. Format hash
strings in the SELECT list.

## Refresh, share, and size the export

For a later checkpoint, export to a fresh schema such as
`bitcoin_exposed_keys_h900000`, check its tip, then point readers at it. An
export to an existing schema fails and preserves it. Keep cursor values within
the schema that produced them.

To grant a reader access, run these statements as the schema owner or a
database administrator. The reader role must already exist and be able to
connect to the database.

```sql
GRANT USAGE ON SCHEMA bitcoin_exposed_keys TO bitcoin_reader;
GRANT SELECT ON ALL TABLES IN SCHEMA bitcoin_exposed_keys TO bitcoin_reader;
```

A full export needs space for the PostgreSQL tables, indexes, temporary sort
files, and WAL. Use `-exposed-only` to reduce the UTXO table and its indexes.
Keeping multiple snapshots uses space for each schema.

During the COPY phase, the long SQLite read transaction can hold back WAL
reclamation if the scanner keeps writing. For a large export, pause the scan
or export from a consistent SQLite backup. The exporter releases its SQLite
snapshot before PostgreSQL builds the balance table and indexes.
