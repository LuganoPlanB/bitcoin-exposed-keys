CREATE TABLE scan_status (
    network text NOT NULL,
    genesis bytea NOT NULL,
    undo_floor integer NOT NULL,
    tip_height integer NOT NULL,
    tip_hash bytea,
    tip_time bigint,
    exposed_only boolean NOT NULL,
    exported_at timestamptz NOT NULL DEFAULT clock_timestamp()
);

CREATE TABLE blocks (
    height integer NOT NULL,
    hash bytea NOT NULL,
    time bigint NOT NULL
);

CREATE TABLE public_keys (
    id bigint NOT NULL,
    key_x bytea NOT NULL,
    first_height integer NOT NULL
);

CREATE TABLE key_observations (
    script bytea NOT NULL,
    key_bytes bytea NOT NULL,
    kind text NOT NULL,
    key_id bigint NOT NULL,
    address text COLLATE "C",
    height integer NOT NULL,
    txid bytea NOT NULL,
    position integer NOT NULL
);

CREATE TABLE key_aliases (
    script bytea NOT NULL,
    key_id bigint NOT NULL,
    address text COLLATE "C" NOT NULL,
    height integer NOT NULL
);

CREATE TABLE coins (
    txid bytea NOT NULL,
    vout integer NOT NULL,
    script bytea NOT NULL,
    sats bigint NOT NULL,
    height integer NOT NULL,
    coinbase boolean NOT NULL,
    address text COLLATE "C"
);
