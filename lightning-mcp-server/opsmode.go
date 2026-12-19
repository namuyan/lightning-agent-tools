// Operations modes added by the lnops fork (docs/lnops.md):
//
//	lightning-mcp-server serve   [flags]   MCP server for the ops agent (read-only)
//	lightning-mcp-server collect [flags]   collector daemon / one-shot jobs
//	lightning-mcp-server execute <cmd>     executor (run | list | approve | reject | quotes | ab-assign | ab-sync)
//	lightning-mcp-server notify  <cmd>     notifications (watch | test)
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
	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/lndgclient"
	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/loopclient"
	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/nodegrpc"
	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/notify"
	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/ops"
	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/ops/mcptools"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lnrpc/routerrpc"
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
	case "notify":
		return true, exitCode(runNotify(os.Args[2:]))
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
		Router: routerrpc.NewRouterClient(conn),
		Store:  store, Queue: &ops.Queue{StateDir: *stateDir},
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

type execFlags struct {
	dbPath, queueDir, approvals, haltFile, guardrails, stateDir string
	loopURL, loopCert, loopMac                                  string
	forceDry                                                    bool
	lnd                                                         lndFlags
}

func (f *execFlags) register(fs *flag.FlagSet) {
	fs.StringVar(&f.dbPath, "ops-db", "/opt/lnops/data/ops.db", "ops.db path (ledger is written)")
	fs.StringVar(&f.queueDir, "queue-dir", "/opt/lnops/agent/proposals", "proposal queue directory")
	fs.StringVar(&f.approvals, "approvals-dir", "/opt/lnops/approvals", "approvals directory")
	fs.StringVar(&f.haltFile, "halt-file", "/opt/lnops/control/HALT", "HALT file path")
	fs.StringVar(&f.guardrails, "guardrails", "/opt/lnops/config/guardrails.yaml", "guardrails.yaml")
	fs.StringVar(&f.stateDir, "state-dir", "/opt/lnops/agent/state", "state directory (notifications go to <state>/flags)")
	fs.StringVar(&f.loopURL, "loop-url", "https://localhost:8081", "loopd REST URL")
	fs.StringVar(&f.loopCert, "loop-tlscert", "", "loopd tls.cert (enables Loop)")
	fs.StringVar(&f.loopMac, "loop-macaroon", "", "loopd loop.macaroon (enables Loop)")
	fs.BoolVar(&f.forceDry, "dry-run", false, "force dry-run regardless of guardrails.yaml")
	f.lnd.register(fs)
}

// build creates the executor; withNode dials lnd.
func (f *execFlags) build(withNode bool) (*executor.Executor, func(), error) {
	g, err := executor.LoadGuardrails(f.guardrails)
	if err != nil {
		return nil, nil, err
	}
	if f.forceDry {
		g.DryRun = true
	}
	store, err := ops.Open(f.dbPath, false)
	if err != nil {
		return nil, nil, err
	}
	closers := []func(){func() { store.Close() }}
	cleanup := func() {
		for i := len(closers) - 1; i >= 0; i-- {
			closers[i]()
		}
	}
	e := &executor.Executor{
		G: g, Store: store, Queue: &ops.Queue{ProposalDir: f.queueDir},
		Flags:        &ops.Queue{StateDir: f.stateDir},
		ApprovalsDir: f.approvals, HaltFile: f.haltFile, Logf: stderrLogger("execute: "),
	}
	if len(g.RebalanceCmd) > 0 {
		e.Rebalancer = &executor.CmdRebalancer{Args: g.RebalanceCmd}
	}
	if f.loopCert != "" && f.loopMac != "" {
		lc, err := loopclient.New(f.loopURL, f.loopCert, f.loopMac)
		if err != nil {
			cleanup()
			return nil, nil, err
		}
		e.Loop = &executor.Loop{C: lc, L: g.Limits}
	}
	if withNode {
		conn, err := nodegrpc.Dial(f.lnd.cfg())
		if err != nil {
			cleanup()
			return nil, nil, err
		}
		closers = append(closers, func() { conn.Close() })
		n := &executor.LndNode{LN: lnrpc.NewLightningClient(conn)}
		e.Node, e.Channels = n, n
	}
	return e, cleanup, nil
}

func (f *execFlags) loopClient() (*loopclient.Client, error) {
	if f.loopCert == "" || f.loopMac == "" {
		return nil, fmt.Errorf("--loop-tlscert and --loop-macaroon are required " +
			"(in Docker, the lnops wrapper adds them only when LOOP_TLS_CERT and LOOP_MACAROON are readable; see its warning above)")
	}
	return loopclient.New(f.loopURL, f.loopCert, f.loopMac)
}

func runExecute(argv []string) error {
	fs := flag.NewFlagSet("execute", flag.ContinueOnError)
	var f execFlags
	f.register(fs)
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: execute [flags] run | list | approve <id> | reject <id> <reason...> | quotes | ab-assign | ab-sync")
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
	needNode := rest[0] == "run" || rest[0] == "approve"
	e, cleanup, err := f.build(needNode)
	if err != nil {
		return err
	}
	defer cleanup()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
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
	case "quotes":
		lc, err := f.loopClient()
		if err != nil {
			return err
		}
		rep, err := executor.CollectLoopData(ctx, lc, e.Store, e.G.Limits, time.Now())
		// Print what was stored even when a later step (list swaps) failed.
		if rep.TS != 0 {
			for _, q := range rep.Quotes {
				if q.Error != "" {
					fmt.Fprintf(os.Stderr, "quotes: %s %d sat: not stored: %s\n", q.Direction, q.AmountSat, q.Error)
				}
			}
			fmt.Fprintf(os.Stderr, "quotes: stored %d, failed %d, skipped %d, swaps synced %d\n",
				rep.Stored, rep.Failed, len(rep.Skipped), rep.SwapsSynced)
			if encErr := out.Encode(rep); encErr != nil && err == nil {
				err = encErr
			}
		}
		if err == nil && rep.Stored == 0 && rep.Failed > 0 {
			err = fmt.Errorf("no Loop quote could be stored (%d failed)", rep.Failed)
		}
		return err
	case "ab-assign":
		as, err := executor.AssignAB(e.Store, time.Now())
		if err != nil {
			return err
		}
		return out.Encode(as)
	case "ab-sync":
		c, err := lndgclient.FromEnv()
		if err != nil {
			return err
		}
		n, err := executor.SyncAB(ctx, e.Store, c, time.Now())
		if err != nil {
			return err
		}
		return out.Encode(map[string]int{"channels_synced": n})
	}
	return fmt.Errorf("unknown command %q", rest[0])
}

// --------------------------------------------------------------- notify

// commander adapts the executor to notify.Commander. Approvals need lnd, so
// the connection is opened per command.
type commander struct{ f *execFlags }

func (c commander) List() (string, error) {
	e, cleanup, err := c.f.build(false)
	if err != nil {
		return "", err
	}
	defer cleanup()
	ps, err := e.ListPending()
	if err != nil {
		return "", err
	}
	if len(ps) == 0 {
		return "no pending approvals", nil
	}
	var b strings.Builder
	for _, p := range ps {
		act, _ := json.Marshal(p.Action)
		fmt.Fprintf(&b, "%s %s %s\n  %s\n", p.ID, p.Type, act, p.Rationale)
	}
	return b.String(), nil
}

func (c commander) Approve(ctx context.Context, id string) (string, error) {
	e, cleanup, err := c.f.build(true)
	if err != nil {
		return "", err
	}
	defer cleanup()
	return e.Approve(ctx, id)
}

func (c commander) Reject(id, reason string) error {
	e, cleanup, err := c.f.build(false)
	if err != nil {
		return err
	}
	defer cleanup()
	return e.Reject(id, reason)
}

func (c commander) Halt(reason string) error {
	e, cleanup, err := c.f.build(false)
	if err != nil {
		return err
	}
	defer cleanup()
	return e.Halt(reason)
}

func (c commander) Status() string {
	e, cleanup, err := c.f.build(false)
	if err != nil {
		return "error: " + err.Error()
	}
	defer cleanup()
	b, _ := e.Store.Budget(e.G.Limits.FixedMarginSat)
	ps, _ := e.ListPending()
	return fmt.Sprintf("halt=%v dry_run=%v pending_approvals=%d\nbudget: %d/%d sat used (30d), net 90d %d sat",
		e.Halted(), e.G.DryRun, len(ps), b.Spent30dSat, b.MonthBudgetSat, b.Net90dSat)
}

func runNotify(argv []string) error {
	fs := flag.NewFlagSet("notify", flag.ContinueOnError)
	cfgPath := fs.String("config", "/opt/lnops/executor/notify.yaml", "notify.yaml (secrets; 0400)")
	sent := fs.String("sent-file", "/opt/lnops/executor/notify-sent.json", "delivery bookkeeping")
	var f execFlags
	f.register(fs)
	if err := fs.Parse(argv); err != nil {
		return err
	}
	rest := fs.Args()
	if len(rest) == 0 {
		return fmt.Errorf("usage: notify [flags] watch | test")
	}
	cfg, err := notify.Load(*cfgPath)
	if err != nil {
		return err
	}
	n := notify.New(cfg)
	switch rest[0] {
	case "test":
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		return n.Send(ctx, notify.Message{Severity: "critical", Subject: "test", Body: "lnops notification test"})
	case "watch":
		ctx, cancel := signalContext()
		defer cancel()
		w := &notify.Watcher{N: n, StateDir: f.stateDir, SentFile: *sent,
			Cmd: commander{f: &f}, Logf: stderrLogger("notify: ")}
		return w.Run(ctx)
	}
	return fmt.Errorf("unknown command %q", rest[0])
}
