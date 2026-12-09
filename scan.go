package main

import (
	"context"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
)

type scanOptions struct {
	path, network, schema string
	end, window, workers  int
	undoDepth, cacheMiB   int
}

func addressNetwork(chain string) (*chaincfg.Params, error) {
	switch chain {
	case "main":
		return &chaincfg.MainNetParams, nil
	case "test", "testnet3", "testnet4": // Testnet3 and Testnet4 share address encodings.
		return &chaincfg.TestNet3Params, nil
	case "signet":
		return &chaincfg.SigNetParams, nil
	case "regtest":
		return &chaincfg.RegressionNetParams, nil
	default:
		return nil, fmt.Errorf("unsupported node chain %q", chain)
	}
}

type scanWindow struct {
	start  int
	hashes []chainhash.Hash
	blocks []*wire.MsgBlock
	err    error
}

func fetchWindow(ctx context.Context, c *rpcClient, start, count, workers int) scanWindow {
	hashes, err := c.hashes(ctx, start, count)
	if err != nil {
		return scanWindow{err: err}
	}
	w := scanWindow{start: start, hashes: hashes, blocks: make([]*wire.MsgBlock, count)}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	fail := sync.Once{}
	for worker := 0; worker < min(count, workers); worker++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := worker; i < count; i += workers {
				block, err := c.block(ctx, hashes[i])
				if err != nil {
					fail.Do(func() {
						w.err = fmt.Errorf("height %d: %w", start+i, err)
						cancel()
					})
					return
				}
				w.blocks[i] = block
			}
		}()
	}
	wg.Wait()
	return w
}

type scanStore interface {
	checkpoint(context.Context) (checkpoint, error)
	blockHash(context.Context, int) (chainhash.Hash, error)
	apply(context.Context, *rpcClient, checkpoint, scanWindow, int, *chaincfg.Params) (checkpoint, error)
	rewind(context.Context, checkpoint, int) error
	close()
	label() string
}

func isPostgresURL(path string) bool {
	return strings.HasPrefix(path, "postgres://") || strings.HasPrefix(path, "postgresql://")
}

func openScanStore(ctx context.Context, options scanOptions, network string, genesis chainhash.Hash) (scanStore, error) {
	if isPostgresURL(options.path) {
		return openPostgresScanner(ctx, options.path, options.schema, network, genesis)
	}
	if options.schema != "" {
		return nil, fmt.Errorf("-schema requires a PostgreSQL -db URL")
	}
	db, err := openStore(ctx, options.path, options.cacheMiB, network, genesis)
	if err != nil {
		return nil, err
	}
	return &sqliteScanner{db: db, path: options.path}, nil
}

func matchingFork(ctx context.Context, c *rpcClient, db scanStore, cp checkpoint, nodeHeight int) (int, error) {
	lo, hi := -1, min(cp.height, nodeHeight)
	if hi < 0 {
		return -1, nil
	}
	matches := func(height int) (bool, error) {
		hash, err := c.hashes(ctx, height, 1)
		if err != nil {
			return false, err
		}
		stored, err := db.blockHash(ctx, height)
		return stored == hash[0], err
	}
	// The common case is a matching tip, which needs a single call.
	ok, err := matches(hi)
	if ok || err != nil {
		return hi, err
	}
	for hi-lo > 1 {
		mid := lo + (hi-lo)/2
		ok, err := matches(mid)
		if err != nil {
			return 0, err
		}
		if ok {
			lo = mid
		} else {
			hi = mid
		}
	}
	return lo, nil
}

func windowCheckpoint(cp checkpoint, w scanWindow, retainAfter int) (checkpoint, error) {
	if w.start != cp.height+1 {
		return cp, fmt.Errorf("checkpoint changed during scan; retry with a single writer")
	}
	parent := cp.hash
	for i, block := range w.blocks {
		if block.Header.PrevBlock != parent {
			return cp, fmt.Errorf("noncontiguous active chain at height %d; rerun to reconcile", w.start+i)
		}
		parent = w.hashes[i]
	}
	end := w.start + len(w.blocks) - 1
	return checkpoint{end, parent, max(cp.floor, min(end, retainAfter))}, nil
}

func confirmCheckpoint(ctx context.Context, c *rpcClient, cp checkpoint) error {
	active, err := c.hashes(ctx, cp.height, 1)
	if err != nil {
		return err
	}
	if active[0] != cp.hash {
		return fmt.Errorf("active chain changed at height %d; rerun to reconcile", cp.height)
	}
	return nil
}

func scan(ctx context.Context, c *rpcClient, options scanOptions) error {
	var info chainInfo
	if err := c.call(ctx, "getblockchaininfo", nil, &info, 1<<20); err != nil {
		return err
	}
	if info.Pruned {
		return fmt.Errorf("a full history scan requires an archival node (prune=0)")
	}
	if options.network != "" && info.Chain != options.network {
		return fmt.Errorf("expected chain %s, node reports %s", options.network, info.Chain)
	}
	net, err := addressNetwork(info.Chain)
	if err != nil {
		return err
	}
	target := info.Blocks
	if options.end >= 0 {
		if options.end > target {
			return fmt.Errorf("requested end height %d exceeds node height %d", options.end, target)
		}
		target = options.end
	}
	if info.IBD {
		log.Print("node reports initial block download; the scan covers only the confirmed height available at startup")
	}
	genesis, err := c.hashes(ctx, 0, 1)
	if err != nil {
		return err
	}
	anchor, err := c.hashes(ctx, target, 1)
	if err != nil {
		return err
	}
	db, err := openScanStore(ctx, options, info.Chain, genesis[0])
	if err != nil {
		return err
	}
	defer db.close()
	cp, err := db.checkpoint(ctx)
	if err != nil {
		return err
	}
	fork, err := matchingFork(ctx, c, db, cp, info.Blocks)
	if err != nil {
		return err
	}
	if fork > target {
		return fmt.Errorf("database already covers height %d on this chain; use a different destination to scan through %d", fork, target)
	}
	if fork < cp.height {
		log.Printf("rewinding heights %d to %d after a reorg", fork+1, cp.height)
		if err := db.rewind(ctx, cp, fork); err != nil {
			return err
		}
		cp, err = db.checkpoint(ctx)
		if err != nil {
			return err
		}
	}
	log.Printf("%s scan from height %d through %d (%s)", info.Chain, cp.height+1, target, anchor[0])
	runCtx, cancel := context.WithCancel(ctx)
	results := make(chan scanWindow)
	prefetchDone := make(chan struct{})
	go func(next int) {
		defer close(prefetchDone)
		defer close(results)
		for next <= target {
			count := min(options.window, target-next+1)
			w := fetchWindow(runCtx, c, next, count, options.workers)
			select {
			case results <- w:
			case <-runCtx.Done():
				return
			}
			if w.err != nil {
				return
			}
			next += count
		}
	}(cp.height + 1)
	defer func() {
		cancel()
		<-prefetchDone
	}()
	lastLog := time.Now()
	lastHeight := cp.height
	for w := range results {
		if w.err != nil {
			return w.err
		}
		end := w.start + len(w.blocks) - 1
		if end == target && w.hashes[len(w.hashes)-1] != anchor[0] {
			return fmt.Errorf("target block changed while scanning; rerun to reconcile")
		}
		cp, err = db.apply(ctx, c, cp, w, target-options.undoDepth, net)
		if err != nil {
			return err
		}
		if elapsed := time.Since(lastLog); elapsed >= 10*time.Second {
			log.Printf("committed %d/%d (%.1f blocks/s)", cp.height, target, float64(cp.height-lastHeight)/elapsed.Seconds())
			lastLog, lastHeight = time.Now(), cp.height
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	active, err := c.hashes(ctx, target, 1)
	if err != nil {
		return err
	}
	if cp.height != target || cp.hash != anchor[0] || active[0] != cp.hash {
		return fmt.Errorf("node tip snapshot changed; rerun to reconcile")
	}
	log.Printf("indexed through height %d (%s) in %s", cp.height, cp.hash, db.label())
	return nil
}
