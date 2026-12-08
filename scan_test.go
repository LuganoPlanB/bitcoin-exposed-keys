package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
)

func testKey(n byte) *btcec.PublicKey {
	_, key := btcec.PrivKeyFromBytes([]byte{n})
	return key
}

func testScript(t *testing.T, builder *txscript.ScriptBuilder) []byte {
	t.Helper()
	script, err := builder.Script()
	if err != nil {
		t.Fatal(err)
	}
	return script
}

func testPkh(key *btcec.PublicKey, compressed bool) []byte {
	serial := key.SerializeUncompressed()
	if compressed {
		serial = key.SerializeCompressed()
	}
	pkh := append([]byte{txscript.OP_DUP, txscript.OP_HASH160, 20}, btcutil.Hash160(serial)...)
	return append(pkh, txscript.OP_EQUALVERIFY, txscript.OP_CHECKSIG)
}

func testP2PK(t *testing.T, key *btcec.PublicKey) []byte {
	return testScript(t, txscript.NewScriptBuilder().AddData(key.SerializeCompressed()).AddOp(txscript.OP_CHECKSIG))
}

func testCoinbase(n byte, outputs ...*wire.TxOut) *wire.MsgTx {
	tx := wire.NewMsgTx(2)
	p := wire.OutPoint{Index: 0xffffffff}
	tx.AddTxIn(wire.NewTxIn(&p, []byte{1, n}, nil))
	tx.TxOut = outputs
	return tx
}

func testBlock(parent *wire.MsgBlock, nonce uint32, tx ...*wire.MsgTx) *wire.MsgBlock {
	var previous chainhash.Hash
	if parent != nil {
		previous = parent.BlockHash()
	}
	return &wire.MsgBlock{
		Header: wire.BlockHeader{
			Version: 4, PrevBlock: previous, Timestamp: time.Unix(1600000000+int64(nonce), 0), Nonce: nonce,
		},
		Transactions: tx,
	}
}

type fixtureNode struct {
	mu      sync.RWMutex
	active  []*wire.MsgBlock
	badHash chainhash.Hash
	pruned  bool
}

func (f *fixtureNode) setChain(blocks ...*wire.MsgBlock) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.active = blocks
}

func (f *fixtureNode) serialize(hash string) ([]byte, bool) {
	for _, block := range f.active {
		h := block.BlockHash()
		if h.String() == hash {
			var raw bytes.Buffer
			if err := block.Serialize(&raw); err != nil {
				panic(err)
			}
			if h == f.badHash {
				raw.WriteByte(0)
			}
			return raw.Bytes(), true
		}
	}
	return nil, false
}

func (f *fixtureNode) rpc(req request) map[string]any {
	reply := map[string]any{"jsonrpc": "2.0", "id": req.ID}
	switch req.Method {
	case "getblockchaininfo":
		reply["result"] = chainInfo{Chain: "regtest", Blocks: len(f.active) - 1, Pruned: f.pruned}
	case "getblockhash":
		h := int(req.Params[0].(float64))
		if h < len(f.active) && h >= 0 {
			reply["result"] = f.active[h].BlockHash().String()
		} else {
			reply["error"] = map[string]any{"code": -8, "message": "height out of range"}
		}
	case "getblock":
		data, found := f.serialize(req.Params[0].(string))
		if found && req.Params[1].(float64) == 0 {
			reply["result"] = hex.EncodeToString(data)
		}
	default:
		reply["error"] = map[string]any{"code": -32601, "message": "unknown method"}
	}
	return reply
}

func (f *fixtureNode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.RLock()
	defer f.mu.RUnlock()
	if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/rest/block/") {
		if h := r.Header.Get("Authorization"); h != "" {
			http.Error(w, "unexpected REST authentication header", http.StatusBadRequest)
			return
		}
		hash := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/rest/block/"), ".bin")
		if raw, ok := f.serialize(hash); ok {
			w.Write(raw)
		} else {
			http.NotFound(w, r)
		}
		return
	}
	user, password, ok := r.BasicAuth()
	if !ok || user != "fixture" || password != "cookie" {
		http.Error(w, "RPC auth required", http.StatusUnauthorized)
		return
	}
	var raw json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if raw[0] == '[' {
		var batch []request
		json.Unmarshal(raw, &batch)
		responses := make([]map[string]any, len(batch))
		for i, req := range batch {
			responses[len(batch)-i-1] = f.rpc(req)
		}
		json.NewEncoder(w).Encode(responses)
	} else {
		var req request
		json.Unmarshal(raw, &req)
		json.NewEncoder(w).Encode(f.rpc(req))
	}
}

func testSettings(t *testing.T, f *fixtureNode) (*rpcClient, scanOptions) {
	t.Helper()
	server := httptest.NewServer(f)
	t.Cleanup(server.Close)
	return &rpcClient{url: server.URL, user: "fixture", password: "cookie", http: server.Client()},
		scanOptions{path: filepath.Join(t.TempDir(), "exposed.sqlite"), end: -1, window: 2, workers: 2, undoDepth: 10, cacheMiB: 8}
}

func readDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func expectInt(t *testing.T, db *sql.DB, want int64, query string, args ...any) {
	t.Helper()
	var got int64
	if err := db.QueryRow(query, args...).Scan(&got); err != nil || got != want {
		t.Fatalf("%s: got %d (%v), want %d", query, got, err, want)
	}
}

func TestScanResumeAndReorg(t *testing.T) {
	key, orphan := testKey(1), testKey(2)
	pkh := testPkh(key, true)
	alias := testPkh(key, false)
	orphanScript := testP2PK(t, orphan)
	genesis := testBlock(nil, 1, testCoinbase(1, wire.NewTxOut(50, testP2PK(t, testKey(3)))))
	funding := testCoinbase(2, wire.NewTxOut(400, pkh), wire.NewTxOut(50, alias), wire.NewTxOut(7, nil))
	b1 := testBlock(genesis, 2, funding)
	p := wire.OutPoint{Hash: funding.TxHash(), Index: 0}
	reveal := wire.NewMsgTx(2)
	unlock := testScript(t, txscript.NewScriptBuilder().AddData([]byte{99, 99}).AddData(key.SerializeCompressed()))
	reveal.AddTxIn(wire.NewTxIn(&p, unlock, nil))
	reveal.AddTxOut(wire.NewTxOut(300, pkh))
	reveal.AddTxOut(wire.NewTxOut(99, []byte{txscript.OP_RETURN, txscript.OP_0}))
	emptySpend := wire.NewMsgTx(2)
	emptyOut := wire.OutPoint{Hash: funding.TxHash(), Index: 2}
	sameBlockOut := wire.OutPoint{Hash: reveal.TxHash(), Index: 0}
	emptySpend.AddTxIn(wire.NewTxIn(&emptyOut, nil, nil))
	emptySpend.AddTxIn(wire.NewTxIn(&sameBlockOut, unlock, nil))
	emptySpend.AddTxOut(wire.NewTxOut(305, pkh))
	b2 := testBlock(b1, 3, testCoinbase(3, wire.NewTxOut(123, orphanScript)), reveal, emptySpend)

	f := &fixtureNode{active: []*wire.MsgBlock{genesis, b1, b2}}
	c, options := testSettings(t, f)
	ctx := context.Background()
	options.end = 1
	if err := scan(ctx, c, options); err != nil {
		t.Fatal(err)
	}
	db := readDB(t, options.path)
	expectInt(t, db, 1, "SELECT tip_height FROM scan_status")
	expectInt(t, db, 457, "SELECT sum(sats) FROM coins")
	expectInt(t, db, 1, "SELECT count(*) FROM key_observations")
	expectInt(t, db, 0, "SELECT count(*) FROM exposed_scripts WHERE script = ?", alias)
	expectInt(t, db, 1, "SELECT count(*) FROM exposed_balances WHERE address IS NULL AND utxos = 0 AND balance_sats = 0")

	c.rest, options.end = true, -1
	if err := scan(ctx, c, options); err != nil {
		t.Fatal(err)
	}
	expectInt(t, db, 2, "SELECT tip_height FROM scan_status")
	expectInt(t, db, 478, "SELECT sum(sats) FROM coins")
	expectInt(t, db, 305, "SELECT balance_sats FROM exposed_balances WHERE script = ?", pkh)
	expectInt(t, db, 50, "SELECT balance_sats FROM exposed_balances WHERE script = ?", alias)
	expectInt(t, db, 50, "SELECT immature_coinbase_sats FROM exposed_balances WHERE script = ?", alias)
	expectInt(t, db, 1, "SELECT count(*) FROM key_observations WHERE kind = 'pkh_spend' AND script = ?", pkh)
	if err := scan(ctx, c, options); err != nil {
		t.Fatal(err)
	}
	expectInt(t, db, 478, "SELECT sum(sats) FROM coins")

	replacement := testBlock(b1, 4, testCoinbase(4, wire.NewTxOut(101, testP2PK(t, testKey(4)))))
	f.setChain(genesis, b1, replacement)
	if err := scan(ctx, c, options); err != nil {
		t.Fatal(err)
	}
	expectInt(t, db, 558, "SELECT sum(sats) FROM coins")
	expectInt(t, db, 1, "SELECT count(*) FROM coins WHERE script = x''")
	expectInt(t, db, 0, "SELECT count(*) FROM exposed_scripts WHERE script IN (?, ?, ?)", pkh, alias, orphanScript)
	expectInt(t, db, 2, "SELECT count(*) FROM public_keys")
	expectInt(t, db, 0, "SELECT count(*) FROM pragma_foreign_key_check")
	var check string
	if err := db.QueryRow("PRAGMA integrity_check").Scan(&check); err != nil || check != "ok" {
		t.Fatalf("integrity_check = %q (%v)", check, err)
	}
}

func TestFailedWindowLeavesCheckpointAndRecovers(t *testing.T) {
	script := []byte{txscript.OP_TRUE}
	g := testBlock(nil, 1, testCoinbase(1, wire.NewTxOut(1, script)))
	b1 := testBlock(g, 2, testCoinbase(2, wire.NewTxOut(2, script)))
	b2 := testBlock(b1, 3, testCoinbase(3, wire.NewTxOut(3, script)))
	b3 := testBlock(b2, 4, testCoinbase(4, wire.NewTxOut(4, script)))
	f := &fixtureNode{active: []*wire.MsgBlock{g, b1, b2, b3}, badHash: b3.BlockHash()}
	c, options := testSettings(t, f)
	ctx := context.Background()
	if err := scan(ctx, c, options); err == nil || !strings.Contains(err.Error(), "invalid block response") {
		t.Fatalf("wanted malformed block error, got %v", err)
	}
	db := readDB(t, options.path)
	expectInt(t, db, 1, "SELECT tip_height FROM scan_status")
	expectInt(t, db, 2, "SELECT sum(sats) FROM coins")

	missing := wire.NewMsgTx(2)
	outpoint := wire.OutPoint{Hash: chainhash.Hash{0xff}, Index: 42}
	missing.AddTxIn(wire.NewTxIn(&outpoint, nil, nil))
	missing.AddTxOut(wire.NewTxOut(4, script))
	invalid := testBlock(b2, 5, testCoinbase(5, wire.NewTxOut(5, script)), missing)
	f.setChain(g, b1, b2, invalid)
	if err := scan(ctx, c, options); err == nil || !strings.Contains(err.Error(), "sql: no rows") {
		t.Fatalf("wanted missing prevout error, got %v", err)
	}
	expectInt(t, db, 1, "SELECT tip_height FROM scan_status")
	expectInt(t, db, 2, "SELECT sum(sats) FROM coins")

	f.mu.Lock()
	f.badHash = chainhash.Hash{}
	f.mu.Unlock()
	f.setChain(g, b1, b2, b3)
	if err := scan(ctx, c, options); err != nil {
		t.Fatal(err)
	}
	expectInt(t, db, 3, "SELECT tip_height FROM scan_status")
	expectInt(t, db, 9, "SELECT sum(sats) FROM coins")
}

func TestReorgBeyondUndoAndPrunedNode(t *testing.T) {
	for _, pruned := range []bool{false, true} {
		t.Run(strconv.FormatBool(pruned), func(t *testing.T) {
			script := []byte{txscript.OP_TRUE}
			g := testBlock(nil, 1, testCoinbase(1, wire.NewTxOut(1, script)))
			b1 := testBlock(g, 2, testCoinbase(2, wire.NewTxOut(2, script)))
			b2 := testBlock(b1, 3, testCoinbase(3, wire.NewTxOut(3, script)))
			f := &fixtureNode{active: []*wire.MsgBlock{g, b1, b2}, pruned: pruned}
			c, options := testSettings(t, f)
			options.undoDepth = 1
			err := scan(context.Background(), c, options)
			if pruned {
				if err == nil || !strings.Contains(err.Error(), "archival node") {
					t.Fatalf("expected archival error, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			f.setChain(g, testBlock(g, 4, testCoinbase(4, wire.NewTxOut(4, script))))
			err = scan(context.Background(), c, options)
			if err == nil || !strings.Contains(err.Error(), "below retained undo floor") {
				t.Fatalf("expected deep reorg error, got %v", err)
			}
			expectInt(t, readDB(t, options.path), 2, "SELECT tip_height FROM scan_status")
		})
	}
}

func TestKeyEvidence(t *testing.T) {
	key, second := testKey(5), testKey(6)
	pk, pk2 := key.SerializeCompressed(), second.SerializeCompressed()
	signature := []byte{1, 1}
	pkh := testPkh(key, true)
	wpkh := append([]byte{txscript.OP_0, 20}, pkh[3:23]...)
	redeem := testP2PK(t, key)
	witnessLeaf := txscript.NewBaseTapLeaf(testScript(t, txscript.NewScriptBuilder().
		AddData(schnorr.SerializePubKey(second)).AddOp(txscript.OP_CHECKSIG)))
	root := witnessLeaf.TapHash()
	tapKey := txscript.ComputeTaprootOutputKey(key, root[:])
	tapScript := append([]byte{txscript.OP_1, 32}, schnorr.SerializePubKey(tapKey)...)
	cb := txscript.ControlBlock{InternalKey: key, LeafVersion: txscript.BaseLeafVersion,
		OutputKeyYIsOdd: tapKey.SerializeCompressed()[0] == 3}
	control, err := cb.ToBytes()
	if err != nil {
		t.Fatal(err)
	}
	p2sh := func(script []byte) []byte {
		address, err := btcutil.NewAddressScriptHash(script, &chaincfg.RegressionNetParams)
		if err != nil {
			t.Fatal(err)
		}
		s, err := txscript.PayToAddrScript(address)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	wsh := append([]byte{txscript.OP_0, 32}, chainhash.HashB(redeem)...)
	multi := testScript(t, txscript.NewScriptBuilder().AddInt64(1).
		AddData(pk).AddData(pk2).AddInt64(2).AddOp(txscript.OP_CHECKMULTISIG))

	tests := []struct {
		name, want string
		script     []byte
		in         *wire.TxIn
	}{
		{"bare multisig", "output_script output_script", multi, nil},
		{"P2PKH", "pkh_spend", pkh, &wire.TxIn{SignatureScript: testScript(t, txscript.NewScriptBuilder().AddData(signature).AddData(pk))}},
		{"P2PKH mismatch", "", pkh, &wire.TxIn{SignatureScript: testScript(t, txscript.NewScriptBuilder().AddData(signature).AddData(pk2))}},
		{"P2SH redeem", "p2sh_redeem", p2sh(redeem), &wire.TxIn{SignatureScript: testScript(t, txscript.NewScriptBuilder().AddData(signature).AddData(redeem))}},
		{"P2WPKH", "wpkh_spend", wpkh, &wire.TxIn{Witness: wire.TxWitness{signature, pk}}},
		{"nested P2WPKH", "p2sh_wpkh_spend", p2sh(wpkh), &wire.TxIn{SignatureScript: testScript(t, txscript.NewScriptBuilder().AddData(wpkh)), Witness: wire.TxWitness{signature, pk}}},
		{"P2WSH", "wsh_script", wsh, &wire.TxIn{Witness: wire.TxWitness{signature, redeem}}},
		{"P2WSH mismatch", "", wsh, &wire.TxIn{Witness: wire.TxWitness{signature, multi}}},
		{"nested P2WSH", "p2sh_wsh_script", p2sh(wsh), &wire.TxIn{SignatureScript: testScript(t, txscript.NewScriptBuilder().AddData(wsh)), Witness: wire.TxWitness{signature, redeem}}},
		{"Taproot output", "taproot_output", tapScript, nil},
		{"Taproot script path with annex", "taproot_internal tapscript", tapScript, &wire.TxIn{Witness: wire.TxWitness{signature, witnessLeaf.Script, control, []byte{0x50, 1}}}},
		{"Taproot false commitment", "", tapScript, &wire.TxIn{Witness: wire.TxWitness{signature, redeem, control}}},
		{"Taproot key-path spend", "", tapScript, &wire.TxIn{Witness: wire.TxWitness{make([]byte, 64)}}},
		{"OP_RETURN key-shaped data", "", testScript(t, txscript.NewScriptBuilder().AddOp(txscript.OP_RETURN).AddData(pk)), nil},
	}
	for i, test := range tests {
		t.Run(fmt.Sprintf("%02d %s", i, test.name), func(t *testing.T) {
			var kinds []string
			emit := func(m keyMatch) { kinds = append(kinds, m.kind) }
			if test.in != nil {
				spendKeys(test.script, test.in, emit)
			} else {
				outputKeys(test.script, emit)
			}
			if got := strings.Join(kinds, " "); got != test.want {
				t.Fatalf("got %q, want %q", got, test.want)
			}
		})
	}
}
