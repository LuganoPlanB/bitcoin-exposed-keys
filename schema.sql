PRAGMA application_id = 1113081137;
PRAGMA user_version = 1;

CREATE TABLE chain_state (
    singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
    network TEXT NOT NULL,
    genesis BLOB NOT NULL CHECK (length(genesis) = 32),
    undo_floor INTEGER NOT NULL
) STRICT;

CREATE TABLE blocks (
    height INTEGER PRIMARY KEY,
    hash BLOB NOT NULL CHECK (length(hash) = 32),
    time INTEGER NOT NULL
) STRICT;

CREATE TABLE coins (
    txid BLOB NOT NULL CHECK (length(txid) = 32),
    vout INTEGER NOT NULL,
    script BLOB NOT NULL,
    sats INTEGER NOT NULL CHECK (sats >= 0),
    height INTEGER NOT NULL,
    coinbase INTEGER NOT NULL CHECK (coinbase IN (0, 1)),
    PRIMARY KEY (txid, vout)
) STRICT, WITHOUT ROWID;

CREATE INDEX coins_script ON coins(script);

CREATE TABLE coin_undo (
    height INTEGER NOT NULL,
    txid BLOB NOT NULL,
    vout INTEGER NOT NULL,
    script BLOB,
    sats INTEGER,
    created_height INTEGER,
    coinbase INTEGER,
    PRIMARY KEY (height, txid, vout)
) STRICT, WITHOUT ROWID;

CREATE TABLE public_keys (
    id INTEGER PRIMARY KEY,
    key_x BLOB NOT NULL UNIQUE CHECK (length(key_x) = 32),
    first_height INTEGER NOT NULL
) STRICT;

CREATE INDEX public_keys_height ON public_keys(first_height);

CREATE TABLE key_observations (
    script BLOB NOT NULL,
    key_bytes BLOB NOT NULL,
    kind TEXT NOT NULL,
    key_id INTEGER NOT NULL REFERENCES public_keys(id) ON DELETE CASCADE,
    address TEXT,
    height INTEGER NOT NULL,
    txid BLOB NOT NULL,
    position INTEGER NOT NULL,
    PRIMARY KEY (script, key_bytes, kind)
) STRICT, WITHOUT ROWID;

CREATE INDEX observations_height ON key_observations(height);
CREATE INDEX observations_key ON key_observations(key_id);
CREATE INDEX observations_address ON key_observations(address) WHERE address IS NOT NULL;

CREATE TABLE key_candidates (
    digest BLOB NOT NULL CHECK (length(digest) = 20),
    wrapped INTEGER NOT NULL CHECK (wrapped IN (0, 1)),
    key_id INTEGER NOT NULL REFERENCES public_keys(id) ON DELETE CASCADE,
    PRIMARY KEY (digest, wrapped, key_id)
) STRICT, WITHOUT ROWID;

CREATE INDEX candidates_key ON key_candidates(key_id);

CREATE TABLE key_aliases (
    script BLOB NOT NULL,
    key_id INTEGER NOT NULL REFERENCES public_keys(id) ON DELETE CASCADE,
    address TEXT NOT NULL,
    height INTEGER NOT NULL,
    PRIMARY KEY (script, key_id)
) STRICT, WITHOUT ROWID;

CREATE INDEX aliases_key ON key_aliases(key_id);
CREATE INDEX aliases_address ON key_aliases(address);
CREATE INDEX aliases_height ON key_aliases(height);

CREATE VIEW exposed_scripts AS
SELECT script, address FROM key_observations
UNION
SELECT script, address FROM key_aliases;

CREATE VIEW exposed_balances AS
SELECT e.address, e.script, COUNT(c.txid) AS utxos,
       COALESCE(SUM(c.sats), 0) AS balance_sats,
       COALESCE(SUM(CASE WHEN c.coinbase = 1 AND c.height + 100 > tip.height + 1
                         THEN c.sats ELSE 0 END), 0) AS immature_coinbase_sats,
       MIN(c.height) AS oldest_utxo_height
FROM exposed_scripts AS e
CROSS JOIN (SELECT MAX(height) AS height FROM blocks) AS tip
LEFT JOIN coins AS c ON c.script = e.script
GROUP BY e.script, e.address;

CREATE VIEW scan_status AS
SELECT s.network, s.genesis, s.undo_floor,
       COALESCE(b.height, -1) AS tip_height, b.hash AS tip_hash, b.time AS tip_time
FROM chain_state AS s
LEFT JOIN blocks AS b ON b.height = (SELECT MAX(height) FROM blocks);
