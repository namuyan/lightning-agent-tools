package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"
	// The fee policy schedule runs at local times (TZ) also in images
	// without zoneinfo files.
	_ "time/tzdata"

	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/executor"
	"github.com/lightninglabs/lightning-agent-kit/lightning-mcp-server/ops"
)

// firstNonEmpty returns the first non-empty string.
func firstNonEmpty(v ...string) string {
	for _, s := range v {
		if s != "" {
			return s
		}
	}
	return ""
}

// runFeePolicy implements `execute fee-policy run | schedule | show | render | propose <file>`.
func runFeePolicy(e *executor.Executor, f *execFlags, args []string, out *json.Encoder) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: execute fee-policy run | schedule | show | render | propose <policy.json>")
	}
	runner := func() (*executor.FeePolicyRunner, error) {
		n, ok := e.Node.(*executor.LndNode)
		if !ok || n == nil {
			return nil, fmt.Errorf("fee-policy run needs lnd")
		}
		return &executor.FeePolicyRunner{E: e, Node: n, MaintenanceFile: f.maintenance,
			Charge: executor.ChargeLndCmd{Bin: f.chargeLnd,
				GRPC:     firstNonEmpty(f.lnd.host, os.Getenv("LND_GRPC_HOST"), "localhost:10009"),
				TLSCert:  firstNonEmpty(f.lnd.cert, os.Getenv("LND_TLS_CERT")),
				Macaroon: firstNonEmpty(f.lnd.mac, os.Getenv("LND_MACAROON"))}}, nil
	}
	switch args[0] {
	case "run":
		r, err := runner()
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
		defer cancel()
		run, err := r.Run(ctx)
		if err != nil {
			return err
		}
		return out.Encode(run)

	case "schedule":
		times, err := executor.NextRunTimes(f.feeAt)
		if err != nil {
			return err
		}
		r, err := runner()
		if err != nil {
			return err
		}
		ctx, stop := signalContext()
		defer stop()
		logf := stderrLogger("fee-policy: ")
		for {
			next := executor.NextRun(time.Now(), times)
			logf("next run at %s", next.Format("2006-01-02 15:04 MST"))
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(time.Until(next)):
			}
			rctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
			run, err := r.Run(rctx)
			cancel()
			if err != nil {
				logf("run failed: %v", err)
				continue
			}
			b, _ := json.Marshal(run)
			logf("run: %s", b)
		}

	case "show":
		rec, ok, err := ops.LoadFeePolicy(e.FeePolicyFile)
		if err != nil {
			return err
		}
		res := map[string]any{"active": ok}
		if ok {
			res["policy"] = rec
			res["table_ja"] = rec.Policy.TableJA()
			if chs, err := e.Store.FeeChannels(); err == nil {
				res["simulation"] = rec.Policy.Simulate(chs)
			}
		}
		var last ops.FeePolicyRun
		if e.Flags != nil && ops.ReadJSON(ops.FeePolicyLastRunPath(e.Flags.StateDir), &last) == nil {
			res["last_run"] = last
		}
		return out.Encode(res)

	case "render":
		rec, ok, err := ops.LoadFeePolicy(e.FeePolicyFile)
		if err != nil {
			return err
		}
		if !ok {
			return fmt.Errorf("no approved fee policy")
		}
		fmt.Print(rec.Policy.RenderChargeConfig(nil))
		return nil

	case "propose":
		if len(args) != 2 {
			return fmt.Errorf("usage: execute fee-policy propose <policy.json>")
		}
		raw, err := os.ReadFile(args[1])
		if err != nil {
			return err
		}
		rec, ok, err := ops.LoadFeePolicy(e.FeePolicyFile)
		if err != nil {
			return err
		}
		now := time.Now()
		prefix := now.UTC().Format("20060102") + "-"
		id := fmt.Sprintf("%s%s-%04d", prefix, ops.ProposalIDPrefix(ops.ActionFeePolicyUpdate),
			e.Queue.CountProposalsWithPrefix(prefix)+1)
		p, err := executor.NewHumanFeePolicyProposal(raw, id, executor.FeePolicySHAOrNone(rec, ok), now)
		if err != nil {
			return err
		}
		pol, _ := ops.ParseFeePolicy(p.Action["policy"])
		if err := pol.Validate(e.G.Limits, nil); err != nil {
			return fmt.Errorf("policy does not pass the guardrails: %v", err)
		}
		if _, err := e.Queue.SubmitProposal(p); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "queued %s: the next `execute run` sends it to Telegram for approval\n", id)
		return out.Encode(map[string]any{"id": id, "table_ja": pol.TableJA()})
	}
	return fmt.Errorf("unknown fee-policy command %q", args[0])
}
