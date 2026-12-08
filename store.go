package main

import (
	"bytes"
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strconv"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	_ "github.com/mattn/go-sqlite3"
)

//go:embed schema.sql
var schema string

const applicationID = 1113081137

type checkpoint struct {
	height int
	hash   chainhash.Hash
	floor  int
}

func openStore(ctx context.Context, path string, cacheMiB int, network string, genesis chainhash.Hash) (*sql.DB, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "file", Path: absolute}
	u.RawQuery = url.Values{
		"_busy_timeout": {"5000"}, "_foreign_keys": {"on"}, "_cache_size": {strconv.Itoa(-1024 * cacheMiB)},
		"_synchronous": {"NORMAL"}, "_txlock": {"immediate"},
	}.Encode()
	db, err := sql.Open("sqlite3", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := initStore(ctx, db, network, genesis); err != nil {
		db.Close()
		return nil, err
	}
	var journal string
	err = db.QueryRowContext(ctx, "PRAGMA journal_mode = WAL").Scan(&journal)
	if err != nil || journal != "wal" {
		db.Close()
		return nil, fmt.Errorf("enable SQLite WAL (%s): %v", journal, err)
	}
	return db, nil
}

func initStore(ctx context.Context, db *sql.DB, network string, genesis chainhash.Hash) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var id, version int
	if err := tx.QueryRowContext(ctx, "PRAGMA application_id").Scan(&id); err != nil {
		return err
	}
	if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	switch {
	case id == 0 && version == 0:
		var tables int
		if err := tx.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_schema").Scan(&tables); err != nil {
			return err
		}
		if tables != 0 {
			return fmt.Errorf("refusing to initialize an unrelated SQLite database")
		}
		if _, err := tx.ExecContext(ctx, schema); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO chain_state VALUES (1, ?, ?, -1)", network, genesis[:]); err != nil {
			return err
		}
	case id != applicationID || version != 1:
		return fmt.Errorf("unsupported SQLite application ID or schema version (%d, %d)", id, version)
	}
	var oldNetwork string
	var oldGenesis []byte
	if err := tx.QueryRowContext(ctx, "SELECT network, genesis FROM chain_state").Scan(&oldNetwork, &oldGenesis); err != nil {
		return err
	}
	if oldNetwork != network || !bytes.Equal(oldGenesis, genesis[:]) {
		return fmt.Errorf("database belongs to another chain (%s)", oldNetwork)
	}
	return tx.Commit()
}

type queryRower interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func readCheckpoint(ctx context.Context, db queryRower) (checkpoint, error) {
	var cp checkpoint
	var hash []byte
	err := db.QueryRowContext(ctx, "SELECT tip_height, tip_hash, undo_floor FROM scan_status").Scan(&cp.height, &hash, &cp.floor)
	copy(cp.hash[:], hash)
	return cp, err
}

type batchWriter struct {
	ctx            context.Context
	net            *chaincfg.Params
	plainAdd       *sql.Stmt
	spend          *sql.Stmt
	hasScript      *sql.Stmt
	undo           *sql.Stmt
	addKey         *sql.Stmt
	addAlias       *sql.Stmt
	findKey        *sql.Stmt
	addCandidate   *sql.Stmt
	findCandidates *sql.Stmt
	matchOutput    *sql.Stmt
	addMatch       *sql.Stmt
	addBlock       *sql.Stmt
}

func prepareWriter(ctx context.Context, tx *sql.Tx, net *chaincfg.Params) (*batchWriter, error) {
	w := &batchWriter{ctx: ctx, net: net}
	for _, spec := range []struct {
		slot  **sql.Stmt
		query string
	}{
		{&w.plainAdd, "INSERT INTO coins VALUES (?, ?, ?, ?, ?, ?)"},
		{&w.spend, "DELETE FROM coins WHERE txid = ? AND vout = ? RETURNING script, sats, height, coinbase"},
		{&w.hasScript, "SELECT EXISTS(SELECT 1 FROM coins WHERE script = ?)"},
		{&w.undo, "INSERT OR IGNORE INTO coin_undo VALUES (?, ?, ?, ?, ?, ?, ?)"},
		{&w.addKey, "INSERT INTO public_keys(key_x, first_height) VALUES (?, ?) ON CONFLICT(key_x) DO NOTHING RETURNING id"},
		{&w.findKey, "SELECT id FROM public_keys WHERE key_x = ?"},
		{&w.addCandidate, "INSERT OR IGNORE INTO key_candidates VALUES (?, ?, ?)"},
		{&w.findCandidates, "SELECT EXISTS(SELECT 1 FROM key_candidates WHERE digest = ? AND wrapped = ?)"},
		{&w.addAlias, "INSERT OR IGNORE INTO key_aliases VALUES (?, ?, ?, ?)"},
		{&w.matchOutput, "INSERT OR IGNORE INTO key_aliases SELECT ?, key_id, ?, ? FROM key_candidates WHERE digest = ? AND wrapped = ?"},
		{&w.addMatch, "INSERT OR IGNORE INTO key_observations VALUES (?, ?, ?, ?, NULLIF(?, ''), ?, ?, ?)"},
		{&w.addBlock, "INSERT INTO blocks VALUES (?, ?, ?)"},
	} {
		stmt, err := tx.PrepareContext(ctx, spec.query)
		if err != nil {
			return nil, err
		}
		*spec.slot = stmt
	}
	return w, nil
}

type coin struct {
	script   []byte
	sats     int64
	height   int
	coinbase bool
}

func nonNullScript(script []byte) []byte {
	if script == nil {
		return []byte{}
	}
	return script
}

func (w *batchWriter) captureUndo(height int, outpoint wire.OutPoint, previous *coin) error {
	var script, sats, created, coinbase any
	if previous != nil {
		script, sats, created, coinbase = nonNullScript(previous.script), previous.sats, previous.height, previous.coinbase
	}
	_, err := w.undo.ExecContext(w.ctx, height, outpoint.Hash[:], outpoint.Index, script, sats, created, coinbase)
	return err
}

func (w *batchWriter) record(script []byte, match keyMatch, height int, txid chainhash.Hash, position int) error {
	x := match.key.SerializeCompressed()[1:]
	var id int64
	err := w.addKey.QueryRowContext(w.ctx, x, height).Scan(&id)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if err := w.findKey.QueryRowContext(w.ctx, x).Scan(&id); err != nil {
			return err
		}
	case err != nil:
		return err
	default:
		// Funding may predate the first public-key observation. Backfill
		// matching coins already in the working set, including these aliases.
		for _, candidate := range candidates(match.key) {
			if _, err := w.addCandidate.ExecContext(w.ctx, candidate.digest, candidate.wrapped, id); err != nil {
				return err
			}
			for _, script := range candidate.scripts() {
				var funded bool
				if err := w.hasScript.QueryRowContext(w.ctx, script).Scan(&funded); err != nil {
					return err
				}
				if funded {
					if _, err := w.addAlias.ExecContext(w.ctx, script, id, scriptAddress(script, w.net), height); err != nil {
						return err
					}
				}
			}
		}
	}
	_, err = w.addMatch.ExecContext(w.ctx, script, match.raw, match.kind, id, scriptAddress(script, w.net), height, txid[:], position)
	return err
}

func (w *batchWriter) matchFunding(script []byte, height int) error {
	digest, wrapped := aliasDigest(script)
	if digest == nil {
		return nil
	}
	var candidate bool
	if err := w.findCandidates.QueryRowContext(w.ctx, digest, wrapped).Scan(&candidate); err != nil || !candidate {
		return err
	}
	_, err := w.matchOutput.ExecContext(w.ctx, script, scriptAddress(script, w.net), height, digest, wrapped)
	return err
}

func (w *batchWriter) applyBlock(height int, block *wire.MsgBlock, keepUndo bool) error {
	hash := block.BlockHash()
	// These exact mainnet blocks historically overwrote an existing coinbase.
	overwriteCoinbase := w.net == &chaincfg.MainNetParams &&
		((height == 91842 && hash.String() == "00000000000a4d0a398161ffc163c503763b1f4360639393e0e4c8e300e0caec") ||
			(height == 91880 && hash.String() == "00000000000743f190a18c5577a3c2d2a1f610ae9601ac046a38084ccb7cd721"))
	for index, tx := range block.Transactions {
		txid := tx.TxHash()
		var keyErr error
		collector := func(script []byte, position int) collectKey {
			return func(match keyMatch) {
				if keyErr == nil {
					keyErr = w.record(script, match, height, txid, position)
				}
			}
		}
		coinbase := index == 0
		if !coinbase {
			for vin, in := range tx.TxIn {
				p := in.PreviousOutPoint
				var previous coin
				err := w.spend.QueryRowContext(w.ctx, p.Hash[:], p.Index).Scan(
					&previous.script, &previous.sats, &previous.height, &previous.coinbase)
				if err != nil {
					return fmt.Errorf("spend %s:%d: %w", p.Hash, p.Index, err)
				}
				if keepUndo && previous.height != height {
					if err := w.captureUndo(height, p, &previous); err != nil {
						return err
					}
				}
				spendKeys(previous.script, in, collector(previous.script, vin))
			}
		}
		for vout, out := range tx.TxOut {
			outputKeys(out.PkScript, collector(out.PkScript, vout))
			if height == 0 || unspendable(out.PkScript) {
				continue
			}
			p := wire.OutPoint{Hash: txid, Index: uint32(vout)}
			var previous *coin
			if overwriteCoinbase && coinbase {
				var old coin
				err := w.spend.QueryRowContext(w.ctx, txid[:], vout).Scan(&old.script, &old.sats, &old.height, &old.coinbase)
				if err == nil {
					previous = &old
				} else if !errors.Is(err, sql.ErrNoRows) {
					return err
				}
			}
			if keepUndo {
				if err := w.captureUndo(height, p, previous); err != nil {
					return err
				}
			}
			if _, err := w.plainAdd.ExecContext(w.ctx, txid[:], vout, nonNullScript(out.PkScript), out.Value, height, coinbase); err != nil {
				return fmt.Errorf("add %s:%d: %w", txid, vout, err)
			}
			if err := w.matchFunding(out.PkScript, height); err != nil {
				return err
			}
		}
		if keyErr != nil {
			return fmt.Errorf("record key exposure in %s: %w", txid, keyErr)
		}
	}
	_, err := w.addBlock.ExecContext(w.ctx, height, hash[:], block.Header.Timestamp.Unix())
	return err
}

func refreshFloor(ctx context.Context, tx *sql.Tx, floor int) error {
	if _, err := tx.ExecContext(ctx, "DELETE FROM coin_undo WHERE height <= ?", floor); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "UPDATE chain_state SET undo_floor = ?", floor)
	return err
}

func rewind(ctx context.Context, db *sql.DB, tip checkpoint, fork int) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	current, err := readCheckpoint(ctx, tx)
	if err != nil {
		return err
	}
	if current != tip {
		return fmt.Errorf("checkpoint changed during reorg reconciliation")
	}
	if fork < tip.floor {
		return fmt.Errorf("reorg fork at %d is below retained undo floor %d; scan into a new database", fork, tip.floor)
	}
	for height := tip.height; height > fork; height-- {
		if _, err := tx.ExecContext(ctx, `
		DELETE FROM coins WHERE (txid, vout) IN (SELECT txid, vout FROM coin_undo WHERE height = ?)`, height); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
		INSERT INTO coins SELECT txid, vout, script, sats, created_height, coinbase
		FROM coin_undo WHERE height = ? AND script IS NOT NULL`, height); err != nil {
			return err
		}
	}
	for _, tableHeight := range [][2]string{{"coin_undo", "height"}, {"key_observations", "height"}, {"key_aliases", "height"}, {"public_keys", "first_height"}, {"blocks", "height"}} {
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+tableHeight[0]+" WHERE "+tableHeight[1]+" > ?", fork); err != nil {
			return err
		}
	}
	return tx.Commit()
}
