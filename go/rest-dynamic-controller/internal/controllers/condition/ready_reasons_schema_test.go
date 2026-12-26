//go:build unit || integration

package condition

import (
	"bytes"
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
	WriterRow string  `json:"writer"`
}

type schemaFile struct {
	SchemaVersion *int                       `json:"schemaVersion"`
	Inherited     inheritedFrom              `json:"_inheritedFrom"`
	Writer        string                     `json:"writer"`
	Reasons       []schemaRow                `json:"reasons"`
	NonReady      []schemaRow                `json:"_nonReadyRows"`
	Undetermined  map[string]json.RawMessage `json:"_undetermined"`
}

// undeterminedRow is the v1 value of an `_undetermined` entry: exactly {routes, why}.
type undeterminedRow struct {
	Routes []string `json:"routes"`
	Why    string   `json:"why"`
}

// undeterminedRows decodes every `_undetermined` value STRICTLY (unknown members are an error), so a
// plain string, a missing member or a third member fails here rather than decoding to a zero value.
func (f schemaFile) undeterminedRows(t *testing.T) map[string]undeterminedRow {
	t.Helper()
	out := map[string]undeterminedRow{}
	for k, raw := range f.Undetermined {
		var row undeterminedRow
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&row); err != nil {
			t.Errorf("_undetermined[%s] is not exactly {routes, why}: %v (value %s)", k, err, raw)
			continue
		}
		out[k] = row
	}
	return out
}

// Denominators. wantReadyRows is the number of Ready rows this controller constructs (the Ready reasons
// the runtime constructs are NAMED in _inheritedFrom, not rows); the completeness test derives the same
// number from the code, so this literal is a second, independent pin.
const (
	// 18 -> 20 on 2026-12-26 (issue 1379): PaginationIncompleteAtMaxPages and PaginationPageUnreadable,
	// the two outcomes of a collecting get that did not read the collection to its end. Both are
	// undetermined, so wantUndetermined moves with them.
	wantReadyRows = 20
	// 13 -> 14 on 2026-12-24 (issue 1365): AdoptedWithoutComparison, the third state of
	// ResolverDigestRecorded.
	wantNonReadyRows = 15
	wantUndetermined = 14
	// wantInherited counts NAMES, not rows. unstructured-runtime emits Ready/ReconcilePaused at two
	// statuses (True and Unknown), so these 14 names stand for 15 (type, status, reason) triples. The
	// triple is the real identity -- the runtime says so and its own file carries both as rows -- but
	// this file stays keyed by name because it is parsed downstream, and the split is asserted in
	// ready_reasons_table_test.go (statusSplitReasons) instead.
	wantInherited = 14
	// wantInheritedNonReady: the runtime's non-Ready rows (all Synced), named as Type/Reason in
	// _inheritedFrom.nonReadyReasons. A separate set from the Ready names so the two cannot be confused.
	wantInheritedNonReady = 7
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
	if len(f.Inherited.Reasons) != wantInherited {
		t.Errorf("`_inheritedFrom.reasons` has %d names, want %d", len(f.Inherited.Reasons), wantInherited)
	}
}

// TestSchemaVersionAndWriter: schemaVersion is exactly 1, and the writer is the repo name of the
// constructing code, compared EXACTLY at the top level and on every row this controller defines. A
// trailing space or a different case is a different string to the validator.
func TestSchemaVersionAndWriter(t *testing.T) {
	f := loadSchemaFile(t)
	if f.SchemaVersion == nil || *f.SchemaVersion != 1 {
		t.Errorf("schemaVersion = %v, want 1", f.SchemaVersion)
	}
	if f.Writer != rdcWriter {
		t.Errorf("top-level writer %q, want exactly %q", f.Writer, rdcWriter)
	}
	if len(f.Reasons) != wantReadyRows {
		t.Fatalf("%d reasons rows, want %d: the per-row writer loop would measure the wrong set", len(f.Reasons), wantReadyRows)
	}
	for _, r := range f.Reasons {
		if r.WriterRow != rdcWriter {
			t.Errorf("%s: row writer %q, want exactly %q", r.key(), r.WriterRow, rdcWriter)
		}
	}
	// _nonReadyRows is outside the v1 contract, but ownership (one file per writer) is not a property of
	// which section the validator reads: it holds ONLY this repo's rows. Another writer's row there fails.
	if len(f.NonReady) != wantNonReadyRows {
		t.Fatalf("%d _nonReadyRows, want %d: the writer loop would measure the wrong set", len(f.NonReady), wantNonReadyRows)
	}
	var own int
	for _, r := range f.NonReady {
		if r.WriterRow != rdcWriter {
			t.Errorf("%s: _nonReadyRows row writer %q, want exactly %q (another writer's row belongs in _inheritedFrom.nonReadyReasons)", r.key(), r.WriterRow, rdcWriter)
			continue
		}
		own++
	}
	if own != wantNonReadyRows {
		t.Errorf("_nonReadyRows: %d rows with writer %q, want %d", own, rdcWriter, wantNonReadyRows)
	}
}

// TestInheritedFromNamesTheRuntimeRows pins the names and the repo, and ties the tag to the RESOLVED
// module version, so a name cannot be dropped or added unnoticed and the tag cannot drift from the pin.
func TestInheritedFromNamesTheRuntimeRows(t *testing.T) {
	f := loadSchemaFile(t)
	if f.Inherited.Repo != "krateo-platformops/unstructured-runtime" {
		t.Errorf("_inheritedFrom repo = %q", f.Inherited.Repo)
	}
	// THE TAG IS READ FROM THE BUILD, NOT TYPED HERE (see moduleVersion). The names below are a census
	// of the runtime AS RESOLVED, so a tag naming a different version makes this file claim a census it
	// did not do -- which is exactly how it went stale before.
	if got, want := f.Inherited.Tag, moduleVersion(t, runtimeModule); got != want {
		t.Errorf("_inheritedFrom.tag = %q, but %s resolves to %q for this build: the names below were "+
			"censused against the resolved version, so the tag must name it", got, runtimeModule, want)
	}
	want := []string{"Unavailable", "Creating", "Deleting", "Available", "ReconcilePaused", "ObserveFailed",
		"CreateOutcomeUnknown", "CreateOutcomeUnanswerable", "CreateOutcomeUnresolved", "DeletionWaitsOnCreateOutcome",
		"CreateNotDeclared", "UpdateNotDeclared", "CreateWithheldByPolicy", "NotObserved"}
	got := append([]string{}, f.Inherited.Reasons...)
	sort.Strings(got)
	sort.Strings(want)
	if len(want) != wantInherited || strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("_inheritedFrom.reasons = %v, want %v", got, want)
	}
	// None of them may also be a row in `reasons`: one file per writer.
	have := map[string]bool{}
	for _, r := range f.Reasons {
		have[r.Reason] = true
	}
	for _, n := range f.Inherited.Reasons {
		if have[n] {
			t.Errorf("%s is both a `reasons` row and inherited from the runtime", n)
		}
		if strings.Contains(n, "/") {
			t.Errorf("_inheritedFrom.reasons holds %q: a Type/Reason key is a non-Ready row and belongs in nonReadyReasons", n)
		}
	}

	// The non-Ready set: exactly these six, kept apart from the Ready names above.
	wantNR := []string{"Synced/ReconcileSuccess", "Synced/ReconcileError", "Synced/ReconcilePaused",
		"Synced/ReconcileDeferred", "Synced/ManagementPolicyInvalid", "Synced/DeletionPolicyInvalid",
		"Synced/NotObserved"}
	gotNR := append([]string{}, f.Inherited.NonReadyReasons...)
	sort.Strings(gotNR)
	sort.Strings(wantNR)
	if len(wantNR) != wantInheritedNonReady || strings.Join(gotNR, ",") != strings.Join(wantNR, ",") {
		t.Errorf("_inheritedFrom.nonReadyReasons = %v, want %v", gotNR, wantNR)
	}
	own := map[string]bool{}
	for _, r := range f.NonReady {
		own[r.key()] = true
	}
	for _, k := range f.Inherited.NonReadyReasons {
		if !strings.Contains(k, "/") || strings.HasPrefix(k, "Ready/") {
			t.Errorf("_inheritedFrom.nonReadyReasons holds %q: want a non-Ready Type/Reason key", k)
		}
		if own[k] {
			t.Errorf("%s is both a _nonReadyRows row and inherited from the runtime", k)
		}
		if _, listed := f.Undetermined[k]; listed {
			t.Errorf("_undetermined still describes %s, which is the runtime's row and is not in this file", k)
		}
	}
}

// TestTopLevelKeysAreExactlyV1: schemaVersion, writer, reasons, plus _-prefixed keys.
func TestTopLevelKeysAreExactlyV1(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "docs", "ready-reasons.json"))
	if err != nil {
		t.Fatal(err)
	}
	var top map[string]json.RawMessage
	if err := json.Unmarshal(raw, &top); err != nil {
		t.Fatal(err)
	}
	if len(top) < 3 {
		t.Fatalf("only %d top-level keys", len(top))
	}
	for _, k := range []string{"schemaVersion", "writer", "reasons"} {
		if _, ok := top[k]; !ok {
			t.Errorf("top-level key %q is missing", k)
		}
	}
	for k := range top {
		switch {
		case k == "schemaVersion" || k == "writer" || k == "reasons":
		case strings.HasPrefix(k, "_"):
		default:
			t.Errorf("top-level key %q is neither schemaVersion, writer, reasons nor _-prefixed", k)
		}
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
	for k, row := range f.undeterminedRows(t) {
		why := row.Why
		if !strings.HasPrefix(why, "undetermined: ") {
			t.Errorf("_undetermined[%s] must start with \"undetermined: \" and give one sentence of why", k)
		}
	}
	// DENOMINATOR: 4 True rows, 27 non-True rows, of which 15 carry a derived value and 12 are undetermined.
	// (Before the runtime's rows left the file: 8, 37, 20 and 17. Before issue 1266 split
	// PaginationTotalContradicted out of PaginationNotWalkable: 4, 26, 15 and 11.)
	// 4 -> 5 True rows on 2026-12-24 (issue 1365): AdoptedWithoutComparison is True, because two consumer
	// displays treat every non-True condition as not-good and detection genuinely is in place from there on.
	// 27 -> 28 -> 30 non-True on 2026-12-26 (issue 1379): PaginationIncompleteAtMaxPages and
	// PaginationPageUnreadable, both False and both undetermined, so the derived count moves with
	// wantUndetermined rather than against it.
	if trueRows != 5 || nonTrue != 30 || withClearsBy != 30-wantUndetermined || undet != wantUndetermined {
		t.Errorf("census: %d True, %d non-True, %d derived, %d undetermined; want 5, 30, %d, %d", trueRows, nonTrue, withClearsBy, undet, 30-wantUndetermined, wantUndetermined)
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
		// Ready/Unavailable and Ready/CreateOutcomeUnknown (decided with authn) are the runtime's rows and are
		// pinned in its file, not here.
		// The UpdateBody* rows, determined from the code that writes them.
		"UpdateBodyComplete/UpdateBodyPathsPruned":      "spec",
		"UpdateBodyComplete/UpdateBodyPruneDisabled":    "spec",
		"UpdateBodyComplete/UpdateBodyNothingInspected": "spec",
		"UpdateBodyComplete/UpdateBodyFieldsUnsendable": "spec",
		"RequestBodyAddressable/SpecFieldNotSendable":   "spec",
		// Derived from the writer of each reason.
		"Ready/Updating":                      "controller",
		"Ready/ResourceNotUpToDate":           "controller",
		"Ready/DriftNotConverging":            "spec",
		"Ready/SpecChangeNoUpdateVerb":        "spec",
		"Ready/SpecChangeOutsideCompareScope": "spec",
		"Ready/CreateUnreachable":             "spec",
		"Ready/CorrelationTokenMissing":       "spec",
		"Ready/AuthorizationDenied":           "outside",
		"Ready/PaginationNotWalkable":         "spec",
		"Synced/AuthorizationDenied":          "outside",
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

// TestRowsHaveExactlyTheV1Keys: four keys (reason, type, status, writer), plus clearsBy on a non-True row.
// A `terminal` or `verdict` key (or any other) fails the validator on the other side. Read from raw maps,
// so a key the typed structs ignore still counts. `reasons` is the v1 contract; _nonReadyRows is outside it
// and keeps its `verdict` (always unevaluated), asserted in the completeness test.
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
	if len(rows) != wantReadyRows+wantNonReadyRows || len(f.Reasons) != wantReadyRows {
		t.Fatalf("%d rows (%d in reasons), want %d (%d)", len(rows), len(f.Reasons), wantReadyRows+wantNonReadyRows, wantReadyRows)
	}
	base := []string{"reason", "status", "type", "writer"}
	for i, r := range rows {
		want := len(base)
		if r["status"] != "True" {
			want++
		}
		if i >= len(f.Reasons) {
			want++ // the outside-the-contract section keeps its verdict
		} else if _, ok := r["verdict"]; ok {
			t.Errorf("%v/%v carries `verdict`, a reader's classification that lives in docs/ready-reasons.md", r["type"], r["reason"])
		}
		if len(r) != want {
			t.Errorf("%v/%v has %d keys, want %d (%v, plus clearsBy iff not True, plus verdict outside reasons): %v", r["type"], r["reason"], len(r), want, base, r)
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
	if !strings.Contains(md, "Definition: terminal is a CLASSIFICATION") {
		t.Errorf("docs/ready-reasons.md no longer states what terminal means")
	}
	re := regexp.MustCompile("(?m)^\\| `([A-Za-z]+/[A-Za-z]+)` \\| (true|false) \\|")
	ours := map[string]string{}
	for _, m := range re.FindAllStringSubmatch(md, -1) {
		ours[m[1]] = m[2]
	}
	wantTrue := []string{"Ready/DriftNotConverging", "Ready/CreateUnreachable", "Ready/CreateFailed", "Synced/CreateFailed",
		"Ready/UpdateFailed", "Ready/AuthorizationDenied", "Synced/AuthorizationDenied", "Ready/NoIdentifierRecorded",
		"Ready/NoCreateVerbDeclared", "Ready/CreateNotDeclared",
		"Ready/CreateRefusedPersistently", "Ready/SpecChangeNoUpdateVerb", "Ready/SpecChangeOutsideCompareScope",
		"Ready/CorrelationTokenMissing"}
	wantFalse := []string{"Ready/CreateOutcomeUnanswerable", "Ready/CreateOutcomeUnresolved",
		"Ready/DeletionWaitsOnCreateOutcome", "Ready/Unavailable", "Ready/DispatchedButNotObserved"}
	if len(ours) != len(wantTrue)+len(wantFalse) {
		t.Fatalf("parsed %d terminal rows from the markdown, want %d", len(ours), len(wantTrue)+len(wantFalse))
	}
	f := loadSchemaFile(t)
	have := map[string]bool{}
	for _, r := range f.allRows() {
		have[r.key()] = true
	}
	// The runtime's Ready rows are named, not rows: the markdown tabulates five of them.
	for _, n := range f.Inherited.Reasons {
		have["Ready/"+n] = true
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

// TestUndeterminedRoutesShape: every `_undetermined` value is exactly {routes, why}; routes holds at
// least two DISTINCT values from controller|spec|metadata|outside, sorted. A row whose sentence names
// one route is not undetermined and must not be padded to fit: it carries a single clearsBy instead.
func TestUndeterminedRoutesShape(t *testing.T) {
	f := loadSchemaFile(t)
	rows := f.undeterminedRows(t)
	if len(rows) != wantUndetermined {
		t.Fatalf("%d _undetermined rows decoded, want %d", len(rows), wantUndetermined)
	}
	valid := map[string]bool{"controller": true, "spec": true, "metadata": true, "outside": true}
	for k, row := range rows {
		if len(row.Routes) < 2 {
			t.Errorf("%s has %d routes; fewer than two means it is not undetermined (do not pad)", k, len(row.Routes))
		}
		if !sort.StringsAreSorted(row.Routes) {
			t.Errorf("%s routes %v are not sorted", k, row.Routes)
		}
		seen := map[string]bool{}
		for _, r := range row.Routes {
			if !valid[r] {
				t.Errorf("%s has route %q, not one of controller|spec|metadata|outside", k, r)
			}
			if seen[r] {
				t.Errorf("%s repeats route %q", k, r)
			}
			seen[r] = true
		}
		if strings.TrimSpace(row.Why) == "" {
			t.Errorf("%s has an empty why", k)
		}
	}
}
