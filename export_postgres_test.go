package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
	"github.com/jackc/pgx/v5"
)

type exportProgress func(string)

func (p exportProgress) Write(data []byte) (int, error) {
	p(string(data))
	return len(data), nil
}

func TestPostgresExportHelpDoesNotPrintDSN(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgresql://test:fixture-secret@localhost")
	var output bytes.Buffer
	err := run(context.Background(), []string{"export-to-pgsql", "-help"}, io.Discard, &output)
	if !errors.Is(err, flag.ErrHelp) || !strings.Contains(output.String(), "-exposed-only") ||
		strings.Contains(output.String(), "fixture-secret") {
		t.Fatalf("unexpected help result: %v, %q", err, output.String())
	}
}

func TestPostgresExport(t *testing.T) {
	dsn := os.Getenv("BITCOIN_EXPOSED_KEYS_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("set BITCOIN_EXPOSED_KEYS_TEST_PG_DSN to an empty test database or a database permitting test schemas")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	pg, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pg.Close(ctx)
	suffix := rand.Text()
	names := []string{"bek_test_" + suffix, "bek scoped " + suffix, "bek_bad_" + suffix}
	for _, name := range names {
		defer func() {
			cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if _, err := pg.Exec(cleanup, "DROP SCHEMA IF EXISTS "+pgx.Identifier{name}.Sanitize()+" CASCADE"); err != nil {
				t.Errorf("remove test schema %s: %v", name, err)
			}
		}()
	}

	key := testKey(10)
	pkh := testPkh(key, true)
	alias := testPkh(key, false)
	unexposed := testPkh(testKey(12), true)
	genesis := testBlock(nil, 1, testCoinbase(1, wire.NewTxOut(42, testP2PK(t, key))))
	funding := testCoinbase(2, wire.NewTxOut(400, pkh), wire.NewTxOut(300, alias),
		wire.NewTxOut(80, unexposed), wire.NewTxOut(5, nil))
	first := testBlock(genesis, 2, funding)
	p := wire.OutPoint{Hash: funding.TxHash(), Index: 0}
	spend := wire.NewMsgTx(2)
	spend.AddTxIn(wire.NewTxIn(&p, append([]byte{33}, key.SerializeCompressed()...), nil))
	spend.AddTxOut(wire.NewTxOut(300, pkh))
	second := testBlock(first, 3, testCoinbase(3, wire.NewTxOut(20, testP2PK(t, testKey(13)))), spend)

	node, settings := testSettings(t, &fixtureNode{active: []*wire.MsgBlock{genesis, first, second}})
	if err := scan(ctx, node, settings); err != nil {
		t.Fatal(err)
	}
	address := scriptAddress(pkh, &chaincfg.RegressionNetParams)
	aliasAddress := scriptAddress(alias, &chaincfg.RegressionNetParams)
	options := postgresExport{path: settings.path, dsn: dsn, schema: names[0]}
	src := readDB(t, settings.path)
	advanceHash := testBlock(second, 4, testCoinbase(4, wire.NewTxOut(10, unexposed))).BlockHash()
	advanced := false
	progress := exportProgress(func(message string) {
		if message != "Copying coins\n" {
			return
		}
		// Commit newer source data after the exporter has read the checkpoint.
		// The first export must keep its earlier view of both tables.
		tx, err := src.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(ctx, "INSERT INTO blocks VALUES (3, ?, 1600000004)", advanceHash[:]); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, "UPDATE coins SET sats = 90 WHERE script = ?", unexposed); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		advanced = true
	})
	if err := run(ctx, []string{"export-to-pgsql", "-db", options.path, "-dsn", dsn, "-schema", options.schema}, io.Discard, progress); err != nil {
		t.Fatal(err)
	}
	if !advanced {
		t.Fatal("SQLite fixture did not advance while the export was reading its snapshot")
	}

	schema := pgx.Identifier{options.schema}.Sanitize()
	var actualHash string
	var height int
	var scoped bool
	if err := pg.QueryRow(ctx, "SELECT tip_height, encode(tip_hash,'hex'), exposed_only FROM "+schema+".scan_status").
		Scan(&height, &actualHash, &scoped); err != nil || actualHash != second.BlockHash().String() || height != 2 || scoped {
		t.Fatalf("checkpoint %d/%s scoped=%v: %v", height, actualHash, scoped, err)
	}

	expectPGInt := func(want int64, query string, args ...any) {
		t.Helper()
		var value int64
		if err := pg.QueryRow(ctx, query, args...).Scan(&value); err != nil || value != want {
			t.Fatalf("%s: got %d (%v), want %d", query, value, err, want)
		}
	}
	expectPGInt(705, "SELECT sum(sats) FROM "+schema+".coins")
	expectPGInt(80, "SELECT sum(sats) FROM "+schema+".coins WHERE address = $1", scriptAddress(unexposed, &chaincfg.RegressionNetParams))
	expectPGInt(5, "SELECT sum(sats) FROM "+schema+".coins WHERE script = ''::bytea AND address IS NULL")
	expectPGInt(300, "SELECT balance_sats FROM "+schema+".exposed_balances WHERE address = $1", address)
	expectPGInt(300, "SELECT immature_coinbase_sats FROM "+schema+".exposed_balances WHERE address = $1", aliasAddress)
	expectPGInt(1, "SELECT count(*) FROM "+schema+".exposed_balances WHERE address IS NULL AND balance_sats = 0 AND utxos = 0")
	expectPGInt(300, "SELECT sats FROM "+schema+".coins WHERE txid = decode($1, 'hex') AND vout = 0", spend.TxHash().String())
	expectPGInt(1, "SELECT count(*) FROM "+schema+".key_observations WHERE txid = decode($1, 'hex') AND kind = 'pkh_spend'", spend.TxHash().String())
	expectPGInt(1, "SELECT count(*) FROM "+schema+".public_keys WHERE key_x = decode($1, 'hex')", hex.EncodeToString(key.SerializeCompressed()[1:]))

	var cursorID, balance int64
	var firstAddress, secondAddress string
	balances := schema + ".exposed_balances"
	firstPage := "SELECT id, balance_sats, address FROM " + balances +
		" WHERE address IS NOT NULL ORDER BY balance_sats DESC, id DESC LIMIT 1"
	if err := pg.QueryRow(ctx, firstPage).Scan(&cursorID, &balance, &firstAddress); err != nil || balance != 300 {
		t.Fatalf("first page gave %s balance %d: %v", firstAddress, balance, err)
	}
	nextPage := "SELECT address FROM " + balances +
		" WHERE address IS NOT NULL AND (balance_sats,id) < ($1,$2) ORDER BY balance_sats DESC,id DESC LIMIT 1"
	if err := pg.QueryRow(ctx, nextPage, balance, cursorID).Scan(&secondAddress); err != nil {
		t.Fatal(err)
	}
	if !(firstAddress == address && secondAddress == aliasAddress || firstAddress == aliasAddress && secondAddress == address) {
		t.Fatalf("pagination omitted or repeated a tie: %s, %s", firstAddress, secondAddress)
	}

	// Give the planner an opportunity to use the intended indexes on this tiny fixture.
	if _, err := pg.Exec(ctx, "SET enable_seqscan = off"); err != nil {
		t.Fatal(err)
	}
	for _, plan := range []struct {
		index, sql string
		args       []any
	}{
		{"balances_amount_idx", nextPage, []any{balance, cursorID}},
		{"balances_address_idx", "SELECT balance_sats FROM " + balances + " WHERE address = $1", []any{address}},
		{"observations_txid_idx", "SELECT key_bytes FROM " + schema + ".key_observations WHERE txid = decode($1,'hex')", []any{spend.TxHash().String()}},
		{"coins_pkey", "SELECT sats FROM " + schema + ".coins WHERE txid = decode($1,'hex') AND vout = 0", []any{spend.TxHash().String()}},
		{"coins_address_amount_idx", "SELECT sats FROM " + schema + ".coins WHERE address = $1 ORDER BY sats DESC, txid DESC, vout DESC LIMIT 1", []any{address}},
		{"coins_amount_idx", "SELECT sats FROM " + schema + ".coins ORDER BY sats DESC, txid DESC, vout DESC LIMIT 1", nil},
	} {
		rows, err := pg.Query(ctx, "EXPLAIN (COSTS OFF) "+plan.sql, plan.args...)
		if err != nil {
			t.Fatal(err)
		}
		lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil || !strings.Contains(strings.Join(lines, "\n"), plan.index) {
			t.Fatalf("expected %s in plan %v: %v", plan.index, lines, err)
		}
	}

	if err := options.run(ctx, io.Discard); err == nil || !strings.Contains(err.Error(), "already exists") {
		t.Fatalf("expected a schema collision, got %v", err)
	}
	expectPGInt(705, "SELECT sum(sats) FROM "+schema+".coins")

	options.schema, options.exposedOnly = names[1], true
	if err := options.run(ctx, io.Discard); err != nil {
		t.Fatal(err)
	}
	scopedSchema := pgx.Identifier{names[1]}.Sanitize()
	expectPGInt(620, "SELECT sum(sats) FROM "+scopedSchema+".coins")
	expectPGInt(300, "SELECT balance_sats FROM "+scopedSchema+".exposed_balances WHERE address = $1", address)
	expectPGInt(3, "SELECT tip_height FROM "+scopedSchema+".scan_status WHERE exposed_only")

	// A late PostgreSQL index failure must leave no partial schema behind.
	if _, err := src.Exec("UPDATE blocks SET hash = (SELECT hash FROM blocks WHERE height = 0) WHERE height = 1"); err != nil {
		t.Fatal(err)
	}
	options.schema = names[2]
	if err := options.run(ctx, io.Discard); err == nil || !strings.Contains(err.Error(), "blocks_hash_idx") {
		t.Fatalf("expected index failure, got %v", err)
	}
	var exists bool
	if err := pg.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM pg_namespace WHERE nspname = $1)", names[2]).Scan(&exists); err != nil || exists {
		t.Fatalf("failed export left schema %v: %v", exists, err)
	}
}
