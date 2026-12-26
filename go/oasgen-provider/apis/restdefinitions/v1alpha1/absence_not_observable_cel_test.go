//go:build unit || integration

package v1alpha1

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// verbSchema returns the schema of ONE verbsDescription entry in the SHIPPED CRD, so the per-verb rule is
// evaluated as the apiserver will enforce it.
func verbSchema(t *testing.T) map[string]any {
	t.Helper()
	node := resourceSchema(t)
	for _, step := range []string{"properties", "verbsDescription", "items"} {
		next, ok := node[step].(map[string]any)
		require.True(t, ok, "walking the CRD stopped at %q", step)
		node = next
	}
	return node
}

// novaQuotaVerbs is the shape issue 1370 was filed for: a get the kind needs for drift and update, an update,
// and a delete that declares absenceNotObservable. No absence signal anywhere.
func novaQuotaVerbs() []any {
	return []any{
		map[string]any{"action": "get", "method": "GET", "path": "/os-quota-sets/{tenant_id}"},
		map[string]any{"action": "update", "method": "PUT", "path": "/os-quota-sets/{tenant_id}"},
		map[string]any{"action": "delete", "method": "DELETE", "path": "/os-quota-sets/{tenant_id}", "absenceNotObservable": true},
	}
}

func quotaResource(verbs []any) map[string]any {
	return map[string]any{"kind": "ComputeQuota", "identifiers": []any{"tenant_id"}, "verbsDescription": verbs}
}

const contradictionMsg = "absenceNotObservable on the delete verb contradicts an absence signal"

func TestAbsenceNotObservableAdmission(t *testing.T) {
	resourceRules := rulesOf(t, resourceSchema(t))
	verbRules := rulesOf(t, verbSchema(t))

	// Arm 5: the Nova shape is ADMITTED. A get declared for drift is not an absence signal. Without this arm
	// someone will later "tighten" the refusal to key on the get verb and silently break the case the field
	// exists for.
	t.Run("a get for drift, an update and the field on delete, with no absence signal, is admitted", func(t *testing.T) {
		require.Empty(t, evalRules(t, resourceRules, quotaResource(novaQuotaVerbs())))
		for _, v := range novaQuotaVerbs() {
			require.Empty(t, evalRules(t, verbRules, v.(map[string]any)))
		}
	})

	// Arm 2: the field with notFoundBody on the get is REFUSED, and by this rule, whose message names both.
	t.Run("the field together with notFoundBody on the get is refused", func(t *testing.T) {
		verbs := novaQuotaVerbs()
		verbs[0].(map[string]any)["notFoundBody"] = map[string]any{"inline": ".quota_set == null"}
		msg := evalRules(t, resourceRules, quotaResource(verbs))
		require.Contains(t, msg, contradictionMsg, "refused by an unrelated rule, or admitted: %q", msg)
		require.Contains(t, msg, "absenceNotObservable")
		require.Contains(t, msg, "notFoundBody")
	})

	// Every other declared absence signal is refused the same way.
	for name, mutate := range map[string]func(map[string]any){
		"notFoundCodes on the get": func(r map[string]any) {
			r["verbsDescription"].([]any)[0].(map[string]any)["notFoundCodes"] = []any{400}
		},
		"a findby verb": func(r map[string]any) {
			r["verbsDescription"] = append(r["verbsDescription"].([]any),
				map[string]any{"action": "findby", "method": "GET", "path": "/os-quota-sets"})
		},
		"observeApiRef with notFoundExpr": func(r map[string]any) {
			r["observeApiRef"] = map[string]any{"name": "list", "namespace": "krateo-system", "notFoundExpr": ".status == null"}
		},
	} {
		t.Run("the field together with "+name+" is refused", func(t *testing.T) {
			r := quotaResource(novaQuotaVerbs())
			mutate(r)
			msg := evalRules(t, resourceRules, r)
			require.Contains(t, msg, contradictionMsg, "refused by an unrelated rule, or admitted: %q", msg)
		})
	}

	// SETUP CONTROL: the same absence signals WITHOUT the field are admitted, so the refusals above come from
	// the field and not from the signals alone.
	t.Run("an absence signal without the field is admitted, as before", func(t *testing.T) {
		verbs := novaQuotaVerbs()
		delete(verbs[2].(map[string]any), "absenceNotObservable")
		verbs[0].(map[string]any)["notFoundBody"] = map[string]any{"inline": ".quota_set == null"}
		require.Empty(t, evalRules(t, resourceRules, quotaResource(verbs)))
	})

	// The field belongs on the delete verb only.
	for _, action := range []string{"get", "create", "update", "findby"} {
		t.Run("the field on a "+action+" verb is refused", func(t *testing.T) {
			msg := evalRules(t, verbRules, map[string]any{"action": action, "method": "GET", "path": "/x", "absenceNotObservable": true})
			require.Contains(t, msg, "absenceNotObservable can only be set for 'delete' actions", "got %q", msg)
		})
	}
}
