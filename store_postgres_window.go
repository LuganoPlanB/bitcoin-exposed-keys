package main

import (
	"context"
	"fmt"
	"math"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
	"github.com/jackc/pgx/v5"
)

type postgresWindowCoin struct {
	coin
	outpoint   wire.OutPoint
	address    *string
	spentAfter int64
	fromStore  bool
}

type postgresWindowKey struct {
	x        [32]byte
	key      *btcec.PublicKey
	height   int
	sequence int64
}

type postgresWindowEvidence struct {
	script, raw []byte
	key         *postgresWindowKey
	kind        string
	height      int
	txid        chainhash.Hash
	position    int
	sequence    int64
}

type postgresWindowUndo struct {
	height   int
	outpoint wire.OutPoint
	before   *postgresWindowCoin
}

type postgresWindow struct {
	net      *chaincfg.Params
	live     map[wire.OutPoint]*postgresWindowCoin
	created  []*postgresWindowCoin
	spent    []*postgresWindowCoin
	keys     map[[32]byte]*postgresWindowKey
	evidence []postgresWindowEvidence
	undo     []postgresWindowUndo

	height   int
	sequence int64
	undoSeen map[wire.OutPoint]struct{}
}

func copyScanRows[T any](ctx context.Context, tx pgx.Tx, schema, table string, columns []string, values []T, encode func(T) []any) error {
	if len(values) == 0 {
		return nil
	}
	_, err := tx.CopyFrom(ctx, pgx.Identifier{schema, table}, columns, pgx.CopyFromSlice(len(values), func(i int) ([]any, error) {
		return encode(values[i]), nil
	}))
	if err != nil {
		return fmt.Errorf("copy %s: %w", table, err)
	}
	return nil
}

func loadPostgresWindow(ctx context.Context, tx pgx.Tx, window scanWindow, net *chaincfg.Params, floor int) (*postgresWindow, error) {
	w := &postgresWindow{net: net, live: make(map[wire.OutPoint]*postgresWindowCoin), keys: make(map[[32]byte]*postgresWindowKey)}
	var outpoints []wire.OutPoint
	seen := make(map[wire.OutPoint]struct{})
	add := func(p wire.OutPoint) {
		if _, ok := seen[p]; !ok {
			outpoints = append(outpoints, p)
			seen[p] = struct{}{}
		}
	}
	for i, block := range window.blocks {
		if overwritesCoinbase(window.start+i, window.hashes[i], net) {
			cb := block.Transactions[0]
			hash := cb.TxHash()
			for vout := range cb.TxOut {
				add(wire.OutPoint{Hash: hash, Index: uint32(vout)})
			}
		}
		for _, tx := range block.Transactions[1:] {
			for _, in := range tx.TxIn {
				add(in.PreviousOutPoint)
			}
		}
	}
	if err := copyScanRows(ctx, tx, "pg_temp", "scan_outpoints", []string{"txid", "vout"}, outpoints,
		func(p wire.OutPoint) []any { return []any{postgresHash(p.Hash), p.Index} }); err != nil {
		return nil, err
	}
	if len(outpoints) != 0 {
		if err := w.loadCoins(ctx, tx); err != nil {
			return nil, err
		}
	}
	for i, block := range window.blocks {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		w.height = window.start + i
		if w.height > floor {
			w.undoSeen = make(map[wire.OutPoint]struct{})
		}
		if err := walkBlock(w.height, block, net, w); err != nil {
			return nil, fmt.Errorf("index block %d: %w", w.height, err)
		}
	}
	return w, nil
}

func (w *postgresWindow) loadCoins(ctx context.Context, tx pgx.Tx) error {
	if _, err := tx.Exec(ctx, "ANALYZE pg_temp.scan_outpoints"); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `SELECT c.txid, c.vout, c.script, c.sats, c.height, c.coinbase, c.address
		FROM pg_temp.scan_outpoints p JOIN coins c USING (txid, vout)`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		c := &postgresWindowCoin{fromStore: true, spentAfter: math.MaxInt64}
		var txid []byte
		if err := rows.Scan(&txid, &c.outpoint.Index, &c.script, &c.sats, &c.height, &c.coinbase, &c.address); err != nil {
			return err
		}
		c.outpoint.Hash = wireHash(txid)
		w.live[c.outpoint] = c
	}
	return rows.Err()
}

func (w *postgresWindow) rememberUndo(p wire.OutPoint, before *postgresWindowCoin) {
	if w.undoSeen == nil {
		return
	}
	if _, ok := w.undoSeen[p]; !ok {
		w.undoSeen[p] = struct{}{}
		w.undo = append(w.undo, postgresWindowUndo{w.height, p, before})
	}
}

func (w *postgresWindow) spendCoin(p wire.OutPoint) (coin, error) {
	c := w.live[p]
	if c == nil {
		return coin{}, fmt.Errorf("previous output is missing")
	}
	w.sequence++
	c.spentAfter = w.sequence
	delete(w.live, p)
	if c.fromStore {
		w.spent = append(w.spent, c)
	}
	if c.height != w.height {
		w.rememberUndo(p, c)
	}
	return c.coin, nil
}

func (w *postgresWindow) addCoin(p wire.OutPoint, c coin, overwrite bool) error {
	if w.live[p] != nil {
		if !overwrite {
			return fmt.Errorf("outpoint already exists")
		}
		if _, err := w.spendCoin(p); err != nil {
			return err
		}
	}
	w.sequence++
	w.rememberUndo(p, nil)
	output := &postgresWindowCoin{coin: c, outpoint: p, spentAfter: math.MaxInt64}
	if address := scriptAddress(c.script, w.net); address != "" {
		output.address = &address
	}
	w.created = append(w.created, output)
	w.live[p] = output
	return nil
}

func (w *postgresWindow) record(script []byte, match keyMatch, height int, txid chainhash.Hash, position int) error {
	w.sequence++
	x := [32]byte(match.key.SerializeCompressed()[1:])
	key := w.keys[x]
	if key == nil {
		key = &postgresWindowKey{x, match.key, height, w.sequence}
		w.keys[x] = key
	}
	w.evidence = append(w.evidence, postgresWindowEvidence{script, match.raw, key, match.kind, height, txid, position, w.sequence})
	return nil
}

type postgresCandidateScript struct {
	script  []byte
	digest  []byte
	wrapped bool
	keyID   int64
	address string
	*postgresWindowKey
}

func (w *postgresWindow) stageKeys(ctx context.Context, tx pgx.Tx) error {
	if len(w.evidence) == 0 {
		return nil
	}
	if err := copyScanRows(ctx, tx, "pg_temp", "scan_evidence",
		[]string{"script", "key_x", "key_bytes", "kind", "address", "height", "txid", "position", "sequence"},
		w.evidence, func(o postgresWindowEvidence) []any {
			var address any
			if a := scriptAddress(o.script, w.net); a != "" {
				address = a
			}
			return []any{o.script, o.key.x[:], o.raw, o.kind, address, o.height, postgresHash(o.txid), o.position, o.sequence}
		}); err != nil {
		return err
	}
	rows, err := tx.Query(ctx, `INSERT INTO public_keys (key_x, first_height)
		SELECT DISTINCT ON (key_x) key_x, height FROM pg_temp.scan_evidence ORDER BY key_x, sequence
		ON CONFLICT (key_x) DO NOTHING RETURNING id, key_x`)
	if err != nil {
		return err
	}
	var fresh []*postgresWindowKey
	var staged []postgresCandidateScript
	for rows.Next() {
		var id int64
		var bytes []byte
		if err := rows.Scan(&id, &bytes); err != nil {
			rows.Close()
			return err
		}
		key := w.keys[[32]byte(bytes)]
		fresh = append(fresh, key)
		for _, candidate := range candidates(key.key) {
			for _, script := range candidate.scripts() {
				staged = append(staged, postgresCandidateScript{
					script, candidate.digest, candidate.wrapped, id, scriptAddress(script, w.net), key,
				})
			}
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := copyScanRows(ctx, tx, "pg_temp", "scan_new_keys", []string{"key_x", "height", "sequence"}, fresh,
		func(k *postgresWindowKey) []any { return []any{k.x[:], k.height, k.sequence} }); err != nil {
		return err
	}
	return copyScanRows(ctx, tx, "pg_temp", "scan_candidates",
		[]string{"script", "digest", "wrapped", "key_id", "address", "height", "sequence"}, staged,
		func(c postgresCandidateScript) []any {
			return []any{c.script, c.digest, c.wrapped, c.keyID, c.address, c.height, c.sequence}
		})
}

func (w *postgresWindow) flush(ctx context.Context, tx pgx.Tx, schema string, window scanWindow) error {
	if err := copyScanRows(ctx, tx, "pg_temp", "scan_spent", []string{"txid", "vout", "sequence"}, w.spent,
		func(c *postgresWindowCoin) []any {
			return []any{postgresHash(c.outpoint.Hash), c.outpoint.Index, c.spentAfter}
		}); err != nil {
		return err
	}
	if err := w.stageKeys(ctx, tx); err != nil {
		return err
	}
	var funding, unspent []*postgresWindowCoin
	for _, c := range w.created {
		if d, _ := aliasDigest(c.script); d != nil {
			funding = append(funding, c)
		}
		if c.spentAfter == math.MaxInt64 {
			unspent = append(unspent, c)
		}
	}
	if err := copyScanRows(ctx, tx, "pg_temp", "scan_funding",
		[]string{"script", "digest", "wrapped", "address", "height", "spent_after"}, funding,
		func(c *postgresWindowCoin) []any {
			digest, wrapped := aliasDigest(c.script)
			return []any{c.script, digest, wrapped, c.address, c.height, c.spentAfter}
		}); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		ANALYZE pg_temp.scan_spent, pg_temp.scan_funding, pg_temp.scan_new_keys, pg_temp.scan_evidence, pg_temp.scan_candidates;
		`+postgresScanMatches+`
		DELETE FROM coins c USING pg_temp.scan_spent s WHERE c.txid = s.txid AND c.vout = s.vout;
	`); err != nil {
		return err
	}
	if err := copyScanRows(ctx, tx, schema, "coins",
		[]string{"txid", "vout", "script", "sats", "height", "coinbase", "address"}, unspent,
		func(c *postgresWindowCoin) []any {
			return []any{postgresHash(c.outpoint.Hash), c.outpoint.Index, c.script, c.sats, c.height, c.coinbase, c.address}
		}); err != nil {
		return err
	}
	if err := copyScanRows(ctx, tx, schema, "coin_undo",
		[]string{"height", "txid", "vout", "script", "sats", "created_height", "coinbase", "address"}, w.undo,
		func(u postgresWindowUndo) []any {
			row := []any{u.height, postgresHash(u.outpoint.Hash), u.outpoint.Index, nil, nil, nil, nil, nil}
			if c := u.before; c != nil {
				row[3], row[4], row[5], row[6], row[7] = nonNullScript(c.script), c.sats, c.height, c.coinbase, c.address
			}
			return row
		}); err != nil {
		return err
	}
	_, err := tx.CopyFrom(ctx, pgx.Identifier{schema, "blocks"}, []string{"height", "hash", "time"},
		pgx.CopyFromSlice(len(window.blocks), func(i int) ([]any, error) {
			return []any{window.start + i, postgresHash(window.hashes[i]), window.blocks[i].Header.Timestamp.Unix()}, nil
		}))
	return err
}
