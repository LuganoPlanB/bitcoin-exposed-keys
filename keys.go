package main

import (
	"bytes"
	"crypto/sha256"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/btcutil"
	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/txscript"
	"github.com/btcsuite/btcd/wire"
)

type keyMatch struct {
	raw  []byte
	key  *btcec.PublicKey
	kind string
}

type collectKey func(keyMatch)

func observeKey(raw []byte, xOnly bool, kind string, emit collectKey) {
	var key *btcec.PublicKey
	var err error
	switch {
	case xOnly && len(raw) == 32:
		key, err = schnorr.ParsePubKey(raw)
	case !xOnly && (len(raw) == 33 || len(raw) == 65):
		key, err = btcec.ParsePubKey(raw)
	default:
		return
	}
	if err == nil {
		emit(keyMatch{raw, key, kind})
	}
}

func pkHash(script []byte) []byte {
	if txscript.IsPayToPubKeyHash(script) {
		return script[3:23]
	}
	return nil
}

func observeHashKey(hash []byte, stack [][]byte, xOnly bool, kind string, emit collectKey) {
	if hash == nil {
		return
	}
	for _, data := range stack {
		if (len(data) == 33 || len(data) == 65 || (xOnly && len(data) == 32)) &&
			bytes.Equal(btcutil.Hash160(data), hash) {
			observeKey(data, xOnly, kind, emit)
		}
	}
}

type token struct {
	op   byte
	data []byte
}

func smallInt(t token) int {
	if t.op >= txscript.OP_1 && t.op <= txscript.OP_16 {
		return int(t.op-txscript.OP_1) + 1
	}
	if len(t.data) == 1 && t.data[0] >= 1 && t.data[0] <= 20 {
		return int(t.data[0])
	}
	return 0
}

func observeScript(script []byte, xOnly bool, kind string, emit collectKey) {
	// Most outputs use hashes. Avoid tokenizing these and data-only scripts.
	if len(script) == 0 || script[0] == txscript.OP_RETURN ||
		txscript.IsPayToPubKeyHash(script) || txscript.IsPayToScriptHash(script) ||
		txscript.IsWitnessProgram(script) {
		return
	}
	tokenizer := txscript.MakeScriptTokenizer(0, script)
	recent := make([]token, 0, 22) // At most m, 20 public keys, and n.
	for tokenizer.Next() {
		op := tokenizer.Opcode()
		if len(recent) > 0 {
			switch op {
			case txscript.OP_CHECKSIG, txscript.OP_CHECKSIGVERIFY:
				observeKey(recent[len(recent)-1].data, xOnly, kind, emit)
			case txscript.OP_CHECKSIGADD:
				if xOnly {
					observeKey(recent[len(recent)-1].data, true, kind, emit)
				}
			case txscript.OP_CHECKMULTISIG, txscript.OP_CHECKMULTISIGVERIFY:
				if !xOnly {
					n := smallInt(recent[len(recent)-1])
					start := len(recent) - 1 - n
					if n > 0 && start > 0 && smallInt(recent[start-1]) > 0 && smallInt(recent[start-1]) <= n {
						for _, candidate := range recent[start : len(recent)-1] {
							observeKey(candidate.data, false, kind, emit)
						}
					}
				}
			}
		}
		if len(recent) == cap(recent) {
			copy(recent, recent[1:])
			recent = recent[:len(recent)-1]
		}
		recent = append(recent, token{op, tokenizer.Data()})
	}
}

func pushedData(script []byte) [][]byte {
	var pushes [][]byte
	t := txscript.MakeScriptTokenizer(0, script)
	for t.Next() {
		// Record every opcode position so callers can distinguish the final push.
		pushes = append(pushes, t.Data())
	}
	if t.Err() != nil {
		return nil
	}
	return pushes
}

func outputKeys(script []byte, emit collectKey) {
	if txscript.IsPayToTaproot(script) {
		observeKey(script[2:], true, "taproot_output", emit)
	} else if !unspendable(script) {
		observeScript(script, false, "output_script", emit)
	}
}

func unspendable(script []byte) bool {
	// Match CScript::IsUnspendable used by the chainstate coin cache.
	return len(script) > txscript.MaxScriptSize || (len(script) > 0 && script[0] == txscript.OP_RETURN)
}

func witnessKeys(program []byte, witness wire.TxWitness, nested bool, emit collectKey) {
	switch {
	case txscript.IsPayToWitnessPubKeyHash(program) && len(witness) == 2:
		kind := "wpkh_spend"
		if nested {
			kind = "p2sh_wpkh_spend"
		}
		observeHashKey(program[2:], witness[1:], false, kind, emit)
	case txscript.IsPayToWitnessScriptHash(program) && len(witness) > 0:
		script := witness[len(witness)-1]
		hash := sha256.Sum256(script)
		if !bytes.Equal(hash[:], program[2:]) {
			return
		}
		kind := "wsh_script"
		if nested {
			kind = "p2sh_wsh_script"
		}
		observeScript(script, false, kind, emit)
		observeHashKey(pkHash(script), witness[:len(witness)-1], false, kind, emit)
	}
}

func spendKeys(script []byte, in *wire.TxIn, emit collectKey) {
	switch {
	case txscript.IsPayToPubKeyHash(script):
		observeHashKey(script[3:23], pushedData(in.SignatureScript), false, "pkh_spend", emit)
	case txscript.IsPayToScriptHash(script):
		if !txscript.IsPushOnlyScript(in.SignatureScript) {
			return
		}
		pushes := pushedData(in.SignatureScript)
		if len(pushes) == 0 {
			return
		}
		redeem := pushes[len(pushes)-1]
		if !bytes.Equal(btcutil.Hash160(redeem), script[2:22]) {
			return
		}
		observeScript(redeem, false, "p2sh_redeem", emit)
		observeHashKey(pkHash(redeem), pushes[:len(pushes)-1], false, "p2sh_redeem", emit)
		witnessKeys(redeem, in.Witness, true, emit)
	case txscript.IsPayToTaproot(script):
		witness := in.Witness
		if len(witness) >= 2 && len(witness[len(witness)-1]) > 0 && witness[len(witness)-1][0] == 0x50 {
			witness = witness[:len(witness)-1]
		}
		if len(witness) < 2 {
			return
		}
		leaf, control := witness[len(witness)-2], witness[len(witness)-1]
		cb, err := txscript.ParseControlBlock(control)
		if err != nil || txscript.VerifyTaprootLeafCommitment(cb, script[2:], leaf) != nil {
			return
		}
		emit(keyMatch{control[1:33], cb.InternalKey, "taproot_internal"})
		if cb.LeafVersion == txscript.BaseLeafVersion {
			observeScript(leaf, true, "tapscript", emit)
			observeHashKey(pkHash(leaf), witness[:len(witness)-2], true, "tapscript", emit)
		}
	default:
		witnessKeys(script, in.Witness, false, emit)
	}
}

func scriptAddress(script []byte, net *chaincfg.Params) string {
	switch {
	case txscript.IsPayToPubKeyHash(script):
		a, _ := btcutil.NewAddressPubKeyHash(script[3:23], net)
		return a.EncodeAddress()
	case txscript.IsPayToScriptHash(script):
		a, _ := btcutil.NewAddressScriptHashFromHash(script[2:22], net)
		return a.EncodeAddress()
	case txscript.IsPayToWitnessPubKeyHash(script):
		a, _ := btcutil.NewAddressWitnessPubKeyHash(script[2:], net)
		return a.EncodeAddress()
	case txscript.IsPayToWitnessScriptHash(script):
		a, _ := btcutil.NewAddressWitnessScriptHash(script[2:], net)
		return a.EncodeAddress()
	case txscript.IsPayToTaproot(script):
		a, _ := btcutil.NewAddressTaproot(script[2:], net)
		return a.EncodeAddress()
	default:
		return ""
	}
}

type keyCandidate struct {
	digest  []byte
	wrapped bool
}

func (c keyCandidate) scripts() [][]byte {
	if c.wrapped {
		return [][]byte{append(append([]byte{txscript.OP_HASH160, 20}, c.digest...), txscript.OP_EQUAL)}
	}
	pkh := append([]byte{txscript.OP_DUP, txscript.OP_HASH160, 20}, c.digest...)
	pkh = append(pkh, txscript.OP_EQUALVERIFY, txscript.OP_CHECKSIG)
	return [][]byte{pkh, append([]byte{txscript.OP_0, 20}, c.digest...)}
}

func candidates(key *btcec.PublicKey) []keyCandidate {
	result := make([]keyCandidate, 0, 8)
	compressed := key.SerializeCompressed()
	compressed[0] ^= 1
	negated, _ := btcec.ParsePubKey(compressed)
	for _, point := range []*btcec.PublicKey{key, negated} {
		for _, serial := range [][]byte{point.SerializeCompressed(), point.SerializeUncompressed()} {
			hash := btcutil.Hash160(serial)
			program := append([]byte{txscript.OP_0, 20}, hash...)
			result = append(result, keyCandidate{hash, false}, keyCandidate{btcutil.Hash160(program), true})
		}
	}
	return result
}

func aliasDigest(script []byte) (digest []byte, wrapped bool) {
	switch {
	case txscript.IsPayToPubKeyHash(script):
		return script[3:23], false
	case txscript.IsPayToWitnessPubKeyHash(script):
		return script[2:], false
	case txscript.IsPayToScriptHash(script):
		return script[2:22], true
	default:
		return nil, false
	}
}
