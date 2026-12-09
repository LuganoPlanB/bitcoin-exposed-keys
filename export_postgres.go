package main

import (
	"context"
	"database/sql"
	_ "embed"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/btcsuite/btcd/chaincfg"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

//go:embed postgres_schema.sql
var postgresSchema string

//go:embed postgres_lookup_indexes.sql
var postgresLookupIndexes string

//go:embed postgres_indexes.sql
var postgresIndexes string

type postgresExport struct {
	path, dsn, schema string
	exposedOnly       bool
}

func runPostgresExport(ctx context.Context, args []string, progress io.Writer) error {
	var options postgresExport
	flags := flag.NewFlagSet("bitcoin-exposed-keys export-to-pgsql", flag.ContinueOnError)
	flags.SetOutput(progress)
	flags.StringVar(&options.path, "db", "exposed-keys.sqlite", "existing SQLite database")
	flags.StringVar(&options.dsn, "dsn", "", "PostgreSQL connection string (default DATABASE_URL or libpq environment)")
	flags.StringVar(&options.schema, "schema", "bitcoin_exposed_keys", "name of a new PostgreSQL schema")
	flags.BoolVar(&options.exposedOnly, "exposed-only", false, "copy UTXOs only for scripts in the exposure index")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || options.path == "" {
		return fmt.Errorf("invalid export arguments; see export-to-pgsql -help")
	}
	if options.dsn == "" {
		options.dsn = os.Getenv("DATABASE_URL")
	}
	return options.run(ctx, progress)
}

func validPostgresSchema(name string) bool {
	return strings.TrimSpace(name) != "" && len(name) <= 63 && !strings.ContainsRune(name, 0) && utf8.ValidString(name)
}

func (e postgresExport) run(ctx context.Context, progress io.Writer) error {
	if !validPostgresSchema(e.schema) {
		return fmt.Errorf("schema name must be nonempty UTF-8 of at most 63 bytes without NUL")
	}
	db, err := openQueryDB(ctx, e.path)
	if err != nil {
		return err
	}
	defer db.Close()
	source, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer source.Rollback()
	var network string
	var height int
	if err := source.QueryRowContext(ctx, "SELECT network, tip_height FROM scan_status").Scan(&network, &height); err != nil {
		return fmt.Errorf("read SQLite checkpoint: %w", err)
	}
	net, err := addressNetwork(network)
	if err != nil {
		return err
	}

	config, err := pgx.ParseConfig(e.dsn)
	if err != nil {
		return fmt.Errorf("invalid PostgreSQL connection configuration; check -dsn, DATABASE_URL or PG* settings")
	}
	conn, err := pgx.ConnectConfig(ctx, config)
	if err != nil {
		return fmt.Errorf("connect to PostgreSQL: %w", err)
	}
	defer conn.Close(ctx)
	target, err := conn.Begin(ctx)
	if err != nil {
		return err
	}
	defer target.Rollback(ctx)

	schemaName := pgx.Identifier{e.schema}.Sanitize()
	if _, err := target.Exec(ctx, "CREATE SCHEMA "+schemaName); err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "42P06" {
			return fmt.Errorf("PostgreSQL schema %q already exists; choose a fresh -schema", e.schema)
		}
		return fmt.Errorf("create PostgreSQL schema %q: %w", e.schema, err)
	}
	if _, err := target.Exec(ctx, "SET LOCAL search_path TO "+schemaName+", pg_catalog, pg_temp"); err != nil {
		return err
	}
	if _, err := target.Exec(ctx, postgresSchema); err != nil {
		return fmt.Errorf("create PostgreSQL tables: %w", err)
	}
	if err := e.copyTables(ctx, source, target, net, progress); err != nil {
		return err
	}
	// Release the SQLite snapshot before PostgreSQL builds its derived table and indexes.
	if err := source.Commit(); err != nil {
		return fmt.Errorf("close SQLite snapshot: %w", err)
	}
	fmt.Fprintln(progress, "Building PostgreSQL balances and indexes")
	if _, err := target.Exec(ctx, postgresIndexes+postgresLookupIndexes); err != nil {
		return fmt.Errorf("build PostgreSQL balances and indexes: %w", err)
	}
	if err := target.Commit(ctx); err != nil {
		return fmt.Errorf("commit PostgreSQL snapshot: %w", err)
	}
	fmt.Fprintf(progress, "Exported %s height %d to PostgreSQL schema %q\n", network, height, e.schema)
	return nil
}

func (e postgresExport) copyTables(ctx context.Context, source *sql.Tx, target pgx.Tx, net *chaincfg.Params, progress io.Writer) error {
	const coinColumns = `SELECT c.txid, c.vout, c.script, c.sats, c.height, c.coinbase, NULL AS address`
	coinQuery := coinColumns + " FROM coins c"
	if e.exposedOnly {
		coinQuery = coinColumns + `
			FROM (SELECT DISTINCT script FROM exposed_scripts) e
			CROSS JOIN coins c ON c.script = e.script`
	}
	tables := []struct {
		name, query string
		args        []any
	}{
		{"scan_status", `SELECT network, genesis, undo_floor, tip_height, tip_hash, tip_time, ? AS exposed_only FROM scan_status`, []any{e.exposedOnly}},
		{"blocks", "SELECT height, hash, time FROM blocks", nil},
		{"public_keys", "SELECT id, key_x, first_height FROM public_keys", nil},
		{"key_observations", "SELECT script, key_bytes, kind, key_id, address, height, txid, position FROM key_observations", nil},
		{"key_aliases", "SELECT script, key_id, address, height FROM key_aliases", nil},
		{"coins", coinQuery, nil},
	}
	for _, spec := range tables {
		rows, err := source.QueryContext(ctx, spec.query, spec.args...)
		if err != nil {
			return fmt.Errorf("read SQLite %s: %w", spec.name, err)
		}
		fmt.Fprintf(progress, "Copying %s\n", spec.name)
		count, err := copyPostgresRows(ctx, target, pgx.Identifier{e.schema, spec.name}, rows, net)
		rows.Close()
		if err != nil {
			return fmt.Errorf("copy %s into PostgreSQL: %w", spec.name, err)
		}
		fmt.Fprintf(progress, "Copied %d %s rows\n", count, spec.name)
	}
	return nil
}

func copyPostgresRows(ctx context.Context, target pgx.Tx, table pgx.Identifier, rows *sql.Rows, net *chaincfg.Params) (int64, error) {
	columns, err := rows.Columns()
	if err != nil {
		return 0, err
	}
	values := make([]any, len(columns))
	dest := make([]any, len(columns))
	var hashes []int
	for i, column := range columns {
		dest[i] = &values[i]
		switch column {
		case "txid", "hash", "genesis", "tip_hash":
			hashes = append(hashes, i)
		}
	}
	scriptCol := slices.Index(columns, "script")
	coinbaseCol := slices.Index(columns, "coinbase")
	addressCol := slices.Index(columns, "address")
	scopedCol := slices.Index(columns, "exposed_only")

	return target.CopyFrom(ctx, table, columns, pgx.CopyFromFunc(func() ([]any, error) {
		if !rows.Next() {
			return nil, rows.Err()
		}
		if err := rows.Scan(dest...); err != nil {
			return nil, err
		}
		for _, i := range hashes {
			if hash, ok := values[i].([]byte); ok {
				slices.Reverse(hash)
			}
		}
		if scriptCol >= 0 {
			script, _ := values[scriptCol].([]byte)
			values[scriptCol] = nonNullScript(script)
			if coinbaseCol >= 0 {
				values[coinbaseCol] = values[coinbaseCol] == int64(1)
				if address := scriptAddress(script, net); address != "" {
					values[addressCol] = address
				}
			}
		}
		if scopedCol >= 0 {
			values[scopedCol] = values[scopedCol] == int64(1)
		}
		return values, nil
	}))
}
