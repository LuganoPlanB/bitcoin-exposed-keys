package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const usage = `Usage: bitcoin-exposed-keys <command> [options]

Commands:
  scan             Index a Bitcoin Roots or Core node into SQLite or PostgreSQL
  status           Print the database checkpoint as a JSON object
  addresses        List exposed addresses and their confirmed balances as JSON
  keys             List unique exposed x-coordinates as JSON
  observations     List first on-chain evidence per key, script and kind as JSON
  utxos            List confirmed outpoints for an address or script as JSON
  export-to-pgsql  Bulk-export a SQLite checkpoint to PostgreSQL
  version          Print the version

Run bitcoin-exposed-keys <command> -help for command options.
`

var version = "dev"

func run(ctx context.Context, args []string, out, errOut io.Writer) error {
	if len(args) == 0 {
		_, err := io.WriteString(out, usage)
		return err
	}
	switch args[0] {
	case "help", "-help", "--help", "-h":
		_, err := io.WriteString(out, usage)
		return err
	case "version", "-version", "--version":
		if len(args) != 1 {
			return fmt.Errorf("version takes no arguments")
		}
		_, err := fmt.Fprintln(out, version)
		return err
	case "scan":
		return runScan(ctx, args[1:], errOut)
	case "status", "addresses", "keys", "observations", "utxos":
		return runQuery(ctx, args[0], args[1:], out, errOut)
	case "export-to-pgsql":
		return runPostgresExport(ctx, args[1:], errOut)
	default:
		if strings.HasPrefix(args[0], "-") {
			return runScan(ctx, args, errOut) // Preserve the original scanner invocation.
		}
		return fmt.Errorf("unknown command %q; see -help", args[0])
	}
}

func runScan(ctx context.Context, args []string, errOut io.Writer) error {
	var options scanOptions
	var rawURL, cookie, transport string
	flags := flag.NewFlagSet("bitcoin-exposed-keys scan", flag.ContinueOnError)
	flags.SetOutput(errOut)
	flags.StringVar(&options.path, "db", "exposed-keys.sqlite", "SQLite path or PostgreSQL URL, created or resumed")
	flags.StringVar(&options.schema, "schema", "", "PostgreSQL schema (default "+defaultPostgresScanSchema+")")
	flags.StringVar(&options.network, "chain", "", "require this chain name (e.g. main, signet, regtest)")
	flags.IntVar(&options.end, "end-height", -1, "inclusive stop height (-1 uses the node height at startup)")
	flags.IntVar(&options.window, "batch", 8, "blocks per atomic commit and hash batch (1–64)")
	flags.IntVar(&options.workers, "workers", 4, "concurrent block requests (1–32)")
	flags.IntVar(&options.undoDepth, "undo-depth", 288, "recent blocks to retain for automatic reorg recovery")
	flags.IntVar(&options.cacheMiB, "cache-mib", 256, "SQLite page cache limit in MiB")
	flags.StringVar(&rawURL, "rpc", "http://127.0.0.1:8332", "Bitcoin Roots or Core RPC URL")
	flags.StringVar(&cookie, "cookie", "", "RPC cookie path (defaults to ~/.bitcoin/.cookie)")
	flags.StringVar(&transport, "transport", "rpc", "block transport: rpc or rest (local -rest=1)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || options.path == "" || options.end < -1 ||
		options.window < 1 || options.window > 64 || options.workers < 1 || options.workers > 32 ||
		options.undoDepth < 0 || options.cacheMiB < 1 || options.cacheMiB > 16384 {
		return fmt.Errorf("invalid arguments; see -help")
	}
	endpoint, err := checkedURL(rawURL)
	if err != nil {
		return err
	}
	u, _ := url.Parse(endpoint)
	ip := net.ParseIP(u.Hostname())
	loopback := u.Hostname() == "localhost" || (ip != nil && ip.IsLoopback())
	if u.Scheme == "http" && !loopback {
		return fmt.Errorf("use HTTPS or a loopback tunnel for RPC credentials")
	}
	if transport != "rpc" && transport != "rest" {
		return fmt.Errorf("unknown transport %q", transport)
	}
	if transport == "rest" && !loopback {
		return fmt.Errorf("binary REST transport requires a loopback endpoint")
	}

	user, pass := os.Getenv("BITCOIN_RPC_USER"), os.Getenv("BITCOIN_RPC_PASSWORD")
	if (user == "") != (pass == "") || (cookie != "" && user != "") {
		return fmt.Errorf("use both RPC credential environment variables or a cookie")
	}
	if user == "" && cookie == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return err
		}
		cookie = filepath.Join(home, ".bitcoin", ".cookie")
	}
	if cookie != "" {
		data, err := os.ReadFile(cookie)
		if err != nil {
			return fmt.Errorf("read RPC cookie: %w", err)
		}
		var ok bool
		user, pass, ok = strings.Cut(strings.TrimRight(string(data), "\r\n"), ":")
		if !ok || user == "" || pass == "" {
			return fmt.Errorf("invalid RPC cookie in %s", cookie)
		}
	}

	clientTransport := http.DefaultTransport.(*http.Transport).Clone()
	clientTransport.MaxIdleConnsPerHost = options.workers + 2
	clientTransport.Proxy = nil
	client := &rpcClient{
		url: endpoint, user: user, password: pass, rest: transport == "rest",
		http: &http.Client{Transport: clientTransport, Timeout: 2 * time.Minute,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
	}
	defer client.http.CloseIdleConnections()
	return scan(ctx, client, options)
}

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err := run(ctx, os.Args[1:], os.Stdout, os.Stderr); err != nil && err != flag.ErrHelp {
		log.Print(err)
		os.Exit(1)
	}
}
