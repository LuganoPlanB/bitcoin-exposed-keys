package main

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/url"
	"path/filepath"
	"slices"
)

const scriptsForAddress = `
	SELECT script FROM key_observations WHERE address = ?
	UNION SELECT script FROM key_aliases WHERE address = ?`

const keysForAddress = `
	SELECT key_id FROM key_observations WHERE address = ?
	UNION SELECT key_id FROM key_aliases WHERE address = ?`

type queryOptions struct {
	path, address, key, script string
	limit, offset              int
	minSats                    int64
}

func runQuery(ctx context.Context, command string, args []string, out, errOut io.Writer) error {
	var options queryOptions
	flags := flag.NewFlagSet("bitcoin-exposed-keys "+command, flag.ContinueOnError)
	flags.SetOutput(errOut)
	flags.StringVar(&options.path, "db", "exposed-keys.sqlite", "existing SQLite database")
	if command != "status" {
		flags.IntVar(&options.limit, "limit", 100, "maximum rows (0 returns all matches)")
		flags.IntVar(&options.offset, "offset", 0, "matching rows to skip")
		flags.StringVar(&options.address, "address", "", "match a canonical Bitcoin address")
	}
	switch command {
	case "addresses":
		flags.Int64Var(&options.minSats, "min-sats", 0, "minimum confirmed balance in satoshis")
	case "keys", "observations":
		flags.StringVar(&options.key, "x", "", "match an exposed x-coordinate (64 hex digits)")
	case "utxos":
		flags.StringVar(&options.script, "script", "", "match an exact locking script (hex)")
	}
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || options.path == "" || options.limit < 0 || options.offset < 0 || options.minSats < 0 {
		return fmt.Errorf("invalid query arguments; see %s -help", command)
	}
	statement, params, err := options.statement(command)
	if err != nil {
		return err
	}
	db, err := openQueryDB(ctx, options.path)
	if err != nil {
		return err
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, statement, params...)
	if err != nil {
		return err
	}
	defer rows.Close()
	return writeQueryJSON(rows, command == "status", out)
}

func openQueryDB(ctx context.Context, path string) (*sql.DB, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	u := url.URL{Scheme: "file", Path: absolute, RawQuery: "mode=ro&_query_only=on&_busy_timeout=5000"}
	db, err := sql.Open("sqlite3", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if err := checkQuerySchema(ctx, db); err != nil {
		db.Close()
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	return db, nil
}

func checkQuerySchema(ctx context.Context, db *sql.DB) error {
	var application, schemaVersion int
	if err := db.QueryRowContext(ctx, "PRAGMA application_id").Scan(&application); err != nil {
		return err
	}
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&schemaVersion); err != nil {
		return err
	}
	if application != applicationID || schemaVersion != 1 {
		return fmt.Errorf("unsupported SQLite application ID or schema version (%d, %d)", application, schemaVersion)
	}
	return nil
}

func (q queryOptions) statement(command string) (string, []any, error) {
	if command == "status" {
		return "SELECT network, genesis, undo_floor, tip_height, tip_hash, tip_time FROM scan_status", nil, nil
	}
	var sql, order string
	var args []any
	var filters []string
	switch command {
	case "addresses":
		if q.address == "" {
			sql = "SELECT address, script, balance_sats, utxos, immature_coinbase_sats, oldest_utxo_height FROM exposed_balances"
			filters = append(filters, "address IS NOT NULL", "balance_sats >= ?")
			args = append(args, q.minSats)
			order = "balance_sats DESC, address, script"
		} else {
			sql = `WITH wanted(script) AS (` + scriptsForAddress + `)
				SELECT ? AS address, w.script, COALESCE(SUM(c.sats), 0) AS balance_sats, COUNT(c.txid) AS utxos,
				       COALESCE(SUM(CASE WHEN c.coinbase = 1 AND c.height + 100 > tip.height + 1
				                        THEN c.sats ELSE 0 END), 0) AS immature_coinbase_sats,
				       MIN(c.height) AS oldest_utxo_height
				FROM wanted w CROSS JOIN (SELECT MAX(height) AS height FROM blocks) tip
				LEFT JOIN coins c ON c.script = w.script
				GROUP BY w.script HAVING balance_sats >= ?`
			args = append(args, q.address, q.address, q.address, q.minSats)
			order = "balance_sats DESC, address, w.script"
		}
	case "keys":
		sql = "SELECT k.key_x, k.first_height FROM public_keys k"
		if q.address != "" {
			filters = append(filters, "k.id IN ("+keysForAddress+")")
			args = append(args, q.address, q.address)
		}
		order = "k.first_height, k.key_x"
	case "observations":
		sql = `SELECT k.key_x, o.key_bytes, o.kind, o.address, o.script, o.height, o.txid, o.position
			FROM key_observations o JOIN public_keys k ON k.id = o.key_id`
		order = "o.height, o.txid, o.position, o.kind, o.script, o.key_bytes"
	case "utxos":
		sql = "SELECT txid, vout, script, sats, height, coinbase FROM coins"
		switch {
		case q.address != "" && q.script == "":
			filters = append(filters, "script IN ("+scriptsForAddress+")")
			args = append(args, q.address, q.address)
		case q.script != "" && q.address == "":
			script, err := hex.DecodeString(q.script)
			if err != nil {
				return "", nil, fmt.Errorf("-script must contain whole bytes in hexadecimal")
			}
			filters = append(filters, "script = ?")
			args = append(args, script)
		default:
			return "", nil, fmt.Errorf("utxos requires exactly one of -address or -script")
		}
		order = "height DESC, txid, vout"
	default:
		return "", nil, fmt.Errorf("unknown query %q", command)
	}
	if q.address != "" && command == "observations" {
		filters = append(filters, "address = ?")
		args = append(args, q.address)
	}
	if q.key != "" {
		x, err := hex.DecodeString(q.key)
		if err != nil || len(x) != 32 {
			return "", nil, fmt.Errorf("-x must be a 32-byte x-coordinate in hexadecimal")
		}
		filters = append(filters, "k.key_x = ?")
		args = append(args, x)
	}
	for i, condition := range filters {
		if i == 0 {
			sql += " WHERE " + condition
		} else {
			sql += " AND " + condition
		}
	}
	limit := q.limit
	if limit == 0 {
		limit = -1
	}
	return sql + " ORDER BY " + order + " LIMIT ? OFFSET ?", append(args, limit, q.offset), nil
}

func writeQueryJSON(rows *sql.Rows, single bool, out io.Writer) error {
	columns, err := rows.Columns()
	if err != nil {
		return err
	}
	values := make([]any, len(columns))
	dest := make([]any, len(columns))
	for i := range values {
		dest[i] = &values[i]
	}
	writer := bufio.NewWriter(out)
	if !single {
		if err := writer.WriteByte('['); err != nil {
			return err
		}
	}
	first := true
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return err
		}
		row := make(map[string]any, len(columns))
		for i, name := range columns {
			value := values[i]
			switch raw := value.(type) {
			case []byte:
				if name == "txid" || name == "genesis" || name == "tip_hash" {
					slices.Reverse(raw) // database/sql owns this copy after Scan into *any.
				}
				value = hex.EncodeToString(raw)
			case int64:
				if name == "coinbase" {
					value = raw != 0
				}
			}
			row[name] = value
		}
		encoded, err := json.Marshal(row)
		if err != nil {
			return err
		}
		if !first {
			if single {
				return fmt.Errorf("database has multiple checkpoints")
			}
			if _, err := writer.WriteString(",\n"); err != nil {
				return err
			}
		}
		if _, err := writer.Write(encoded); err != nil {
			return err
		}
		first = false
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if single {
		if first {
			return fmt.Errorf("database has no checkpoint")
		}
		if err := writer.WriteByte('\n'); err != nil {
			return err
		}
	} else if _, err := writer.WriteString("]\n"); err != nil {
		return err
	}
	return writer.Flush()
}
