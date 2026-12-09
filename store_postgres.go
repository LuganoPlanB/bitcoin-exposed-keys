package main

import (
	"bytes"
	"context"
	_ "embed"
	"fmt"
	"slices"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/jackc/pgx/v5"
)

//go:embed postgres_scan_schema.sql
var postgresScanSchema string

//go:embed postgres_scan_temp.sql
var postgresScanTemp string

//go:embed postgres_scan_matches.sql
var postgresScanMatches string

const defaultPostgresScanSchema = "bitcoin_exposed_keys_live"

type postgresScanner struct {
	conn   *pgx.Conn
	schema string
	locked bool
}

func openPostgresScanner(ctx context.Context, dsn, schema, network string, genesis chainhash.Hash) (*postgresScanner, error) {
	if schema == "" {
		schema = defaultPostgresScanSchema
	}
	if !validPostgresSchema(schema) {
		return nil, fmt.Errorf("schema name must be nonempty UTF-8 of at most 63 bytes without NUL")
	}
	config, err := pgx.ParseConfig(dsn)
	if err != nil {
		return nil, fmt.Errorf("invalid PostgreSQL -db URL")
	}
	conn, err := pgx.ConnectConfig(ctx, config)
	if err != nil {
		return nil, fmt.Errorf("connect scanner to PostgreSQL: %w", err)
	}
	s := &postgresScanner{conn: conn, schema: schema}
	if err := s.initialize(ctx, network, genesis); err != nil {
		s.close()
		return nil, err
	}
	return s, nil
}

func (s *postgresScanner) close() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if s.locked && !s.conn.IsClosed() {
		s.conn.Exec(ctx, "SELECT pg_catalog.pg_advisory_unlock(pg_catalog.hashtextextended($1, 0))", s.lockKey())
	}
	s.conn.Close(ctx)
}

func rollbackScannerTx(tx pgx.Tx) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	tx.Rollback(ctx)
}

func (s *postgresScanner) lockKey() string { return "bitcoin-exposed-keys:" + s.schema }

func (s *postgresScanner) label() string {
	return fmt.Sprintf("PostgreSQL schema %q", s.schema)
}

func (s *postgresScanner) initialize(ctx context.Context, network string, genesis chainhash.Hash) error {
	// COPY and temporary tables share this session. Keep competing scanners
	// out for the lifetime of the connection, including while fetching blocks.
	var locked bool
	err := s.conn.QueryRow(ctx, "SELECT pg_catalog.pg_try_advisory_lock(pg_catalog.hashtextextended($1, 0))",
		s.lockKey()).Scan(&locked)
	if err != nil {
		return err
	}
	if !locked {
		return fmt.Errorf("another scanner is using %s", s.label())
	}
	s.locked = true

	tx, err := s.conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer rollbackScannerTx(tx)
	var exists bool
	if err := tx.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM pg_catalog.pg_namespace WHERE nspname = $1)", s.schema).Scan(&exists); err != nil {
		return err
	}
	quoted := pgx.Identifier{s.schema}.Sanitize()
	if !exists {
		if _, err := tx.Exec(ctx, "CREATE SCHEMA "+quoted); err != nil {
			return err
		}
	}
	// The first schema is the destination for permanent DDL. Keep catalog
	// functions ahead of the session's explicitly addressed temporary tables.
	if _, err := tx.Exec(ctx, "SET search_path TO "+quoted+", pg_catalog, pg_temp"); err != nil {
		return err
	}
	if !exists {
		if _, err := tx.Exec(ctx, postgresSchema+postgresLookupIndexes+postgresScanSchema); err != nil {
			return fmt.Errorf("create PostgreSQL scan tables: %w", err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO scan_status
			(network, genesis, undo_floor, tip_height, exposed_only, scan_version)
			VALUES ($1, $2, -1, -1, false, 1)`, network, postgresHash(genesis)); err != nil {
			return err
		}
	}
	var oldNetwork string
	var oldGenesis []byte
	var version int
	if err := tx.QueryRow(ctx, "SELECT scan_version, network, genesis FROM scan_status").Scan(&version, &oldNetwork, &oldGenesis); err != nil {
		return fmt.Errorf("schema %q is not an initialized PostgreSQL scanner store; choose a fresh -schema: %w", s.schema, err)
	}
	if version != 1 {
		return fmt.Errorf("unsupported PostgreSQL scanner schema version %d", version)
	}
	if oldNetwork != network || !bytes.Equal(oldGenesis, postgresHash(genesis)) {
		return fmt.Errorf("database belongs to another chain (%s)", oldNetwork)
	}
	if _, err := tx.Exec(ctx, postgresScanTemp); err != nil {
		return fmt.Errorf("create PostgreSQL batch tables: %w", err)
	}
	return tx.Commit(ctx)
}

func postgresHash(hash chainhash.Hash) []byte {
	slices.Reverse(hash[:])
	return hash[:]
}

func wireHash(stored []byte) chainhash.Hash {
	var hash chainhash.Hash
	copy(hash[:], stored)
	slices.Reverse(hash[:])
	return hash
}

type postgresQueryRower interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

func readPostgresCheckpoint(ctx context.Context, db postgresQueryRower) (checkpoint, error) {
	var cp checkpoint
	var hash []byte
	err := db.QueryRow(ctx, "SELECT tip_height, tip_hash, undo_floor FROM scan_status").Scan(&cp.height, &hash, &cp.floor)
	cp.hash = wireHash(hash)
	return cp, err
}

func (s *postgresScanner) checkpoint(ctx context.Context) (checkpoint, error) {
	return readPostgresCheckpoint(ctx, s.conn)
}

func (s *postgresScanner) blockHash(ctx context.Context, height int) (chainhash.Hash, error) {
	var hash []byte
	err := s.conn.QueryRow(ctx, "SELECT hash FROM blocks WHERE height = $1", height).Scan(&hash)
	return wireHash(hash), err
}

func (s *postgresScanner) apply(ctx context.Context, c *rpcClient, cp checkpoint, window scanWindow, retainAfter int, net *chaincfg.Params) (checkpoint, error) {
	next, err := windowCheckpoint(cp, window, retainAfter)
	if err != nil {
		return cp, err
	}
	tx, err := s.conn.Begin(ctx)
	if err != nil {
		return cp, err
	}
	defer rollbackScannerTx(tx)
	current, err := readPostgresCheckpoint(ctx, tx)
	if err != nil {
		return cp, err
	}
	if current != cp {
		return cp, fmt.Errorf("PostgreSQL checkpoint changed during scan")
	}
	batch, err := loadPostgresWindow(ctx, tx, window, net, next.floor)
	if err != nil {
		return cp, err
	}
	if err := batch.flush(ctx, tx, s.schema, window); err != nil {
		return cp, fmt.Errorf("write PostgreSQL batch through height %d: %w", next.height, err)
	}
	if err := confirmCheckpoint(ctx, c, next); err != nil {
		return cp, err
	}
	if next.floor > cp.floor {
		if _, err := tx.Exec(ctx, "DELETE FROM coin_undo WHERE height <= $1", next.floor); err != nil {
			return cp, err
		}
	}
	if _, err := tx.Exec(ctx, "UPDATE scan_status SET tip_height = $1, tip_hash = $2, tip_time = $3, undo_floor = $4",
		next.height, postgresHash(next.hash), window.blocks[len(window.blocks)-1].Header.Timestamp.Unix(), next.floor); err != nil {
		return cp, err
	}
	if err := tx.Commit(ctx); err != nil {
		return cp, err
	}
	return next, nil
}

func (s *postgresScanner) rewind(ctx context.Context, tip checkpoint, fork int) error {
	if fork < tip.floor {
		return fmt.Errorf("reorg fork at %d is below retained undo floor %d; scan into a new schema", fork, tip.floor)
	}
	tx, err := s.conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer rollbackScannerTx(tx)
	current, err := readPostgresCheckpoint(ctx, tx)
	if err != nil {
		return err
	}
	if current != tip {
		return fmt.Errorf("PostgreSQL checkpoint changed during reorg reconciliation")
	}
	for height := tip.height; height > fork; height-- {
		if _, err := tx.Exec(ctx, `DELETE FROM coins c USING coin_undo u
			WHERE u.height = $1 AND c.txid = u.txid AND c.vout = u.vout`, height); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO coins (txid, vout, script, sats, height, coinbase, address)
			SELECT txid, vout, script, sats, created_height, coinbase, address
			FROM coin_undo WHERE height = $1 AND script IS NOT NULL`, height); err != nil {
			return err
		}
	}
	for _, stmt := range []string{
		"DELETE FROM coin_undo WHERE height > $1",
		"DELETE FROM key_observations WHERE height > $1",
		"DELETE FROM key_aliases WHERE height > $1",
		"DELETE FROM public_keys WHERE first_height > $1",
		"DELETE FROM blocks WHERE height > $1",
		`UPDATE scan_status SET tip_height = $1,
			tip_hash = (SELECT hash FROM blocks WHERE height = $1),
			tip_time = (SELECT time FROM blocks WHERE height = $1)`,
	} {
		if _, err := tx.Exec(ctx, stmt, fork); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}
