package main

import (
	"context"
	"crypto/rand"
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
	"github.com/jackc/pgx/v5"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestPostgresDirectScan(t *testing.T) {
	dsn := os.Getenv("BITCOIN_EXPOSED_KEYS_TEST_PG_DSN")
	if !isPostgresURL(dsn) {
		t.Skip("set BITCOIN_EXPOSED_KEYS_TEST_PG_DSN to a PostgreSQL test database URL")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	reader, err := pgx.Connect(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close(ctx)

	key, orphan := testKey(21), testKey(22)
	pkh := testPkh(key, true)
	alias := testPkh(key, false)
	opposite := key.SerializeCompressed()
	opposite[0] ^= 1
	negated, err := btcec.ParsePubKey(opposite)
	if err != nil {
		t.Fatal(err)
	}
	expiredAlias, transientAlias := testPkh(negated, true), testPkh(negated, false)
	orphanScript := testP2PK(t, orphan)
	genesis := testBlock(nil, 1, testCoinbase(1, wire.NewTxOut(50, testP2PK(t, testKey(23)))))
	funding := testCoinbase(2, wire.NewTxOut(400, pkh), wire.NewTxOut(50, alias), wire.NewTxOut(7, nil), wire.NewTxOut(1, expiredAlias))
	first := testBlock(genesis, 2, funding)
	early := wire.NewMsgTx(2)
	p := wire.OutPoint{Hash: funding.TxHash(), Index: 3}
	early.AddTxIn(wire.NewTxIn(&p, nil, nil))
	early.AddTxOut(wire.NewTxOut(0, []byte{txscript.OP_RETURN}))
	reveal := wire.NewMsgTx(2)
	unlock := testScript(t, txscript.NewScriptBuilder().AddData([]byte{99, 99}).AddData(key.SerializeCompressed()))
	p = wire.OutPoint{Hash: funding.TxHash(), Index: 0}
	reveal.AddTxIn(wire.NewTxIn(&p, unlock, nil))
	reveal.AddTxOut(wire.NewTxOut(300, pkh))
	reveal.AddTxOut(wire.NewTxOut(25, transientAlias))
	child := wire.NewMsgTx(2)
	p = wire.OutPoint{Hash: funding.TxHash(), Index: 2}
	child.AddTxIn(wire.NewTxIn(&p, nil, nil))
	p = wire.OutPoint{Hash: reveal.TxHash(), Index: 0}
	child.AddTxIn(wire.NewTxIn(&p, unlock, nil))
	p = wire.OutPoint{Hash: reveal.TxHash(), Index: 1}
	child.AddTxIn(wire.NewTxIn(&p, nil, nil))
	child.AddTxOut(wire.NewTxOut(305, pkh))
	second := testBlock(first, 3, testCoinbase(3, wire.NewTxOut(123, orphanScript)), early, reveal, child)
	f := &fixtureNode{active: []*wire.MsgBlock{genesis, first, second}}
	node, local := testSettings(t, f)
	remote := local
	remote.path = dsn
	remote.schema = "bek_live_" + rand.Text()
	bulk := remote
	bulk.schema = "bek_into_" + rand.Text()
	for _, name := range []string{remote.schema, bulk.schema} {
		defer func() {
			cleanup, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if _, err := reader.Exec(cleanup, "DROP SCHEMA IF EXISTS "+pgx.Identifier{name}.Sanitize()+" CASCADE"); err != nil {
				t.Errorf("remove fixture schema %q: %v", name, err)
			}
		}()
	}

	check := func(schema string, want int, query string, args ...any) {
		t.Helper()
		var actual int
		query = strings.ReplaceAll(query, "@", pgx.Identifier{schema}.Sanitize())
		if err := reader.QueryRow(ctx, query, args...).Scan(&actual); err != nil || actual != want {
			t.Fatalf("%s returned %d (%v); want %d", query, actual, err, want)
		}
	}
	remote.end = 1
	if err := scan(ctx, node, remote); err != nil {
		t.Fatal(err)
	}
	check(remote.schema, 1, "SELECT tip_height FROM @.scan_status")
	check(remote.schema, 458, "SELECT sum(sats) FROM @.coins")
	check(remote.schema, 0, "SELECT count(*) FROM @.exposed_scripts WHERE script = $1", alias)
	check(remote.schema, 0, "SELECT count(*) FROM @.coins WHERE height = 0")

	store, err := openPostgresScanner(ctx, dsn, remote.schema, "regtest", genesis.BlockHash())
	if err != nil {
		t.Fatal(err)
	}
	cp, err := store.checkpoint(ctx)
	if err != nil {
		store.close()
		t.Fatal(err)
	}
	contender, err := openPostgresScanner(ctx, dsn, remote.schema, "regtest", genesis.BlockHash())
	if contender != nil {
		contender.close()
	}
	if err == nil || !strings.Contains(err.Error(), "another scanner") {
		store.close()
		t.Fatalf("expected writer exclusion, got %v", err)
	}
	window := fetchWindow(ctx, node, 2, 1, 1)
	if window.err != nil {
		store.close()
		t.Fatal(window.err)
	}
	cancelled, interrupt := context.WithCancel(ctx)
	cancelNode := *node
	cancelNode.http = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		// confirmCheckpoint runs after writes have been issued to PostgreSQL.
		interrupt()
		return nil, cancelled.Err()
	})}
	_, err = store.apply(cancelled, &cancelNode, cp, window, -1, &chaincfg.RegressionNetParams)
	interrupt()
	store.close()
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected cancellation during batch commit, got %v", err)
	}
	check(remote.schema, 1, "SELECT tip_height FROM @.scan_status")
	check(remote.schema, 458, "SELECT sum(sats) FROM @.coins")
	check(remote.schema, 0, "SELECT count(*) FROM @.public_keys WHERE first_height = 2")

	remote.end = -1
	node.rest = true
	if err := scan(ctx, node, remote); err != nil {
		t.Fatal(err)
	}
	// A single larger batch takes the in-memory prevout and funding paths.
	bulk.window = 3
	if err := scan(ctx, node, bulk); err != nil {
		t.Fatal(err)
	}
	if err := scan(ctx, node, local); err != nil {
		t.Fatal(err)
	}
	sqlite := readDB(t, local.path)
	verifyParity := func(schema string) {
		t.Helper()
		for _, stat := range []string{
			"count(*) FROM public_keys", "count(*) FROM key_observations",
			"count(*) FROM key_aliases", "count(*) FROM coins", "sum(sats) FROM coins",
			"sum(balance_sats) FROM exposed_balances", "sum(immature_coinbase_sats) FROM exposed_balances",
		} {
			var value int
			if err := sqlite.QueryRow("SELECT " + stat).Scan(&value); err != nil {
				t.Fatal(err)
			}
			check(schema, value, "SELECT "+strings.Replace(stat, "FROM ", "FROM @.", 1))
		}
	}
	for _, schema := range []string{remote.schema, bulk.schema} {
		verifyParity(schema)
		check(schema, 2, "SELECT tip_height FROM @.scan_status WHERE tip_hash = decode($1, 'hex')", second.BlockHash().String())
		check(schema, 305, "SELECT balance_sats FROM @.exposed_balances WHERE script = $1", pkh)
		check(schema, 50, "SELECT immature_coinbase_sats FROM @.exposed_balances WHERE script = $1", alias)
		check(schema, 0, "SELECT count(*) FROM @.exposed_scripts WHERE script = $1", expiredAlias)
		check(schema, 0, "SELECT balance_sats FROM @.exposed_balances WHERE script = $1", transientAlias)
		check(schema, 0, "SELECT count(*) FROM @.coins WHERE txid = decode($1, 'hex')", reveal.TxHash().String())
		check(schema, 1, "SELECT count(*) FROM @.key_observations WHERE txid = decode($1, 'hex')", reveal.TxHash().String())
	}
	if err := scan(ctx, node, remote); err != nil {
		t.Fatal(err)
	}
	replacement := testBlock(first, 4, testCoinbase(4, wire.NewTxOut(101, testP2PK(t, testKey(24)))))
	f.setChain(genesis, first, replacement)
	for _, opts := range []scanOptions{local, remote, bulk} {
		if err := scan(ctx, node, opts); err != nil {
			t.Fatal(err)
		}
	}
	for _, schema := range []string{remote.schema, bulk.schema} {
		verifyParity(schema)
		check(schema, 2, "SELECT tip_height FROM @.scan_status WHERE tip_hash = decode($1, 'hex')", replacement.BlockHash().String())
		check(schema, 1, "SELECT count(*) FROM @.coins WHERE script = ''::bytea")
		check(schema, 0, "SELECT count(*) FROM @.exposed_scripts WHERE script IN ($1, $2, $3, $4, $5)",
			pkh, alias, orphanScript, expiredAlias, transientAlias)
	}
}
