package getter

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/krateo-platformops/plumbing/managementpolicy"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// DeclaredVerbsOf maps what a RestDefinition declares onto the runtime's managementpolicy verbs, for the
// unstructured-runtime VerbDeclarer interface (#1012).
//
//	get, findby, list   -> Observe    (implied by the runtime regardless, so it carries no information)
//	create, dispatch    -> Create     (load-bearing)
//	update              -> Update     (load-bearing)
//	delete              -> Delete     (load-bearing)
//
// A kind that delegates a write to a RESTAction (createApiRef / updateApiRef / deleteApiRef) declares that
// verb as well: it performs the write without an OAS verb for it, and withholding it here would turn a
// working kind into "UpdateNotDeclared". observeApiRef contributes Observe.
//
// WHY THESE ROWS ARE NOT DEAD WEIGHT (they are absent from the issue's four-row table): handler.Update calls
// cs.For(update) BEFORE it checks UpdateApiRef, and clientSet.oasPathFor falls back to the definition-level
// c.info.URL when no verb names an oasPath. So for a kind with an updateApiRef and no update verb the client
// builds, Update reaches the UpdateApiRef branch, and the kind works today. Dropping the row would make the
// runtime withhold Update (Ready=True/UpdateNotDeclared) from a kind that updates. Same for create and
// delete. Tests: TestAKindWithAnUpdateApiRefAndNoUpdateVerbStillHasUpdateCalled (end to end) and the
// *ApiRef rows of TestDeclaredVerbsOfMapsEachAction.
//
// POPULATION. Scope this claim carefully: the measurement behind it covered CHART TEMPLATES, and in at
// least one consumer fleet the RestDefinitions are not shipped through the chart at all. Measured at a
// named ref by that fleet: updateApiRef 1 and deleteApiRef 1, both on one kind, living outside its chart
// and present since that repository's first commit. A broad predicate (any *ApiRef at any depth) and a
// narrow one (only where the verb is absent from verbsDescription) returned the same counts.
//
// So these rows are EXERCISED and LOAD-BEARING for a live consumer, not defensive. An earlier version of
// this comment read "0 times across both consumer charts" -- true for chart templates -- and concluded
// "unexercised by any real definition today", which the measurement could not support. Dropping these
// rows would make the runtime withhold Update and Delete from a kind that performs both.
//
// The plain delete mapping has its own population: one fleet has exactly two kinds that declare no
// delete verb.
//
// THE THREE ANSWERS THE RUNTIME DISTINGUISHES, and which this returns:
//
//   - (nil, nil): the resource declares no action and no RESTAction at all, so there is no verb
//     information to give, and the runtime lets the policy alone decide, as before the interface existed.
//   - (non-nil, nil): the declared set. It always contains Observe, so "declares nothing" -- the strong
//     statement -- is never produced from a definition that exists.
//   - (nil, error): an action this mapping does not know. A definition RDC cannot read completely is not
//     read as declaring less than it does: the runtime acts on nothing for a pass rather than withholding
//     a verb the author declared.
func DeclaredVerbsOf(r Resource) ([]managementpolicy.Verb, error) {
	var create, update, del, any bool
	for _, v := range r.VerbsDescription {
		switch strings.ToLower(strings.TrimSpace(v.Action)) {
		case "get", "findby", "list":
		case "create", "dispatch":
			create = true
		case "update":
			update = true
		case "delete":
			del = true
		default:
			return nil, fmt.Errorf("verbsDescription declares the action %q, which the declared-verb mapping does not know; "+
				"refusing to guess which verbs the definition declares", v.Action)
		}
		any = true
	}
	if r.ObserveApiRef != nil {
		any = true
	}
	if r.CreateApiRef != nil {
		create, any = true, true
	}
	if r.UpdateApiRef != nil {
		update, any = true, true
	}
	if r.DeleteApiRef != nil {
		del, any = true, true
	}
	if !any {
		return nil, nil
	}
	out := []managementpolicy.Verb{managementpolicy.Observe}
	if create {
		out = append(out, managementpolicy.Create)
	}
	if update {
		out = append(out, managementpolicy.Update)
	}
	if del {
		out = append(out, managementpolicy.Delete)
	}
	return out, nil
}

// verbsDeclarer is the optional capability DeclaredVerbs needs. Like absenceDeclarer it is NOT on Getter,
// so the many Getter fakes keep compiling; a Getter without it gives no verb information.
type verbsDeclarer interface {
	declaredVerbsFor(ctx context.Context, gvr schema.GroupVersionResource) ([]managementpolicy.Verb, error)
}

// DeclaredVerbs reads the RestDefinition for the ONE kind this process serves and returns its declared
// verbs, to be handed to the handler at startup.
//
// It is read ONCE and held, never per pass: the runtime asks DeclaredVerbs on every pass, before its
// rate-limit gate, so a network read there would be one API call per reconcile per object that the limiter
// cannot protect against. One process serves one kind, so the set is a process-lifetime constant.
//
// LIMIT, stated so it is not a surprise: a RestDefinition edited while the controller runs is not seen
// until it restarts -- the same limit the create-recovery grace window records. The handler reads the rest
// of the definition itself on every reconcile; this set is the one thing fixed at startup.
//
// No definition for the kind is (nil, nil): the handler reports a missing definition on its own at
// reconcile, and nil is today's behaviour. A failure to LIST definitions, or a definition that cannot be
// read completely, is an error: nil there would let the policy alone authorise a verb the API may not
// declare.
func DeclaredVerbs(ctx context.Context, g Getter, gvr schema.GroupVersionResource) ([]managementpolicy.Verb, error) {
	d, ok := g.(verbsDeclarer)
	if !ok {
		return nil, nil
	}
	return d.declaredVerbsFor(ctx, gvr)
}

func (g *dynamicGetter) declaredVerbsFor(ctx context.Context, gvr schema.GroupVersionResource) ([]managementpolicy.Verb, error) {
	all, err := g.dynamicClient.Resource(schema.GroupVersionResource{
		Group: "ogen.krateo.io", Version: "v1alpha1", Resource: "restdefinitions",
	}).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("listing RestDefinitions to read the declared verbs for %v: %w", gvr, err)
	}
	for _, item := range all.Items {
		group, _, _ := unstructured.NestedString(item.Object, "spec", "resourceGroup")
		kind, _, _ := unstructured.NestedString(item.Object, "spec", "resource", "kind")
		if group != gvr.Group || kind == "" {
			continue
		}
		got, err := g.pluralizer.GVKtoGVR(schema.GroupVersionKind{Group: gvr.Group, Version: gvr.Version, Kind: kind})
		if err != nil || got.Resource != gvr.Resource {
			continue
		}
		raw, found, err := unstructured.NestedMap(item.Object, "spec", "resource")
		if err != nil || !found {
			return nil, fmt.Errorf("reading spec.resource of %q to learn its declared verbs: found=%v: %v", item.GetName(), found, err)
		}
		b, err := json.Marshal(raw)
		if err != nil {
			return nil, err
		}
		var res Resource
		if err := json.Unmarshal(b, &res); err != nil {
			return nil, fmt.Errorf("decoding spec.resource of %q to learn its declared verbs: %w", item.GetName(), err)
		}
		verbs, err := DeclaredVerbsOf(res)
		if err != nil {
			return nil, fmt.Errorf("RestDefinition %q: %w", item.GetName(), err)
		}
		return verbs, nil
	}
	return nil, nil
}
