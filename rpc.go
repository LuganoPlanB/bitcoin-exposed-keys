package main

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/btcsuite/btcd/chaincfg/chainhash"
	"github.com/btcsuite/btcd/wire"
)

const maxBlockBytes = 4_000_000

type rpcClient struct {
	url, user, password string
	http                *http.Client
	rest                bool
}

type request struct {
	Version string `json:"jsonrpc"`
	ID      int    `json:"id"`
	Method  string `json:"method"`
	Params  []any  `json:"params"`
}

type reply struct {
	ID     *int            `json:"id"`
	Result json.RawMessage `json:"result"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

type chainInfo struct {
	Chain  string `json:"chain"`
	Blocks int    `json:"blocks"`
	Pruned bool   `json:"pruned"`
	IBD    bool   `json:"initialblockdownload"`
}

func (c *rpcClient) roundTrip(ctx context.Context, method, path string, body []byte, limit int) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.url+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if method == http.MethodPost {
		req.SetBasicAuth(c.user, c.password)
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("node HTTP %s for %s", res.Status, path)
	}
	output, err := io.ReadAll(io.LimitReader(res.Body, int64(limit)+1))
	if len(output) > limit {
		return nil, fmt.Errorf("node response exceeded %d bytes", limit)
	}
	return output, err
}

func (c *rpcClient) rpc(ctx context.Context, message, result any, limit int) error {
	body, err := json.Marshal(message)
	if err != nil {
		return err
	}
	data, err := c.roundTrip(ctx, http.MethodPost, "/", body, limit)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, result); err != nil {
		return fmt.Errorf("invalid RPC reply: %w", err)
	}
	return nil
}

func (r reply) decode(result any) error {
	if r.Error != nil {
		return fmt.Errorf("RPC error %d: %s", r.Error.Code, r.Error.Message)
	}
	if len(r.Result) == 0 || bytes.Equal(r.Result, []byte("null")) {
		return fmt.Errorf("RPC reply has no result")
	}
	return json.Unmarshal(r.Result, result)
}

func (c *rpcClient) call(ctx context.Context, method string, params []any, result any, limit int) error {
	if params == nil {
		params = []any{}
	}
	var res reply
	err := c.rpc(ctx, request{"2.0", 0, method, params}, &res, limit)
	if err == nil {
		if res.ID == nil || *res.ID != 0 {
			err = fmt.Errorf("unexpected RPC reply ID")
		} else {
			err = res.decode(result)
		}
	}
	if err != nil {
		return fmt.Errorf("%s: %w", method, err)
	}
	return nil
}

func (c *rpcClient) hashes(ctx context.Context, start, count int) ([]chainhash.Hash, error) {
	batch := make([]request, count)
	for i := range batch {
		batch[i] = request{"2.0", i, "getblockhash", []any{start + i}}
	}
	var responses []reply
	if err := c.rpc(ctx, batch, &responses, count*256+1024); err != nil {
		return nil, fmt.Errorf("getblockhash batch at %d: %w", start, err)
	}
	if len(responses) != count {
		return nil, fmt.Errorf("getblockhash batch at %d: expected %d replies, got %d", start, count, len(responses))
	}
	hashes := make([]chainhash.Hash, count)
	seen := make([]bool, count)
	for _, res := range responses {
		if res.ID == nil || *res.ID < 0 || *res.ID >= count || seen[*res.ID] {
			return nil, fmt.Errorf("unexpected getblockhash batch reply ID")
		}
		i := *res.ID
		seen[i] = true
		var text string
		if err := res.decode(&text); err != nil {
			return nil, fmt.Errorf("getblockhash %d: %w", start+i, err)
		}
		if len(text) != chainhash.MaxHashStringSize {
			return nil, fmt.Errorf("invalid block hash at height %d", start+i)
		}
		if err := chainhash.Decode(&hashes[i], text); err != nil {
			return nil, err
		}
	}
	return hashes, nil
}

func (c *rpcClient) block(ctx context.Context, hash chainhash.Hash) (*wire.MsgBlock, error) {
	var raw []byte
	var err error
	if c.rest {
		raw, err = c.roundTrip(ctx, http.MethodGet, "/rest/block/"+hash.String()+".bin", nil, maxBlockBytes)
	} else {
		var encoded string
		err = c.call(ctx, "getblock", []any{hash.String(), 0}, &encoded, 2*maxBlockBytes+1024)
		if err == nil {
			raw, err = hex.DecodeString(encoded)
		}
	}
	if err != nil {
		return nil, fmt.Errorf("read block %s: %w", hash, err)
	}
	if len(raw) > maxBlockBytes {
		return nil, fmt.Errorf("oversized block %s", hash)
	}
	var block wire.MsgBlock
	reader := bytes.NewReader(raw)
	if err := block.Deserialize(reader); err != nil {
		return nil, fmt.Errorf("decode block %s: %w", hash, err)
	}
	if reader.Len() != 0 || block.BlockHash() != hash || len(block.Transactions) == 0 {
		return nil, fmt.Errorf("invalid block response for %s", hash)
	}
	return &block, nil
}

func checkedURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") ||
		u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return "", fmt.Errorf("RPC URL must be an HTTP(S) origin without credentials or a path")
	}
	return strings.TrimSuffix(u.String(), "/"), nil
}
