package restdefinition

import (
	"context"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"strconv"
	"strings"
	"testing"
	"time"

	definitionv1alpha1 "github.com/krateo-platformops/oasgen-provider/apis/restdefinitions/v1alpha1"
	rtv1 "github.com/krateo-platformops/provider-runtime/apis/common/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// issue 1124: a condition an upstream step set on cr before a create-phase write was dropped, because
// applyTo took the condition list from the freshly read target and added only Creating.
// TestCreatedStatusCoversEveryStatusField enumerates FIELDS, so it could not see that. These tests are the
// condition-level equivalent: they go through the real write (persistStatusWithRetry + snapshot.applyTo)
// and assert by condition TYPE on what the SERVER holds afterwards.
//
// The fake client here is controller-runtime's, which BUMPS resourceVersion on a no-op Update; nothing in
// this file asserts on resourceVersion being unchanged.

// persistedConditions runs the create-phase write exactly as Create and Update do (snapshot taken from the
// caller's cr, applied through persistStatusWithRetry) and returns the conditions the SERVER holds
// afterwards, keyed by type.
func persistedConditions(t *testing.T, server, caller *definitionv1alpha1.RestDefinition) map[rtv1.ConditionType]rtv1.Condition {
	t.Helper()
	e := externalForStatusTest(t, server, interceptor.Funcs{})
	ctx := context.Background()
	require.NoError(t, e.persistStatusWithRetry(ctx, caller, snapshotStatus(caller).applyTo))

	stored := &definitionv1alpha1.RestDefinition{}
	require.NoError(t, e.kube.Get(ctx, client.ObjectKeyFromObject(server), stored))
	got := map[rtv1.ConditionType]rtv1.Condition{}
	for _, c := range stored.Status.Conditions {
		got[c.Type] = c
	}
	return got
}

func cond(typ string, status metav1.ConditionStatus, reason string, at time.Time) rtv1.Condition {
	return rtv1.Condition{Type: rtv1.ConditionType(typ), Status: status, Reason: rtv1.ConditionReason(reason), LastTransitionTime: metav1.NewTime(at)}
}

// The reproduction: a non-Creating condition set on cr upstream of the write must be on the server after.
func TestCreatePhaseWriteKeepsAConditionTheCallerSet(t *testing.T) {
	caller := restDefinitionForStatusTest()
	caller.SetConditions(statusFieldsConditionFor("ActionsVariableRepo", []string{"id"}, nil, nil))

	got := persistedConditions(t, restDefinitionForStatusTest(), caller)

	require.Contains(t, got, TypeStatusFieldsResolved,
		"a condition set on cr before the create-phase write was dropped (issue 1124)")
	assert.Equal(t, metav1.ConditionTrue, got[TypeStatusFieldsResolved].Status)
	// issue 1136: the MESSAGE is on the server too, not just on the in-memory object.
	assert.Contains(t, got[TypeStatusFieldsResolved].Message, "all 1 of 1 declared status field(s) resolved")
}

// The Creating arm: Creating is still set, as before.
func TestCreatePhaseWriteStillSetsCreating(t *testing.T) {
	caller := restDefinitionForStatusTest()
	got := persistedConditions(t, restDefinitionForStatusTest(), caller)
	require.Contains(t, got, rtv1.TypeReady)
	assert.Equal(t, rtv1.Creating().Reason, got[rtv1.TypeReady].Reason)
}

// The no-clobber arm: what the existing comment in applyTo protects. A condition on the SERVER copy that
// the caller does not have must survive, and so must one the caller holds only as a stale copy.
func TestCreatePhaseWriteDoesNotClobberAConcurrentWritersConditions(t *testing.T) {
	now := time.Now()
	server := restDefinitionForStatusTest()
	server.Status.Conditions = []rtv1.Condition{
		cond("SetByAnotherWriter", metav1.ConditionTrue, "Concurrent", now),
		// the server moved on after the caller read it: Synced is now True...
		cond("Synced", metav1.ConditionTrue, "ReconcileSuccess", now),
	}

	caller := restDefinitionForStatusTest()
	// ...while the caller still holds the older False it read at the top of the reconcile.
	caller.Status.Conditions = []rtv1.Condition{cond("Synced", metav1.ConditionFalse, "ReconcileError", now.Add(-time.Minute))}
	caller.SetConditions(statusFieldsConditionFor("ActionsVariableRepo", []string{"id"}, nil, nil))

	got := persistedConditions(t, server, caller)

	require.Contains(t, got, rtv1.ConditionType("SetByAnotherWriter"),
		"a condition only the server copy held must survive the write")
	require.Contains(t, got, rtv1.ConditionType("Synced"))
	assert.Equal(t, metav1.ConditionTrue, got["Synced"].Status,
		"the caller's STALE copy of a condition must not overwrite the server's newer one")
	assert.Contains(t, got, TypeStatusFieldsResolved, "and the caller's own new condition still arrives")
}

// applyTo's contract: idempotent. Applying the snapshot twice (once per write attempt, once to mirror onto
// the caller) must leave the same conditions as applying it once.
func TestCreatedStatusApplyToIsIdempotentOverConditions(t *testing.T) {
	cr := restDefinitionForStatusTest()
	cr.SetConditions(statusFieldsConditionFor("ActionsVariableRepo", []string{"id"}, nil, nil))
	st := snapshotStatus(cr)

	once := &definitionv1alpha1.RestDefinition{}
	st.applyTo(once)
	twice := &definitionv1alpha1.RestDefinition{}
	st.applyTo(twice)
	st.applyTo(twice)

	// LastTransitionTime is stamped from the clock by rtv1.Creating() on each call, so compare what the
	// condition SAYS, not when.
	type said struct {
		T rtv1.ConditionType
		S metav1.ConditionStatus
		R rtv1.ConditionReason
	}
	say := func(cs []rtv1.Condition) []said {
		var o []said
		for _, c := range cs {
			o = append(o, said{c.Type, c.Status, c.Reason})
		}
		return o
	}
	assert.Equal(t, say(once.Status.Conditions), say(twice.Status.Conditions))
	assert.Len(t, twice.Status.Conditions, 2, "StatusFieldsResolved and Ready, each exactly once")
}

// conditionTypesDeclaredByThePackage parses the package's non-test source for every constant of type
// rtv1.ConditionType, so a condition type added tomorrow is covered without anyone editing this test.
func conditionTypesDeclaredByThePackage(t *testing.T) map[string]rtv1.ConditionType {
	t.Helper()
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", func(fi fs.FileInfo) bool {
		return !strings.HasSuffix(fi.Name(), "_test.go")
	}, 0)
	require.NoError(t, err)

	out := map[string]rtv1.ConditionType{}
	for _, pkg := range pkgs {
		for _, f := range pkg.Files {
			for _, d := range f.Decls {
				gd, ok := d.(*ast.GenDecl)
				if !ok || gd.Tok != token.CONST {
					continue
				}
				for _, s := range gd.Specs {
					vs := s.(*ast.ValueSpec)
					sel, ok := vs.Type.(*ast.SelectorExpr)
					if !ok || sel.Sel.Name != "ConditionType" {
						continue
					}
					for i, n := range vs.Names {
						lit, ok := vs.Values[i].(*ast.BasicLit)
						require.True(t, ok, "condition type %s must be a string literal so this guard can read it", n.Name)
						v, err := strconv.Unquote(lit.Value)
						require.NoError(t, err)
						out[n.Name] = rtv1.ConditionType(v)
					}
				}
			}
		}
	}
	return out
}

// TestCreatePhaseWriteCoversEveryConditionTypeThePackageDeclares is the condition-level twin of
// TestCreatedStatusCoversEveryStatusField. It fails if a condition type this package declares, set on cr
// before the create-phase write, does not survive it -- the exact shape that shipped StatusFieldsResolved
// absent on 32 of 32 definitions.
func TestCreatePhaseWriteCoversEveryConditionTypeThePackageDeclares(t *testing.T) {
	declared := conditionTypesDeclaredByThePackage(t)

	// CONTROL: the enumeration found what is known to exist. A parser that inspects zero constants would
	// otherwise report "all covered".
	require.Equal(t, TypeStatusFieldsResolved, declared["TypeStatusFieldsResolved"])
	require.Equal(t, TypeExistenceAnswerable, declared["TypeExistenceAnswerable"])

	for name, typ := range declared {
		t.Run(name, func(t *testing.T) {
			caller := restDefinitionForStatusTest()
			caller.SetConditions(cond(string(typ), metav1.ConditionTrue, "SetUpstream", time.Now()))

			got := persistedConditions(t, restDefinitionForStatusTest(), caller)

			assert.Contains(t, got, typ,
				"a %s condition set on cr before the create-phase write did not survive it", typ)
		})
	}
}
