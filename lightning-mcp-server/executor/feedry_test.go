package executor

import (
	"os"
	"path/filepath"
	"testing"
)

// charge-lnd has its own dry-run switch: unset it follows dry_run, set it
// overrides dry_run, and --fee-policy-dry-run always wins.
func TestFeeDryRun(t *testing.T) {
	load := func(yaml string) Guardrails {
		t.Helper()
		p := filepath.Join(t.TempDir(), "g.yaml")
		if err := os.WriteFile(p, []byte(yaml), 0o600); err != nil {
			t.Fatal(err)
		}
		g, err := LoadGuardrails(p)
		if err != nil {
			t.Fatal(err)
		}
		return g
	}
	if g := load("dry_run: true\n"); !g.FeeDryRun() {
		t.Fatal("unset fee_policy_dry_run must follow dry_run: true")
	}
	if g := load("dry_run: false\n"); g.FeeDryRun() {
		t.Fatal("unset fee_policy_dry_run must follow dry_run: false")
	}
	g := load("dry_run: true\nfee_policy_dry_run: false\n")
	if !g.DryRun || g.FeeDryRun() {
		t.Fatalf("fees live while proposals stay in dry-run: dry_run=%v fee=%v", g.DryRun, g.FeeDryRun())
	}
	g.FeeForceDry = true
	if !g.FeeDryRun() {
		t.Fatal("--fee-policy-dry-run must force dry-run")
	}
	if g := load("dry_run: false\nfee_policy_dry_run: true\n"); !g.FeeDryRun() {
		t.Fatal("fee_policy_dry_run: true must keep charge-lnd in dry-run")
	}
}
