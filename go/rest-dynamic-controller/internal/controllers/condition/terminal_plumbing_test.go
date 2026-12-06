//go:build unit || integration

package condition

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/krateo-platformops/plumbing/conditions"
)

// knownTerminalDivergence lists the Ready rows whose `ours` value in docs/ready-reasons.md deliberately
// differs from plumbing's conditions.TerminalReadyReasons(), and why. Every entry MUST still disagree
// (a stale exception fails), and every other row MUST agree.
var knownTerminalDivergence = map[string]string{
	"Ready/CreateOutcomeUnanswerable":    "written by unstructured-runtime, not this repo; not ours to flip (issue 1144)",
	"Ready/CreateOutcomeUnresolved":      "written by unstructured-runtime, not this repo; not ours to flip (issue 1144)",
	"Ready/DeletionWaitsOnCreateOutcome": "written by unstructured-runtime, not this repo; not ours to flip (issue 1144)",
}

// TestTerminalAgreesWithPlumbing compares the `ours` column of the terminal table in docs/ready-reasons.md
// with plumbing's table, row by row. It deliberately does NOT derive the expectation from `clearsBy`:
// CreateRefusedPersistently is terminal by decision although it clears vendor-side (see the doc).
func TestTerminalAgreesWithPlumbing(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "ready-reasons.md"))
	if err != nil {
		t.Fatal(err)
	}
	doc := string(b)
	re := regexp.MustCompile("(?m)^\\| `([A-Za-z]+)/([A-Za-z]+)` \\| (true|false) \\|")
	plumbing := map[string]bool{}
	for _, r := range conditions.TerminalReadyReasons() {
		plumbing[r.Reason] = true
	}
	if len(plumbing) == 0 {
		t.Fatal("plumbing's terminal table is empty; the comparison would pass over nothing")
	}

	checked, agreed, diverged, skipped := 0, 0, 0, 0
	for _, m := range re.FindAllStringSubmatch(doc, -1) {
		typ, reason, ours := m[1], m[2], m[3] == "true"
		key := typ + "/" + reason
		if typ != "Ready" {
			skipped++ // plumbing's table is Ready-only
			continue
		}
		checked++
		_, known := knownTerminalDivergence[key]
		switch {
		case ours == plumbing[reason]:
			agreed++
			if known {
				t.Errorf("%s is listed as a known divergence but now agrees with plumbing; remove the exception", key)
			}
		case known:
			diverged++
		default:
			diverged++
			t.Errorf("%s: docs say terminal=%v, plumbing's table says %v. Decide from clearsBy which is wrong; see docs/ready-reasons.md", key, ours, plumbing[reason])
		}
	}
	t.Logf("%d of %d Ready rows checked against plumbing's %d-reason terminal table: %d agree, %d diverge (%d known); %d Synced rows skipped",
		checked, checked, len(plumbing), agreed, diverged, len(knownTerminalDivergence), skipped)
	if checked == 0 {
		t.Fatal("0 of 0 rows checked: the table was not parsed, so agreement proves nothing")
	}
	if checked < len(knownTerminalDivergence) || checked != agreed+diverged {
		t.Fatalf("denominator inconsistent: checked %d, agreed %d, diverged %d", checked, agreed, diverged)
	}
	for k := range knownTerminalDivergence {
		if !strings.Contains(doc, "`"+k+"`") {
			t.Errorf("known divergence %s is not a row in the doc", k)
		}
	}
}

// knownTerminalControllerConflict is PENDING A FIX, not an accepted divergence (issue 1161). Each row here
// is terminal in plumbing's table today, and that is the DEFECT: the row's own sentence in
// docs/ready-reasons.json says the controller clears it (a later observe finds the token), so it is not
// terminal, and a terminal reason makes a Helm wait FAIL an install that would have recovered. The
// resolution is to remove the row from plumbing's terminal table; plumbing is another repository, so this
// entry exists only until that lands. Do not "fix" it by dropping controller from the row's routes or by
// rewriting its sentence. The loop in TestTerminalRowsDoNotClaimController visits only rows that are terminal
// in plumbing, so it cannot see an entry whose reason has left that table; a separate pass over this map
// fails for any such key, which is the signal to delete the entry.
//
// Empty since plumbing v1.135.0 dropped DispatchedButNotObserved from its terminal table (issue 1161).
var knownTerminalControllerConflict = map[string]string{}

// TestTerminalRowsDoNotClaimController: a reason in plumbing's terminal table is one a Helm wait fails
// the install on, so "a later reconcile clears it" contradicts it. For a terminal Ready row in this
// file, clearsBy must not be controller, and an undetermined row must not list controller among its
// routes. Read from the same table as TestTerminalAgreesWithPlumbing.
func TestTerminalRowsDoNotClaimController(t *testing.T) {
	f := loadSchemaFile(t)
	undet := f.undeterminedRows(t)
	terminal := map[string]bool{}
	for _, r := range conditions.TerminalReadyReasons() {
		terminal[r.Reason] = true
	}
	if len(terminal) == 0 {
		t.Fatal("plumbing's terminal table is empty; the check would pass over nothing")
	}
	checked := 0
	for _, r := range f.Reasons {
		if r.Type != "Ready" || !terminal[r.Reason] {
			continue
		}
		checked++
		if r.ClearsBy == nil {
			t.Errorf("%s is terminal in plumbing and has no clearsBy", r.key())
			continue
		}
		conflict := *r.ClearsBy == "controller"
		if *r.ClearsBy == "undetermined" {
			for _, route := range undet[r.key()].Routes {
				if route == "controller" {
					conflict = true
				}
			}
		}
		_, known := knownTerminalControllerConflict[r.key()]
		switch {
		case conflict && known:
			// documented, see knownTerminalControllerConflict
		case conflict:
			t.Errorf("%s is in plumbing's terminal table but claims the controller can clear it (clearsBy %s)", r.key(), *r.ClearsBy)
		case known:
			t.Errorf("%s is a known terminal/controller conflict but no longer conflicts; remove the exception", r.key())
		}
	}
	// The loop above only visits rows that are terminal in plumbing, so it can never notice an exception
	// whose reason LEFT the terminal table. Walk the exceptions themselves.
	for k := range knownTerminalControllerConflict {
		reason := strings.TrimPrefix(k, "Ready/")
		if !strings.HasPrefix(k, "Ready/") || !terminal[reason] {
			t.Errorf("%s is listed as a known terminal/controller conflict but is not in plumbing's terminal table; remove the exception", k)
		}
	}
	// Ready/CreateRefusedPersistently is terminal by decision and undetermined [outside spec]: it must be
	// among the rows inspected, or this test measured nothing about the row it exists for.
	if checked == 0 || !terminal["CreateRefusedPersistently"] {
		t.Fatalf("%d terminal rows of ours inspected (CreateRefusedPersistently terminal=%v); the check measured nothing",
			checked, terminal["CreateRefusedPersistently"])
	}
	t.Logf("%d of our Ready rows are in plumbing's %d-reason terminal table; none claims controller", checked, len(terminal))
}

// TestSurvivingTerminalDivergencesAreTheThreeRuntimeRows pins the legitimate exceptions: exactly the three
// rows written by unstructured-runtime, each still terminal in plumbing and still `false` in the doc.
func TestSurvivingTerminalDivergencesAreTheThreeRuntimeRows(t *testing.T) {
	want := []string{"Ready/CreateOutcomeUnanswerable", "Ready/CreateOutcomeUnresolved", "Ready/DeletionWaitsOnCreateOutcome"}
	if len(knownTerminalDivergence) != len(want) {
		t.Fatalf("knownTerminalDivergence has %d entries, want %d: %v", len(knownTerminalDivergence), len(want), knownTerminalDivergence)
	}
	terminal := map[string]bool{}
	for _, r := range conditions.TerminalReadyReasons() {
		terminal[r.Reason] = true
	}
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "ready-reasons.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range want {
		if _, ok := knownTerminalDivergence[k]; !ok {
			t.Errorf("%s is missing from knownTerminalDivergence", k)
		}
		if !terminal[strings.TrimPrefix(k, "Ready/")] {
			t.Errorf("%s is no longer terminal in plumbing; the exception is stale", k)
		}
		if !strings.Contains(string(b), "| `"+k+"` | false | true |") {
			t.Errorf("%s: doc row is not `false | true`", k)
		}
	}
}
