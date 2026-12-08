# Reference

## Public-key evidence

| Source | Evidence recorded |
| --- | --- |
| Locking scripts | P2PK, bare multisig, literal public keys beside signature-check opcodes, and valid x-only Taproot output keys. |
| Spends | Hash-matched P2PKH and P2WPKH keys, including wrapped P2WPKH, and keys in committed P2SH redeem scripts and P2WSH witness scripts. |
| Taproot script paths | The internal key and recognized x-only signature keys in the committed tapscript. The scanner verifies the control block. |
| Reuse | Funded standard single-key hash scripts derived from an observed x-coordinate, considering supported encodings and both parities. The original bytes remain in `key_observations.key_bytes`. |

Coverage is limited to recognized patterns on the active chain. Unrevealed scripts and Taproot branches are outside that coverage, as are signature-based key recovery and arbitrary script execution. A committed script can reveal a key in a branch that never executed.

## Reading balances

Balances are sums of confirmed UTXOs **per locking script** at the database tip. A script can be associated with multiple public keys, so summing by key can count the same outpoint more than once. A key observation alone cannot establish ownership or spending authority.

Use `exposed_balances` for one row per exposed script. It keeps zero-balance scripts and reports immature coinbase satoshis separately. Scripts such as bare P2PK and bare multisig can have a null address. Timelocks and other script conditions are outside the balance calculation.

## JSON commands

Query commands open the SQLite database locally. `status` emits an object. List commands emit arrays and accept `-limit` and `-offset`. The default limit is 100 and `-limit 0` returns all matching rows.

| Command | Result |
| --- | --- |
| `status` | Network, genesis hash, committed tip and undo floor. |
| `addresses -address ADDRESS` | Balance and UTXO count for an exposed address. |
| `keys -address ADDRESS` | Unique x-coordinates related to the address by direct evidence or reuse. |
| `observations -address ADDRESS` | Direct evidence with exact key bytes, height, transaction and position. Use `-x HEX` to follow an observed key across scripts. |
| `utxos -address ADDRESS` | Confirmed outpoints for an exposed address. Use `-script HEX` for an exact locking script. |

```sh
bitcoin-exposed-keys status -db exposed-keys.sqlite
bitcoin-exposed-keys observations -db exposed-keys.sqlite -address "$address"
```

## SQLite

| Table or view | Contents |
| --- | --- |
| `scan_status` | Network, committed height, tip hash and undo floor. |
| `key_observations` | First evidence per exact locking script, observed key bytes and evidence kind. |
| `key_aliases` | Funded reuse matches for observed keys, keyed by script. |
| `coins` | All confirmed unspent outpoints at the committed tip. |
| `exposed_balances` | Deduplicated exposed scripts with UTXO counts and balances in satoshis. |

Transaction IDs and block hashes are stored as wire-order BLOBs. The JSON commands display them in the same order as `bitcoin-cli`.

See the [full schema](https://github.com/LuganoPlanB/bitcoin-exposed-keys/blob/main/schema.sql) and [repository documentation](https://github.com/LuganoPlanB/bitcoin-exposed-keys#sqlite-schema) for SQL examples and evidence position conventions.

## PostgreSQL

Use `export-to-pgsql` for a checkpoint in PostgreSQL with indexed address and
txid lookups. The [PostgreSQL guide](./postgresql.md) covers CLI options, tables,
hash byte order, and cursor pagination.
