package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/wire"
)

func TestJSONQueries(t *testing.T) {
	key := testKey(10)
	pkh := testPkh(key, true)
	alias := testPkh(key, false)
	genesis := testBlock(nil, 1, testCoinbase(1, wire.NewTxOut(42, testP2PK(t, key))))
	funding := testCoinbase(2, wire.NewTxOut(321, pkh), wire.NewTxOut(123, alias))
	b1 := testBlock(genesis, 2, funding)
	p := wire.OutPoint{Hash: funding.TxHash(), Index: 0}
	spend := wire.NewMsgTx(2)
	spend.AddTxIn(wire.NewTxIn(&p, append([]byte{33}, key.SerializeCompressed()...), nil))
	spend.AddTxOut(wire.NewTxOut(300, pkh))
	b2 := testBlock(b1, 3, testCoinbase(3, wire.NewTxOut(1, nil)), spend)
	c, options := testSettings(t, &fixtureNode{active: []*wire.MsgBlock{genesis, b1, b2}})
	ctx := context.Background()
	if err := scan(ctx, c, options); err != nil {
		t.Fatal(err)
	}
	address := scriptAddress(pkh, &chaincfg.RegressionNetParams)
	aliasAddress := scriptAddress(alias, &chaincfg.RegressionNetParams)
	x := hex.EncodeToString(key.SerializeCompressed()[1:])

	query := func(command string, result any, args ...string) {
		t.Helper()
		var output bytes.Buffer
		if err := run(ctx, append([]string{command, "-db", options.path}, args...), &output, io.Discard); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(output.Bytes(), result); err != nil {
			t.Fatalf("invalid JSON %s: %v", output.String(), err)
		}
	}

	var status struct {
		Network string
		Genesis string
		Tip     string `json:"tip_hash"`
		Height  int    `json:"tip_height"`
	}
	query("status", &status)
	if status.Network != "regtest" || status.Genesis != genesis.BlockHash().String() ||
		status.Tip != b2.BlockHash().String() || status.Height != 2 {
		t.Fatalf("unexpected status %+v", status)
	}

	var balances []struct {
		Address string
		Balance int64 `json:"balance_sats"`
	}
	query("addresses", &balances, "-offset", "1", "-limit", "1")
	if len(balances) != 1 || balances[0].Address != aliasAddress || balances[0].Balance != 123 {
		t.Fatalf("unexpected paginated balances %+v", balances)
	}
	query("addresses", &balances, "-address", address)
	if len(balances) != 1 || balances[0].Address != address || balances[0].Balance != 300 {
		t.Fatalf("unexpected targeted balance %+v", balances)
	}
	query("addresses", &balances, "-address", address, "-min-sats", "301")
	if len(balances) != 0 || balances == nil {
		t.Fatalf("wanted an empty JSON array, got %+v", balances)
	}

	var keys []struct {
		X      string `json:"key_x"`
		Height int    `json:"first_height"`
	}
	query("keys", &keys, "-address", aliasAddress, "-x", strings.ToUpper(x), "-limit", "0")
	if len(keys) != 1 || keys[0].X != x || keys[0].Height != 0 {
		t.Fatalf("unexpected alias key %+v", keys)
	}

	var observations []struct {
		Kind     string
		Address  *string
		Txid     string
		KeyBytes string `json:"key_bytes"`
	}
	query("observations", &observations, "-x", x, "-limit", "0")
	if len(observations) != 2 || observations[0].Kind != "output_script" || observations[0].Address != nil ||
		observations[1].Kind != "pkh_spend" || observations[1].Txid != spend.TxHash().String() ||
		observations[1].KeyBytes != hex.EncodeToString(key.SerializeCompressed()) {
		t.Fatalf("unexpected observations %+v", observations)
	}

	var coins []struct {
		Coinbase bool
		Sats     int64
		Txid     string
	}
	query("utxos", &coins, "-address", aliasAddress)
	if len(coins) != 1 || !coins[0].Coinbase || coins[0].Sats != 123 || coins[0].Txid != funding.TxHash().String() {
		t.Fatalf("unexpected address UTXOs %+v", coins)
	}
	query("utxos", &coins, "-script", hex.EncodeToString(pkh))
	if len(coins) != 1 || coins[0].Coinbase || coins[0].Sats != 300 || coins[0].Txid != spend.TxHash().String() {
		t.Fatalf("unexpected script UTXOs %+v", coins)
	}
}

func TestQueryRejectsMissingDatabaseAndInvalidFilters(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing.sqlite")
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"status", "-db", path}, "unable to open"},
		{[]string{"utxos"}, "exactly one"},
		{[]string{"keys", "-x", "ab"}, "32-byte"},
		{[]string{"addresses", "-limit", "-1"}, "invalid query"},
	} {
		var output bytes.Buffer
		err := run(context.Background(), tc.args, &output, io.Discard)
		if err == nil || !strings.Contains(err.Error(), tc.want) || output.Len() != 0 {
			t.Fatalf("%v: expected %q and empty stdout, got %v and %q", tc.args, tc.want, err, output.String())
		}
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read-only query created %s: %v", path, err)
	}
}
