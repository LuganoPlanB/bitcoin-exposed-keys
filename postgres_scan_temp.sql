CREATE TEMP TABLE scan_outpoints (
    txid bytea NOT NULL,
    vout integer NOT NULL,
    PRIMARY KEY (txid, vout)
) ON COMMIT DELETE ROWS;
CREATE TEMP TABLE scan_spent (
    txid bytea NOT NULL,
    vout integer NOT NULL,
    sequence bigint NOT NULL,
    PRIMARY KEY (txid, vout)
) ON COMMIT DELETE ROWS;
CREATE TEMP TABLE scan_new_keys (
    key_x bytea NOT NULL,
    height integer NOT NULL,
    sequence bigint NOT NULL
) ON COMMIT DELETE ROWS;
CREATE TEMP TABLE scan_evidence (
    script bytea NOT NULL,
    key_x bytea NOT NULL,
    key_bytes bytea NOT NULL,
    kind text NOT NULL,
    address text COLLATE "C",
    height integer NOT NULL,
    txid bytea NOT NULL,
    position integer NOT NULL,
    sequence bigint NOT NULL
) ON COMMIT DELETE ROWS;
CREATE TEMP TABLE scan_candidates (
    script bytea NOT NULL,
    digest bytea NOT NULL,
    wrapped boolean NOT NULL,
    key_id bigint NOT NULL,
    address text COLLATE "C" NOT NULL,
    height integer NOT NULL,
    sequence bigint NOT NULL
) ON COMMIT DELETE ROWS;
CREATE TEMP TABLE scan_funding (
    script bytea NOT NULL,
    digest bytea NOT NULL,
    wrapped boolean NOT NULL,
    address text COLLATE "C" NOT NULL,
    height integer NOT NULL,
    spent_after bigint NOT NULL
) ON COMMIT DELETE ROWS;
