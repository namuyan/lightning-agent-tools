// Operations modes added by the lnops fork (docs/lnops.md):
//
//	lightning-mcp-server serve   [flags]   MCP server for the ops agent (read-only)
//	lightning-mcp-server collect [flags]   collector daemon / one-shot jobs
//	lightning-mcp-server execute <cmd>     executor (run | list | approve | reject)
//
// Running the binary with no subcommand keeps the upstream behaviour
// (LNC-only MCP server).
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/collector"
	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/executor"
	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/internal/config"
	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/internal/logging"
	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/internal/services"
	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/nodegrpc"
	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/ops"
	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/ops/mcptools"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lnrpc/walletrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	// Pure-Go SQLite driver for ops.db (registers driver "sqlite").
	_ "modernc.org/sqlite"
)

// runSubcommand dispatches the ops subcommands. It returns false when the
// first argument is not one of them, so main falls back to upstream mode.
func runSubcommand() (bool, int) {
	if len(os.Args) < 2 {
		return false, 0
	}
	switch os.Args[1] {
	case "serve":
		return true, exitCode(runServe(os.Args[2:]))
	case "collect":
		return true, exitCode(runCollect(os.Args[2:]))
	case "execute":
		return true, exitCode(runExecute(os.Args[2:]))
	}
	return false, 0
}

func exitCode(err error) int {
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		return 1
	}
	return 0
}

type lndFlags struct{ host, cert, mac string }

func (l *lndFlags) register(fs *flag.FlagSet) {
	fs.StringVar(&l.host, "lnd-host", "", "lnd gRPC host:port (env LND_GRPC_HOST, default localhost:10009)")
	fs.StringVar(&l.cert, "lnd-tlscert", "", "lnd tls.cert path (env LND_TLS_CERT)")
	fs.StringVar(&l.mac, "lnd-macaroon", "", "macaroon path (env LND_MACAROON); never admin.macaroon")
}

func (l *lndFlags) cfg() nodegrpc.Config {
	return nodegrpc.Config{Host: l.host, TLSCertPath: l.cert, MacaroonPath: l.mac}
}

func stderrLogger(prefix string) func(string, ...any) {
	lg := log.New(os.Stderr, prefix, log.LstdFlags)
	return func(format string, a ...any) { lg.Printf(format, a...) }
}

func signalContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

// ---------------------------------------------------------------- serve

func runServe(argv []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	live := fs.String("live", "lnc", "live node tools: lnc (upstream lnc_* tools), grpc (node_* via readonly macaroon) or none")
	enableOps := fs.Bool("ops", false, "register the ops_* tools")
	dbPath := fs.String("ops-db", "/opt/lnops/data/ops.db", "ops.db path (opened read-only)")
	kbDir := fs.String("kb-dir", "/opt/lnops/agent/kb", "knowledge base directory")
	queueDir := fs.String("queue-dir", "/opt/lnops/agent/proposals", "proposal queue directory")
	stateDir := fs.String("state-dir", "", "runs/flags/alerts directory (default: <queue-dir>/../state)")
	haltFile := fs.String("halt-file", "/opt/lnops/control/HALT", "HALT file path")
	guardrails := fs.String("guardrails", "/opt/lnops/config/guardrails.yaml", "guardrails.yaml (read for limits)")
	profile := fs.String("profile", "", "restrict tools to one job: daily, weekly or alert")
	var lf lndFlags
	lf.register(fs)
	if err := fs.Parse(argv); err != nil {
		return err
	}

	cfg := config.LoadConfig()
	if err := logging.InitLogger(cfg.Development); err != nil {
		return err
	}
	defer logging.Sync()
	logging.InitContextLogger()
	logf := stderrLogger("serve: ")

	server := mcp.NewServer(&mcp.Implementation{Name: cfg.ServerName + "-ops", Version: cfg.ServerVersion}, nil)
	var registered []string

	switch *live {
	case "lnc":
		m := services.NewManager(logging.Logger)
		m.InitializeServices()
		if err := m.RegisterTools(server); err != nil {
			return err
		}
		defer m.Shutdown()
		registered = append(registered, "lnc_*")
	case "grpc":
		conn, err := nodegrpc.Dial(lf.cfg())
		if err != nil {
			return err
		}
		defer conn.Close()
		t := &nodegrpc.Tools{LN: lnrpc.NewLightningClient(conn)}
		registered = append(registered, t.Register(server)...)
	case "none":
	default:
		return fmt.Errorf("--live must be lnc, grpc or none")
	}

	if *enableOps {
		store, err := ops.Open(*dbPath, true)
		if err != nil {
			return err
		}
		defer store.Close()
		g, err := executor.LoadGuardrails(*guardrails)
		if err != nil {
			return err
		}
		sd := *stateDir
		if sd == "" {
			sd = filepath.Join(filepath.Dir(*queueDir), "state")
		}
		svc, err := mcptools.New(mcptools.Config{
			Store: store, Queue: &ops.Queue{ProposalDir: *queueDir, StateDir: sd},
			KB: ops.NewKB(*kbDir), Limits: g.Limits, HaltFile: *haltFile, Profile: *profile,
		})
		if err != nil {
			return err
		}
		registered = append(registered, svc.Register(server)...)
	}
	if len(registered) == 0 {
		return fmt.Errorf("no tools registered: use --ops and/or --live")
	}
	logf("tools: %s", strings.Join(registered, ", "))

	ctx, cancel := signalContext()
	defer cancel()
	err := server.Run(ctx, &mcp.StdioTransport{})
	if err == context.Canceled {
		return nil
	}
	return err
}

// -------------------------------------------------------------- collect

func runCollect(argv []string) error {
	fs := flag.NewFlagSet("collect", flag.ContinueOnError)
	dbPath := fs.String("ops-db", "/opt/lnops/data/ops.db", "ops.db path (read-write)")
	stateDir := fs.String("state-dir", "/opt/lnops/agent/state", "alerts directory root")
	guardrails := fs.String("guardrails", "/opt/lnops/config/guardrails.yaml", "guardrails.yaml (limits and health thresholds)")
	once := fs.String("once", "", "run one job and exit: "+strings.Join(collector.Jobs, ", ")+" or all")
	force := fs.Bool("force", false, "with --once derive: recompute even if done today")
	deriveHour := fs.Int("derive-hour", 2, "local hour after which the daily derivation runs")
	maint := fs.String("maintenance-file", "/opt/lnops/control/MAINTENANCE", "planned downtime marker")
	alertCmd := fs.String("alert-cmd", "", "command run with the alert file path appended (no shell)")
	initDB := fs.Bool("init-db", false, "create/migrate ops.db and exit")
	var lf lndFlags
	lf.register(fs)
	if err := fs.Parse(argv); err != nil {
		return err
	}
	logf := stderrLogger("collect: ")

	if err := os.MkdirAll(filepath.Dir(*dbPath), 0o750); err != nil {
		return err
	}
	store, err := ops.Open(*dbPath, false)
	if err != nil {
		return err
	}
	defer store.Close()
	if err := store.Migrate(); err != nil {
		return err
	}
	if *initDB {
		logf("ops.db ready at %s (schema v%d)", *dbPath, ops.SchemaVersion)
		return nil
	}
	g, err := executor.LoadGuardrails(*guardrails)
	if err != nil {
		return err
	}

	conn, err := nodegrpc.Dial(lf.cfg())
	if err != nil {
		return err
	}
	defer conn.Close()
	c := &collector.Collector{
		LN: lnrpc.NewLightningClient(conn), Wallet: walletrpc.NewWalletKitClient(conn),
		Store: store, Queue: &ops.Queue{StateDir: *stateDir},
		Limits: g.Limits, Health: g.Health, DeriveHour: *deriveHour,
		MaintenanceFile: *maint, AlertCmd: *alertCmd, Logf: logf,
	}

	ctx, cancel := signalContext()
	defer cancel()
	if *once != "" {
		jobs := []string{*once}
		if *once == "all" {
			jobs = collector.Jobs
		}
		for _, j := range jobs {
			if err := c.RunJob(ctx, j, *force || *once == "all"); err != nil {
				return fmt.Errorf("%s: %w", j, err)
			}
			logf("job %s ok", j)
		}
		return nil
	}
	logf("collector running (db=%s)", *dbPath)
	return c.Run(ctx)
}

// -------------------------------------------------------------- execute

func runExecute(argv []string) error {
	fs := flag.NewFlagSet("execute", flag.ContinueOnError)
	dbPath := fs.String("ops-db", "/opt/lnops/data/ops.db", "ops.db path (ledger is written)")
	queueDir := fs.String("queue-dir", "/opt/lnops/agent/proposals", "proposal queue directory")
	approvals := fs.String("approvals-dir", "/opt/lnops/approvals", "approvals directory")
	haltFile := fs.String("halt-file", "/opt/lnops/control/HALT", "HALT file path")
	guardrails := fs.String("guardrails", "/opt/lnops/config/guardrails.yaml", "guardrails.yaml")
	forceDry := fs.Bool("dry-run", false, "force dry-run regardless of guardrails.yaml")
	var lf lndFlags
	lf.register(fs)
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: execute [flags] run | list | approve <id> | reject <id> <reason...>")
		fs.PrintDefaults()
	}
	if err := fs.Parse(argv); err != nil {
		return err
	}
	rest := fs.Args()
	if len(rest) == 0 {
		fs.Usage()
		return fmt.Errorf("missing command")
	}

	g, err := executor.LoadGuardrails(*guardrails)
	if err != nil {
		return err
	}
	if *forceDry {
		g.DryRun = true
	}
	store, err := ops.Open(*dbPath, false)
	if err != nil {
		return err
	}
	defer store.Close()

	e := &executor.Executor{
		G: g, Store: store, Queue: &ops.Queue{ProposalDir: *queueDir},
		ApprovalsDir: *approvals, HaltFile: *haltFile, Logf: stderrLogger("execute: "),
	}
	needNode := rest[0] == "run" || rest[0] == "approve"
	if needNode {
		conn, err := nodegrpc.Dial(lf.cfg())
		if err != nil {
			return err
		}
		defer conn.Close()
		e.Node = &executor.LndNode{LN: lnrpc.NewLightningClient(conn)}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	out := json.NewEncoder(os.Stdout)
	out.SetIndent("", "  ")
	switch rest[0] {
	case "run":
		rep, err := e.RunOnce(ctx)
		if err != nil {
			return err
		}
		return out.Encode(rep)
	case "list":
		ps, err := e.ListPending()
		if err != nil {
			return err
		}
		return out.Encode(ps)
	case "approve":
		if len(rest) != 2 {
			return fmt.Errorf("usage: execute approve <id>")
		}
		res, err := e.Approve(ctx, rest[1])
		if err != nil {
			return err
		}
		return out.Encode(map[string]string{"id": rest[1], "result": res})
	case "reject":
		if len(rest) < 3 {
			return fmt.Errorf("usage: execute reject <id> <reason...>")
		}
		return e.Reject(rest[1], strings.Join(rest[2:], " "))
	}
	return fmt.Errorf("unknown command %q", rest[0])
}
