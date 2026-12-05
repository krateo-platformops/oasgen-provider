//go:build unit || integration

package condition

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// This file pins the SHAPE of docs/ready-reasons.json (the schema migrated to the shared v1 shape,
// pending validation by the authn session that maintains the equivalent files). The census in
// ready_reasons_table_test.go owns WHICH reasons exist; this owns where a row lives and what it says
// about how it clears.
//
// Counts are asserted with a stated denominator and every loop is preceded by a count, so a test that
// inspected zero rows fails rather than passes.

type schemaRow struct {
	Reason    string  `json:"reason"`
	Type      string  `json:"type"`
	Status    string  `json:"status"`
	ClearsBy  *string `json:"clearsBy"`
	Terminal  bool    `json:"terminal"`
	Verdict   string  `json:"verdict"`
	WriterRow string  `json:"writer"`
}

type schemaFile struct {
	Writer       string            `json:"writer"`
	Reasons      []schemaRow       `json:"reasons"`
	NonReady     []schemaRow       `json:"_nonReadyRows"`
	Undetermined map[string]string `json:"_undetermined"`
}

const (
	wantReadyRows    = 28
	wantNonReadyRows = 17
	wantUndetermined = 17
)

func loadSchemaFile(t *testing.T) schemaFile {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "ready-reasons.json"))
	if err != nil {
		t.Fatalf("reading the table: %v", err)
	}
	var f schemaFile
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatalf("parsing the table: %v", err)
	}
	return f
}

func (r schemaRow) key() string { return r.Type + "/" + r.Reason }

// allRows is both sections: the clearsBy rule is stated over BOTH.
func (f schemaFile) allRows() []schemaRow {
	return append(append([]schemaRow{}, f.Reasons...), f.NonReady...)
}

func TestReadyReasonsSchemaCounts(t *testing.T) {
	f := loadSchemaFile(t)
	if len(f.Reasons) != wantReadyRows {
		t.Errorf("`reasons` has %d rows, want %d (the Ready rows)", len(f.Reasons), wantReadyRows)
	}
	if len(f.NonReady) != wantNonReadyRows {
		t.Errorf("`_nonReadyRows` has %d rows, want %d (every non-Ready row)", len(f.NonReady), wantNonReadyRows)
	}
	if len(f.Undetermined) != wantUndetermined {
		t.Errorf("`_undetermined` has %d entries, want %d", len(f.Undetermined), wantUndetermined)
	}
	if f.Writer == "" {
		t.Errorf("the top-level `writer` is missing")
	}
	if f.Writer != "RDC" {
		t.Errorf("top-level writer %q, want RDC", f.Writer)
	}
}

func TestReadySectionIsReadyOnlyAndNonReadyHoldsNoReady(t *testing.T) {
	f := loadSchemaFile(t)
	if len(f.Reasons) != wantReadyRows || len(f.NonReady) != wantNonReadyRows {
		t.Fatalf("section sizes %d/%d, want %d/%d: the loops below would not measure the intended rows",
			len(f.Reasons), len(f.NonReady), wantReadyRows, wantNonReadyRows)
	}
	for _, r := range f.Reasons {
		if r.Type != "Ready" {
			t.Errorf("`reasons` is Ready-only by definition, but %s has type %q", r.key(), r.Type)
		}
	}
	// The other direction: a Ready row left in _nonReadyRows is invisible to a consumer that reads
	// only `reasons`.
	for _, r := range f.NonReady {
		if r.Type == "Ready" {
			t.Errorf("`_nonReadyRows` holds the Ready row %s; a consumer reading `reasons` would never see it", r.key())
		}
	}
}

func TestClearsByPresentIffNotTrue(t *testing.T) {
	f := loadSchemaFile(t)
	rows := f.allRows()
	if len(rows) != wantReadyRows+wantNonReadyRows {
		t.Fatalf("%d rows across both sections, want %d: the iff check would measure the wrong set",
			len(rows), wantReadyRows+wantNonReadyRows)
	}
	valid := map[string]bool{"controller": true, "spec": true, "metadata": true, "outside": true, "deliberate": true, "undetermined": true}
	var nonTrue, withClearsBy, trueRows, undet int
	for _, r := range rows {
		_, listed := f.Undetermined[r.key()]
		switch {
		case r.Status == "True":
			trueRows++
			if r.ClearsBy != nil {
				t.Errorf("%s has status True and must not carry clearsBy (has %q)", r.key(), *r.ClearsBy)
			}
			if listed {
				t.Errorf("%s is listed in _undetermined but is status True", r.key())
			}
		default:
			nonTrue++
			if r.ClearsBy == nil {
				t.Errorf("%s has status %s and no clearsBy", r.key(), r.Status)
				continue
			}
			if !valid[*r.ClearsBy] {
				t.Errorf("%s has clearsBy %q, not one of controller|spec|metadata|outside|deliberate|undetermined", r.key(), *r.ClearsBy)
			}
			// BOTH DIRECTIONS: undetermined <=> listed in _undetermined.
			isUndet := *r.ClearsBy == "undetermined"
			if isUndet && !listed {
				t.Errorf("%s has clearsBy undetermined but is not named in _undetermined", r.key())
			}
			if !isUndet && listed {
				t.Errorf("%s is named in _undetermined but has clearsBy %q", r.key(), *r.ClearsBy)
			}
			if isUndet {
				undet++
			} else {
				withClearsBy++
			}
		}
	}
	for k, why := range f.Undetermined {
		if !strings.HasPrefix(why, "undetermined: ") {
			t.Errorf("_undetermined[%s] must start with \"undetermined: \" and give one sentence of why", k)
		}
	}
	// DENOMINATOR: 8 True rows, 37 non-True rows, of which 20 carry a derived value and 17 are undetermined.
	if trueRows != 8 || nonTrue != 37 || withClearsBy != 37-wantUndetermined || undet != wantUndetermined {
		t.Errorf("census: %d True, %d non-True, %d derived, %d undetermined; want 8, 37, %d, %d", trueRows, nonTrue, withClearsBy, undet, 37-wantUndetermined, wantUndetermined)
	}
	// Every _undetermined key names a real row.
	have := map[string]bool{}
	for _, r := range rows {
		have[r.key()] = true
	}
	for k := range f.Undetermined {
		if !have[k] {
			t.Errorf("_undetermined names %s, which is not a row", k)
		}
	}
}

// TestDecidedClearsByValues pins the values agreed with the authn session, and the ones derived from
// the code that writes each reason, so a drive-by edit fails. Rows absent from this map and from
// _undetermined are caught by the iff test above.
func TestDecidedClearsByValues(t *testing.T) {
	f := loadSchemaFile(t)
	want := map[string]string{
		// Decided with authn; do not re-derive.
		"Ready/Unavailable":          "controller", // step-2 semantics: converging, although plumbing's terminal table still lists it
		"Ready/CreateOutcomeUnknown": "controller",
		// The UpdateBody* rows, determined from the code that writes them.
		"UpdateBodyComplete/UpdateBodyPathsPruned":      "spec",
		"UpdateBodyComplete/UpdateBodyPruneDisabled":    "spec",
		"UpdateBodyComplete/UpdateBodyNothingInspected": "spec",
		// Derived from the writer of each reason.
		"Ready/Updating":                      "controller",
		"Ready/ResourceNotUpToDate":           "controller",
		"Ready/Creating":                      "controller",
		"Ready/Deleting":                      "controller",
		"Synced/ReconcileDeferred":            "controller",
		"Ready/DriftNotConverging":            "spec",
		"Ready/SpecChangeNoUpdateVerb":        "spec",
		"Ready/SpecChangeOutsideCompareScope": "spec",
		"Ready/CreateUnreachable":             "spec",
		"Ready/CorrelationTokenMissing":       "spec",
		"Ready/AuthorizationDenied":           "outside",
		"Synced/AuthorizationDenied":          "outside",
		"Synced/ReconcilePaused":              "deliberate",
		"Synced/ManagementPolicyInvalid":      "metadata",
		"Synced/DeletionPolicyInvalid":        "metadata",
		"Ready/CreateFailed":                  "undetermined",
	}
	got := map[string]*string{}
	for _, r := range f.allRows() {
		got[r.key()] = r.ClearsBy
	}
	if len(got) != wantReadyRows+wantNonReadyRows {
		t.Fatalf("%d distinct rows, want %d", len(got), wantReadyRows+wantNonReadyRows)
	}
	keys := make([]string, 0, len(want))
	for k := range want {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v, ok := got[k]
		switch {
		case !ok:
			t.Errorf("%s: no such row", k)
		case v == nil:
			t.Errorf("%s: no clearsBy, want %q", k, want[k])
		case *v != want[k]:
			t.Errorf("%s: clearsBy %q, want %q", k, *v, want[k])
		}
	}
	// Status-True rows pinned to NONE (UpdateBodyComplete is the one the schema was extended for).
	if v, ok := got["UpdateBodyComplete/UpdateBodyComplete"]; !ok || v != nil {
		t.Errorf("UpdateBodyComplete/UpdateBodyComplete must exist with no clearsBy (ok=%v)", ok)
	}
}

// TestRowsHaveExactlyTheV1Keys: five keys, plus clearsBy on a non-True row. A `terminal` key (or any
// other) fails the validator on the other side. Read from raw maps, so a key the typed structs ignore
// still counts.
func TestRowsHaveExactlyTheV1Keys(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "ready-reasons.json"))
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Reasons  []map[string]any `json:"reasons"`
		NonReady []map[string]any `json:"_nonReadyRows"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	rows := append(append([]map[string]any{}, f.Reasons...), f.NonReady...)
	if len(rows) != wantReadyRows+wantNonReadyRows {
		t.Fatalf("%d rows, want %d", len(rows), wantReadyRows+wantNonReadyRows)
	}
	base := []string{"reason", "status", "type", "verdict", "writer"}
	for _, r := range rows {
		want := len(base)
		if r["status"] != "True" {
			want++
		}
		if len(r) != want {
			t.Errorf("%v/%v has %d keys, want %d (%v, plus clearsBy iff not True): %v", r["type"], r["reason"], len(r), want, base, r)
		}
		for _, k := range base {
			if _, ok := r[k]; !ok {
				t.Errorf("%v/%v lacks key %q", r["type"], r["reason"], k)
			}
		}
		if _, ok := r["terminal"]; ok {
			t.Errorf("%v/%v carries `terminal`, which is not a v1 row key (it is defined in docs/ready-reasons.md)", r["type"], r["reason"])
		}
	}
}

// TestTerminalIsDefinedInTheMarkdown pins the `ours` column of the table that replaced the JSON key, so
// the information moved rather than vanished. Rows are `| `Type/Reason` | true|false | ... |`.
func TestTerminalIsDefinedInTheMarkdown(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "ready-reasons.md"))
	if err != nil {
		t.Fatal(err)
	}
	md := string(b)
	if !strings.Contains(md, "Definition: a reason is terminal when") {
		t.Errorf("docs/ready-reasons.md no longer states what terminal means")
	}
	re := regexp.MustCompile("(?m)^\\| `([A-Za-z]+/[A-Za-z]+)` \\| (true|false) \\|")
	ours := map[string]string{}
	for _, m := range re.FindAllStringSubmatch(md, -1) {
		ours[m[1]] = m[2]
	}
	wantTrue := []string{"Ready/DriftNotConverging", "Ready/CreateUnreachable", "Ready/CreateFailed", "Synced/CreateFailed",
		"Ready/UpdateFailed", "Ready/AuthorizationDenied", "Synced/AuthorizationDenied", "Ready/NoIdentifierRecorded",
		"Ready/NoCreateVerbDeclared", "Ready/DispatchedButNotObserved", "Ready/CreateNotDeclared"}
	wantFalse := []string{"Ready/CreateRefusedPersistently", "Ready/SpecChangeNoUpdateVerb", "Ready/SpecChangeOutsideCompareScope",
		"Ready/CorrelationTokenMissing", "Ready/CreateOutcomeUnanswerable", "Ready/CreateOutcomeUnresolved",
		"Ready/DeletionWaitsOnCreateOutcome", "Ready/Unavailable"}
	if len(ours) != len(wantTrue)+len(wantFalse) {
		t.Fatalf("parsed %d terminal rows from the markdown, want %d", len(ours), len(wantTrue)+len(wantFalse))
	}
	f := loadSchemaFile(t)
	have := map[string]bool{}
	for _, r := range f.allRows() {
		have[r.key()] = true
	}
	for _, k := range wantTrue {
		if ours[k] != "true" {
			t.Errorf("%s: markdown says terminal %q, want true", k, ours[k])
		}
	}
	for _, k := range wantFalse {
		if ours[k] != "false" {
			t.Errorf("%s: markdown says terminal %q, want false", k, ours[k])
		}
	}
	for k := range ours {
		if !have[k] {
			t.Errorf("markdown terminal table names %s, which is not a row", k)
		}
	}
}
