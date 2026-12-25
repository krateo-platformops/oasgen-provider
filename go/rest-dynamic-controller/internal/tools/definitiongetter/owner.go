package getter

import (
	"context"
	"fmt"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// WHICH RestDefinition GOVERNS A GENERATED KIND (issue 1380).
//
// Resolution used to list every RestDefinition in the cluster, match on kind and group, and take the
// FIRST match. A List is returned in namespace-then-name order, so when two definitions declared the same
// kind, the one in the alphabetically earlier namespace won -- INCLUDING a definition that this provider
// had already refused by name for not owning the CRD. Measured twice on a live cluster by a consumer: a
// second copy in namespace `alpha-second` took over the controller of the copy in `krateo-system`, which
// then resolved its OpenAPI document and its server address out of the stranger's definition while
// continuing to send its own credential.
//
// Three call sites shared that shape, so the substituted definition also decided which verbs were
// declared and whether absence was authoritative.
//
// The endpoint host policy does not catch this, and it is worth knowing why before anyone proposes it as
// the fix: the permitted host set is built from the operator's allowlist PLUS the hosts named in the
// OpenAPI document (clienttools.go, hostpolicy.Parse), and that document is fetched from the definition
// that was chosen here. The check and the thing it checks come from the same input, so it cannot fire. It
// remains a real control against path relocation inside a legitimate document (#379).
//
// THE AUTHORITY IS THE CRD, not an ordering and not this controller's own guess. oasgen-provider stamps
// the owning RestDefinition on every generated CRD and enforces it on apply AND on delete, so reading it
// here makes the three resolution paths agree with the two the provider already enforces.

// crdOwnerAnnotation is written by oasgen-provider (internal/tools/crd/apply.go). The literal is
// DUPLICATED rather than imported because that package is internal to the other module, so this is a
// contract carried by a string in two repoless places. Both sides pin the literal in a test of their own;
// an equality test between them is impossible across the module boundary, which is exactly why each side
// asserts the spelling rather than the other's constant.
const crdOwnerAnnotation = "krateo.io/owned-by-restdefinition"

var crdGVR = schema.GroupVersionResource{
	Group:    "apiextensions.k8s.io",
	Version:  "v1",
	Resource: "customresourcedefinitions",
}

// definitionRef is the namespace/name of a RestDefinition.
type definitionRef struct{ Namespace, Name string }

func (r definitionRef) String() string { return r.Namespace + "/" + r.Name }

func (r definitionRef) matches(item *unstructured.Unstructured) bool {
	return item.GetNamespace() == r.Namespace && item.GetName() == r.Name
}

// owningDefinition reads the generated CRD and returns the RestDefinition it records as its owner.
//
// A FAILED READ IS NOT "UNOWNED". Returning "no owner" on an API error would silently reopen the very
// ordering dependence this exists to close, on any transient failure, with nothing in the status to say
// so. The one tolerated absence is a CRD that records no owner at all, which is a CRD generated before
// the provider stamped it; that case is handled by the caller, and never by picking a definition out of
// several.
func (g *dynamicGetter) owningDefinition(ctx context.Context, gvr schema.GroupVersionResource) (definitionRef, bool, error) {
	crdName := gvr.Resource + "." + gvr.Group
	crd, err := g.dynamicClient.Resource(crdGVR).Get(ctx, crdName, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			// No CRD means no instances of the kind can exist, so this is not a state a reconcile reaches
			// through the normal path. Treated as "nothing recorded" rather than an error, because the
			// caller's no-owner branch refuses an ambiguity anyway.
			return definitionRef{}, false, nil
		}
		return definitionRef{}, false, fmt.Errorf(
			"reading the generated CRD %q to learn which RestDefinition owns it: %w", crdName, err)
	}

	raw, ok := crd.GetAnnotations()[crdOwnerAnnotation]
	if !ok || raw == "" {
		return definitionRef{}, false, nil
	}

	// A PRESENT BUT UNPARSEABLE VALUE IS AN ERROR, not an absence. Collapsing the two would mean a typo in
	// the annotation downgrades this to the ordering-dependent path while the CRD visibly claims an owner.
	ns, name, found := strings.Cut(raw, "/")
	if !found || ns == "" || name == "" {
		return definitionRef{}, false, fmt.Errorf(
			"the generated CRD %q records its owner as %q, which is not in namespace/name form", crdName, raw)
	}
	return definitionRef{Namespace: ns, Name: name}, true, nil
}

// chooseDefinition returns the single RestDefinition that governs gvr, out of those the caller's own
// predicate accepts.
//
// The three resolution paths differ in what they accept -- one matches the instance's Kind, the others
// pluralize the declared kind and compare resources -- but they must not differ in WHICH of several
// accepted definitions they then use. That choice is here, once.
func (g *dynamicGetter) chooseDefinition(
	ctx context.Context,
	gvr schema.GroupVersionResource,
	accept func(item *unstructured.Unstructured) bool,
) (*unstructured.Unstructured, error) {
	owner, hasOwner, err := g.owningDefinition(ctx, gvr)
	if err != nil {
		return nil, err
	}

	all, err := g.dynamicClient.Resource(schema.GroupVersionResource{
		Group: "ogen.krateo.io", Version: "v1alpha1", Resource: "restdefinitions",
	}).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("listing RestDefinitions to resolve %v: %w", gvr, err)
	}

	var candidates []*unstructured.Unstructured
	for i := range all.Items {
		item := &all.Items[i]
		if !accept(item) {
			continue
		}
		if hasOwner {
			// Ordering is now irrelevant: either the owner is among the candidates or resolution fails.
			if owner.matches(item) {
				return item, nil
			}
			continue
		}
		candidates = append(candidates, item)
	}

	if hasOwner {
		// The CRD names an owner and that definition is gone or no longer declares this kind. Failing is
		// the only safe answer: the alternative is to fall back to whichever other definition declares the
		// kind, which is the defect. A replacement that legitimately takes the kind over is stamped onto
		// the CRD by the provider when it adopts it, so this state resolves itself once that happens.
		return nil, fmt.Errorf("%w: the generated CRD for %v records RestDefinition %s as its owner, and no "+
			"RestDefinition of that name declares this kind", ErrDefinitionNotFound, gvr, owner)
	}

	switch len(candidates) {
	case 0:
		return nil, fmt.Errorf("%w for %v", ErrDefinitionNotFound, gvr)
	case 1:
		// Unambiguous, so no ordering can be depended on and nothing changes for the overwhelmingly common
		// single-definition case.
		return candidates[0], nil
	default:
		// SEVERAL definitions declare this kind and the CRD records no owner, which is only possible for a
		// CRD generated before the provider stamped ownership. REFUSING IS DELIBERATE: picking one is how
		// this bug worked, and the pick would be the alphabetically first namespace -- the attacker's
		// choice, not the operator's. The resource goes not-ready with both names rather than quietly
		// obeying a stranger.
		names := make([]string, 0, len(candidates))
		for _, c := range candidates {
			names = append(names, c.GetNamespace()+"/"+c.GetName())
		}
		return nil, fmt.Errorf("the generated CRD for %v records no owning RestDefinition and %d "+
			"RestDefinitions declare this kind (%s); refusing to choose between them",
			gvr, len(candidates), strings.Join(names, ", "))
	}
}
