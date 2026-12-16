package executor

import (
	"context"
	"fmt"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// CmdRebalancer runs an external rebalancer (rebalance-lnd, bos, ...) with
// argument placeholders: {from} {to} {amount} {max_ppm} {max_fee_sat}.
// No shell is involved; each element of Args is one argument.
//
// rebalance-lnd example (guardrails.yaml):
//
//	rebalance_cmd: ["/opt/rebalance-lnd/rebalance.py", "--grpc", "localhost:10009",
//	  "--lnddir", "/opt/lnops/executor/rebalance-lnd", "-f", "{from}", "-t", "{to}",
//	  "-a", "{amount}", "--fee-ppm-limit", "{max_ppm}"]
type CmdRebalancer struct {
	Args    []string
	Timeout time.Duration
}

// Rebalance implements Rebalancer. Exit code 0 means success.
func (r *CmdRebalancer) Rebalance(ctx context.Context, from, to string, amt, maxPPM int64) (string, error) {
	if len(r.Args) == 0 {
		return "", fmt.Errorf("rebalance_cmd is empty")
	}
	repl := strings.NewReplacer(
		"{from}", from, "{to}", to,
		"{amount}", strconv.FormatInt(amt, 10),
		"{max_ppm}", strconv.FormatInt(maxPPM, 10),
		"{max_fee_sat}", strconv.FormatInt(amt*maxPPM/1_000_000, 10),
	)
	args := make([]string, len(r.Args))
	for i, a := range r.Args {
		args[i] = repl.Replace(a)
	}
	to_ := r.Timeout
	if to_ == 0 {
		to_ = 15 * time.Minute
	}
	cctx, cancel := context.WithTimeout(ctx, to_)
	defer cancel()
	out, err := exec.CommandContext(cctx, args[0], args[1:]...).CombinedOutput()
	return string(out), err
}
