package main

import (
	"fmt"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
)

type blockSink interface {
	spendCoin(wire.OutPoint) (coin, error)
	addCoin(wire.OutPoint, coin, bool) error
	record([]byte, keyMatch, int, chainhash.Hash, int) error
}

// These exact mainnet blocks historically overwrote an existing coinbase.
func overwritesCoinbase(height int, hash chainhash.Hash, net *chaincfg.Params) bool {
	return net == &chaincfg.MainNetParams &&
		((height == 91842 && hash.String() == "00000000000a4d0a398161ffc163c503763b1f4360639393e0e4c8e300e0caec") ||
			(height == 91880 && hash.String() == "00000000000743f190a18c5577a3c2d2a1f610ae9601ac046a38084ccb7cd721"))
}

func walkBlock(height int, block *wire.MsgBlock, net *chaincfg.Params, sink blockSink) error {
	overwriteCoinbase := overwritesCoinbase(height, block.BlockHash(), net)
	for index, tx := range block.Transactions {
		txid := tx.TxHash()
		var keyErr error
		collector := func(script []byte, position int) collectKey {
			return func(match keyMatch) {
				if keyErr == nil {
					keyErr = sink.record(script, match, height, txid, position)
				}
			}
		}
		coinbase := index == 0
		if !coinbase {
			for vin, in := range tx.TxIn {
				p := in.PreviousOutPoint
				previous, err := sink.spendCoin(p)
				if err != nil {
					return fmt.Errorf("spend %s:%d: %w", p.Hash, p.Index, err)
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
			c := coin{nonNullScript(out.PkScript), out.Value, height, coinbase}
			if err := sink.addCoin(p, c, overwriteCoinbase && coinbase); err != nil {
				return fmt.Errorf("add %s:%d: %w", txid, vout, err)
			}
		}
		if keyErr != nil {
			return fmt.Errorf("record key exposure in %s: %w", txid, keyErr)
		}
	}
	return nil
}
