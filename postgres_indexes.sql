ANALYZE key_observations;
ANALYZE key_aliases;
ANALYZE coins;

CREATE TABLE exposed_balances (
    id bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    script bytea NOT NULL,
    address text COLLATE "C",
    balance_sats bigint NOT NULL,
    utxos bigint NOT NULL,
    immature_coinbase_sats bigint NOT NULL,
    oldest_utxo_height integer
);

-- Deduplicate by locking script so multisig and repeated observations do not inflate balances.
WITH exposed AS (
    SELECT script, address FROM key_observations
    UNION
    SELECT script, address FROM key_aliases
)
INSERT INTO exposed_balances (script, address, balance_sats, utxos, immature_coinbase_sats, oldest_utxo_height)
SELECT e.script, e.address, COALESCE(SUM(c.sats), 0)::bigint, COUNT(c.txid),
       COALESCE(SUM(c.sats) FILTER (WHERE c.coinbase AND c.height + 100 > tip.tip_height + 1), 0)::bigint,
       MIN(c.height)
FROM exposed e
CROSS JOIN scan_status tip
LEFT JOIN coins c ON c.script = e.script
GROUP BY e.script, e.address;

ALTER TABLE blocks ADD PRIMARY KEY (height);
CREATE UNIQUE INDEX blocks_hash_idx ON blocks (hash);
ALTER TABLE public_keys ADD PRIMARY KEY (id);
CREATE UNIQUE INDEX public_keys_x_idx ON public_keys (key_x);
CREATE INDEX observations_key_idx ON key_observations (key_id);
CREATE INDEX observations_address_idx ON key_observations (address) WHERE address IS NOT NULL;
CREATE INDEX observations_txid_idx ON key_observations (txid);
CREATE INDEX aliases_key_idx ON key_aliases (key_id);
CREATE INDEX aliases_address_idx ON key_aliases (address);
ALTER TABLE coins ADD PRIMARY KEY (txid, vout);
CREATE INDEX coins_address_amount_idx ON coins (address, sats DESC, txid DESC, vout DESC) WHERE address IS NOT NULL;
CREATE INDEX coins_amount_idx ON coins (sats DESC, txid DESC, vout DESC);
CREATE INDEX balances_address_idx ON exposed_balances (address) WHERE address IS NOT NULL;
CREATE INDEX balances_amount_idx ON exposed_balances (balance_sats DESC, id DESC);

ANALYZE blocks;
ANALYZE public_keys;
ANALYZE exposed_balances;
