package v1alpha1

import (
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"testing"
)

// A LEDGER, NOT A LIMIT: the byte size of each copy of the shipped RestDefinition CRD.
//
// Sibling of TestSchemaRuleLedger (schema_rule_ledger_test.go), which does the same for the CEL rule
// count, and of TestGeneratedCRDIsWithinCELCostBudget, which asks "does it install". This asks the
// complement: "did it MOVE". The size grew three times without anybody being asked to look
// (212,757 bytes at 1.2.0-1.4.0; +1,471 for one field in 1.5.0; +623 for description PROSE ALONE in
// 1.5.1; +3,460 for the create-outcome field in #1031; +841 for description prose alone after it). Descriptions only ever grow, and kubebuilder
// copies every Go comment into the CRD verbatim. (Those history figures are for the helm copy.)
//
// It asserts EQUALITY, not an upper bound, so it fails on shrinkage too: a field or a rule silently
// disappearing from the CRD is a worse defect than one appearing. Size is what is guarded rather than
// strictness: the CRD has no `additionalProperties: false` anywhere (0 occurrences), so an unknown field
// is pruned rather than refused -- a separate property this test does not touch.
//
// WHICH FIGURE THE PERCENTAGES USE, AND WHY: both are computed from the compact JSON size, not from the
// YAML size this test asserts. The apiserver's request body is JSON, so the YAML size on disk is not what
// the 3 MiB cap measures; and kubectl writes the serialised JSON object into last-applied-configuration,
// not the YAML text, so the same holds for the annotation cap. Recomputing either percentage from the
// YAML would overstate it by about 55% and measure nothing that is ever sent or stored.
//
// CONTEXT FOR THE NUMBER, not part of the assertion. What was established, from where, and WHICH INSTALL
// PATH each limit governs (a limit that exists upstream is not automatically one on our path):
//
//	3 MiB (3,145,728)  the apiserver's default request-body limit, Config.MaxRequestBodyBytes in
//	                   k8s.io/apiserver pkg/server/config.go (read at v0.37.2). It governs EVERY install
//	                   path, so it is the BINDING ceiling on the path this chart takes. The CRD is 251,239
//	                   bytes as YAML (160,646 as the compact JSON the request body carries, about 5.1% of it, ~19.6x headroom): this ledger is a long-horizon guard
//	                   against silent drift, not a guard against an imminent install failure.
//	256 KiB (262,144)  TotalAnnotationSizeLimitB, k8s.io/apimachinery pkg/api/validation/objectmeta.go
//	                   (read at v0.30.0 and v0.37.2, same value): the cap on ALL of an object's annotations
//	                   together. It binds only a path that writes the whole object into an annotation, i.e.
//	                   CLIENT-SIDE `kubectl apply` (its last-applied-configuration annotation; kubectl's
//	                   documented behaviour, not checkable from this repo's dependencies). That means a human
//	                   running `kubectl apply -f` on the CRD by hand: the compact JSON is 160,646 bytes,
//	                   61.3% of the cap, and the YAML this test counts is larger. A user-facing docs warning
//	                   about hand-applying the CRD is wanted (not done here: this change is test-only).
//
// Our own install path does NOT go through client-side apply. Measured by the sessions owning it: the
// installer renders oasgen-provider-crds as a CompositionDefinition plus composition (component-pins.yaml:
// name oasgen-provider-crd, kind OasgenProviderCrds) and client-side-applies only its own small CRs
// (self-bootstrap.yaml:350 and :441); core-provider's composition-dynamic-controller installs and upgrades
// the chart through plumbing's Helm 3 client, which creates the template and three-way-patches it. No
// last-applied writer exists on that path in non-test Go across plumbing v1.117.0 and Helm 3.20.2:
// plumbing's only reference DELETES the annotation (helm/v3/reconcile.go:785), Helm 3's pkg has 0
// references (controls: CreateThreeWayMergePatch present in pkg/kube, UpdateThreeWayMerge in plumbing),
// and core-provider's one reference also deletes it (internal/tools/deploy/chartinspector.go:186). The
// planned Helm 4 migration uses server-side apply, which does not write that annotation either. These
// citations are second-hand to this file; re-check them before relying on them.
//
// NOT established, so deliberately not given a number: etcd's own per-request limit (its default is
// commonly quoted as 1.5 MiB, but etcd is not a dependency here and nothing in this repo confirms it).
// If you need it, look it up for the etcd your clusters run; do not trust the figure in this sentence.
//
// WHY THE FIXTURE IS INCLUDED in the equality check: `go generate` (apis/generate.go) copies the CRD
// into rest-dynamic-controller/testdata/crds, and #1031's field moved all three copies in lockstep, so
// "all three identical" is the invariant that holds today. If a test ever legitimately needs a PINNED
// older CRD there, drop that path from crdCopies and wantCRDCopies deliberately; the failure message for
// the fixture is separate so that is an informed choice, not a surprise.
const (
	crdHelm    = "helm/oasgen-provider-crds/templates/ogen.krateo.io_restdefinitions.yaml"
	crdOasgen  = "go/oasgen-provider/crds/ogen.krateo.io_restdefinitions.yaml"
	crdFixture = "go/rest-dynamic-controller/testdata/crds/ogen.krateo.io_restdefinitions.yaml"

	crdFileName = "ogen.krateo.io_restdefinitions.yaml"
)

// UPDATE THESE DELIBERATELY. A diff here is the test working. One figure PER COPY: they are equal today,
// but a single shared number could not say which one moved.
//
// helm copy history: 1.2.0-1.4.0 212,757 -> 1.5.0 214,228 -> 1.5.1 214,851 -> 218,311 (#1031, +3,460)
// -> 219,152 (+841, description prose alone: the caseFold postpones-the-rename correction, relates to #1007).
// The other two were measured only at 218,311 and 219,152.
// -> 220,774 (issue 1235: the SchemaWarnings description states that each entry carries its code in brackets).
// -> 221,346 (issue 1242: pageNumber.response is required and the short-page rule's descriptions are replaced).
// -> 224,876 (issue 1242: header.absentMeans, an enum with a default and a doc comment stating its failure mode).
// -> 225,974 (issue 1242: response stays optional, its doc now explains why).
// -> 226,148 (issue 1252: pageSize and totalItemsPath docs now say the total is compared against items read).
// -> 226,156 (+8, description prose alone: observeApiRef claimed the observe does NOT get the whole spec,
// and buildExtras has passed it in every direction since 0.20.0).
// -> 244,506 (issue 1240's offsetLimit strategy: three new nested objects carrying their doc comments,
// each instantiated at BOTH pagination paths -- that doubling is the thing to check first when a number
// here moves more than the prose explains, and it is also what put the first attempt over the CEL cost
// budget; see the rule ledger).
// -> 247,813 (issue 1317's verbsDescription[].conflictNotCreatedBody: one object at ONE path, almost all
// of it the field's doc comment, which carries the example and the warning. It is a JQProgram without the
// type's two CEL rules -- with them the schema measured 1.001x over the CEL cost budget -- so the rule
// ledger does not move and the two checks run at generation, in validateConflictNotCreatedBody.)
// -> 251,239 (issue 1314's verbsDescription[].omitUnchanged: a []string at ONE path, so all but ~40 bytes
// of the +3,426 is the field's doc comment, which carries the three-condition rule. Measured on the JSON
// that the caps actually govern the move is +2,564 bytes, 60.3% -> 61.3% of the annotation cap.)
// -> 252,737 (issue 1379: the pagination CEL rule now admits `get` as well as `findby`. +33 bytes, and
// all of it is the rule and its message -- `|| self.action == 'get'` plus "or 'get'" in the text. NO new
// rule, so the rule ledger does not move and the CEL cost budget is untouched: widening an existing
// rule's disjunction is the one way to admit a verb without paying for another rule at this path.)
// -> 252,763 (issue 1379 again, same day: controller-gen WRAPS that message and I had written it as
// one line, so the drift guard failed on layout alone. +26 bytes, all of it the fold. The bytes are
// COPIED from the guard's own diff, not reasoned out: I predicted the wrap at column 80 and it is 81,
// and I predicted +25 and measured +26. Nothing here is a byte count I worked out by hand.)
var wantCRDBytes = map[string]int{
	crdHelm:    252763,
	crdOasgen:  252763,
	crdFixture: 252763,
}

// findCRDCopies walks the repository for every file with the CRD's name, returning repo-relative paths.
// Discovering rather than only reading the three known paths is what lets the denominator catch a
// FOURTH copy appearing unledgered.
func findCRDCopies(t *testing.T) []string {
	t.Helper()
	root := "../../../../.." // go/oasgen-provider/apis/restdefinitions/v1alpha1 -> repository root
	var found []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() && (d.Name() == ".git" || d.Name() == "node_modules") {
			return filepath.SkipDir
		}
		if !d.IsDir() && d.Name() == crdFileName {
			rel, err := filepath.Rel(root, p)
			if err != nil {
				return err
			}
			found = append(found, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walking %s: %v", root, err)
	}
	sort.Strings(found)
	return found
}

func TestShippedCRDSizeLedger(t *testing.T) {
	copies := findCRDCopies(t)

	// The denominator. A walk that matches nothing must never read as clean, and a wrong count (2 would
	// pass while ignoring a third file that can drift) must not either.
	if len(copies) == 0 {
		t.Fatalf("found NO copy of %s under the repository root: the walk is broken or the file moved, "+
			"and a ledger that inspects nothing must not pass", crdFileName)
	}
	want := make([]string, 0, len(wantCRDBytes))
	for p := range wantCRDBytes {
		want = append(want, p)
	}
	sort.Strings(want)
	if len(copies) != len(want) || !equalStrings(copies, want) {
		t.Fatalf("found %d copies of %s: %v\nthe ledger covers %d: %v\n\n"+
			"A copy was added, removed or moved. Decide whether it is shipped, then update the three constants "+
			"and wantCRDBytes in this file in the same commit.", len(copies), crdFileName, copies, len(want), want)
	}

	data := map[string][]byte{}
	for _, p := range copies {
		b, err := os.ReadFile(filepath.Join("../../../../..", p))
		if err != nil {
			t.Fatalf("reading %s: %v", p, err)
		}
		data[p] = b
	}

	// Identical to each other FIRST: a ledger on one copy while another drifts would report clean.
	// Two different defects, two different remedies, so two different messages.
	if !bytes.Equal(data[crdHelm], data[crdOasgen]) {
		t.Errorf("the two SHIPPED copies disagree: %s is %d bytes, %s is %d bytes. Consumers install one and "+
			"the controller image embeds the other, so this is a real divergence. Regenerate (see "+
			"apis/generate.go) and copy the result over BOTH.", crdHelm, len(data[crdHelm]), crdOasgen, len(data[crdOasgen]))
	}
	if !bytes.Equal(data[crdOasgen], data[crdFixture]) {
		t.Errorf("the rest-dynamic-controller FIXTURE has drifted from the shipped CRD: %s is %d bytes, %s is %d "+
			"bytes. Its tests run against a schema the product no longer ships. Refresh it with `go generate` "+
			"in go/oasgen-provider/apis -- or, if it is meant to be pinned, remove it from this ledger (see the "+
			"comment above the constants).", crdFixture, len(data[crdFixture]), crdOasgen, len(data[crdOasgen]))
	}

	for _, p := range want {
		got, w := len(data[p]), wantCRDBytes[p]
		if got != w {
			t.Errorf(`%s is %d bytes; the ledger says %d (%+d).

If it GREW: that may be fine, but read it as a decision rather than a side effect. Kubebuilder copies every
Go comment into the CRD verbatim, so a longer description costs bytes in every install. Check the limits in
this file's header comment (the 256 KiB annotation cap is the one that bites first, for client-side
kubectl apply), keep TestGeneratedCRDIsWithinCELCostBudget passing, then set its wantCRDBytes entry to %d in
the same commit.

If it SHRANK: something stopped being emitted. Confirm that is intended -- a field, rule or description
disappearing from the CRD is the direction nothing else notices -- then set the entry to %d.`,
				p, got, w, got-w, got, got)
		}
	}
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
