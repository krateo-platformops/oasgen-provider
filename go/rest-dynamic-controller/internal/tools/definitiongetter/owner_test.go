package getter

import (
	"context"
	"errors"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/scheme"
	k8stesting "k8s.io/client-go/testing"
)

// Issue 1380. THE FIXTURES REPRODUCE THE MEASURED SCENARIO: a stranger's definition in namespace
// `alpha-second` and the owner's in `krateo-system`, which is the pair a consumer measured on a live
// cluster. The stranger is always inserted FIRST, so a resolver that takes the first match picks it
// deterministically and these tests fail on the pre-fix code rather than depending on how the fake
// orders a List.

var testGVR = schema.GroupVersionResource{Group: "test.io", Version: "v1", Resource: "testresources"}

func nsDef(namespace, name, kind, group, oasPath string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "ogen.krateo.io/v1alpha1",
		"kind":       "RestDefinition",
		"metadata":   map[string]interface{}{"namespace": namespace, "name": name},
		"spec": map[string]interface{}{
			"resourceGroup": group,
			"oasPath":       oasPath,
			"resource": map[string]interface{}{
				"kind":             kind,
				"verbsDescription": []interface{}{map[string]interface{}{"action": "get"}},
			},
		},
	}}
}

// generatedCRD is the authority the fix reads. owner "" means a CRD that records none, which is what a CRD
// generated before the provider stamped ownership looks like.
func generatedCRD(owner string) *unstructured.Unstructured {
	meta := map[string]interface{}{"name": testGVR.Resource + "." + testGVR.Group}
	if owner != "" {
		meta["annotations"] = map[string]interface{}{crdOwnerAnnotation: owner}
	}
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "apiextensions.k8s.io/v1",
		"kind":       "CustomResourceDefinition",
		"metadata":   meta,
	}}
}

func ownerGetter(objs ...runtime.Object) (*dynamicGetter, *fake.FakeDynamicClient) {
	client := fake.NewSimpleDynamicClientWithCustomListKinds(scheme.Scheme, map[schema.GroupVersionResource]string{
		{Group: "ogen.krateo.io", Version: "v1alpha1", Resource: "restdefinitions"}:           "RestDefinitionList",
		{Group: "apiextensions.k8s.io", Version: "v1", Resource: "customresourcedefinitions"}: "CustomResourceDefinitionList",
	}, objs...)
	return &dynamicGetter{dynamicClient: client, pluralizer: fixedPluralizer{}}, client
}

func acceptTestResource(item *unstructured.Unstructured) bool {
	kind, _, _ := unstructured.NestedString(item.Object, "spec", "resource", "kind")
	group, _, _ := unstructured.NestedString(item.Object, "spec", "resourceGroup")
	return kind == "TestResource" && group == "test.io"
}

// THE CENTRAL CASE. Pre-fix this returns the stranger's document; the whole defect is one line of
// consequence -- the controller then reads its OpenAPI document and server address out of a definition
// that this provider had already refused by name.
func TestChooseDefinitionPrefersTheCRDsRecordedOwner(t *testing.T) {
	g, _ := ownerGetter(
		nsDef("alpha-second", "stranger", "TestResource", "test.io", "configmap://alpha-second/stranger/doc.yaml"),
		nsDef("krateo-system", "owner", "TestResource", "test.io", "configmap://krateo-system/owner/doc.yaml"),
		generatedCRD("krateo-system/owner"),
	)

	item, err := g.chooseDefinition(context.Background(), testGVR, acceptTestResource)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := item.GetNamespace() + "/" + item.GetName(); got != "krateo-system/owner" {
		t.Fatalf("resolved %s, want the CRD's recorded owner krateo-system/owner", got)
	}
	oas, _, _ := unstructured.NestedString(item.Object, "spec", "oasPath")
	if strings.Contains(oas, "alpha-second") {
		t.Errorf("the document came from the stranger's namespace: %s", oas)
	}
}

// An owner that no longer declares the kind must FAIL, not fall back. Falling back is the defect itself,
// and it would be reached in exactly the situation an attacker can arrange.
func TestChooseDefinitionRefusesToFallBackWhenTheOwnerIsGone(t *testing.T) {
	g, _ := ownerGetter(
		nsDef("alpha-second", "stranger", "TestResource", "test.io", "configmap://alpha-second/stranger/doc.yaml"),
		generatedCRD("krateo-system/owner"), // the owner itself is absent
	)

	item, err := g.chooseDefinition(context.Background(), testGVR, acceptTestResource)
	if err == nil {
		t.Fatalf("resolved %s/%s instead of refusing", item.GetNamespace(), item.GetName())
	}
	if !errors.Is(err, ErrDefinitionNotFound) {
		t.Errorf("want ErrDefinitionNotFound, got %v", err)
	}
	if !strings.Contains(err.Error(), "krateo-system/owner") {
		t.Errorf("the message must name the owner it looked for: %v", err)
	}
}

// No recorded owner and several candidates: refuse and name them. Picking one IS the bug, and the pick
// would follow namespace order, which the author of the duplicate chooses.
func TestChooseDefinitionRefusesAnAmbiguityWhenNoOwnerIsRecorded(t *testing.T) {
	g, _ := ownerGetter(
		nsDef("alpha-second", "stranger", "TestResource", "test.io", "configmap://alpha-second/stranger/doc.yaml"),
		nsDef("krateo-system", "owner", "TestResource", "test.io", "configmap://krateo-system/owner/doc.yaml"),
		generatedCRD(""),
	)

	_, err := g.chooseDefinition(context.Background(), testGVR, acceptTestResource)
	if err == nil {
		t.Fatal("two definitions and no recorded owner must be refused, not resolved by ordering")
	}
	for _, want := range []string{"alpha-second/stranger", "krateo-system/owner", "refusing to choose"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("message lacks %q: %v", want, err)
		}
	}
}

// THE CONTROL FOR THE TEST ABOVE: one definition and no recorded owner is the overwhelmingly common case
// and must be completely unaffected. Without this, "refuse an ambiguity" could have been implemented as
// "refuse whenever no owner is recorded" and every single-definition cluster would have stopped.
func TestChooseDefinitionIsUnchangedForASingleDefinitionWithNoOwner(t *testing.T) {
	g, _ := ownerGetter(
		nsDef("krateo-system", "only", "TestResource", "test.io", "configmap://krateo-system/only/doc.yaml"),
		generatedCRD(""),
	)

	item, err := g.chooseDefinition(context.Background(), testGVR, acceptTestResource)
	if err != nil {
		t.Fatalf("a single definition must still resolve with no owner recorded: %v", err)
	}
	if item.GetName() != "only" {
		t.Errorf("resolved %q", item.GetName())
	}
}

// A FAILED CRD READ IS NOT "UNOWNED". Without this the fix silently reopens on any API error -- a
// Forbidden from a tightened ClusterRole would put resolution straight back on the ordering-dependent
// path, with nothing anywhere to say so.
func TestChooseDefinitionFailsWhenTheOwnerCannotBeRead(t *testing.T) {
	g, client := ownerGetter(
		nsDef("alpha-second", "stranger", "TestResource", "test.io", "configmap://alpha-second/stranger/doc.yaml"),
		nsDef("krateo-system", "owner", "TestResource", "test.io", "configmap://krateo-system/owner/doc.yaml"),
	)
	client.PrependReactor("get", "customresourcedefinitions",
		func(action k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, errors.New("forbidden: clusterrole does not grant get on customresourcedefinitions")
		})

	if item, err := g.chooseDefinition(context.Background(), testGVR, acceptTestResource); err == nil {
		t.Fatalf("an unreadable owner must not resolve; got %s/%s", item.GetNamespace(), item.GetName())
	} else if !strings.Contains(err.Error(), "which RestDefinition owns it") {
		t.Errorf("error should say what it was reading: %v", err)
	}
}

// A present but malformed annotation must be an error, not an absence: a typo must not downgrade this to
// the vulnerable path while the CRD visibly claims an owner.
func TestChooseDefinitionRejectsAMalformedOwnerAnnotation(t *testing.T) {
	g, _ := ownerGetter(
		nsDef("krateo-system", "owner", "TestResource", "test.io", "configmap://krateo-system/owner/doc.yaml"),
		generatedCRD("krateo-system"), // no slash
	)

	if _, err := g.chooseDefinition(context.Background(), testGVR, acceptTestResource); err == nil {
		t.Fatal("a malformed owner annotation must be refused")
	} else if !strings.Contains(err.Error(), "namespace/name form") {
		t.Errorf("unexpected error: %v", err)
	}
}

// The annotation is a contract carried by a string across a module boundary, so it cannot be compared with
// the constant oasgen-provider writes. Each side pins the literal instead; a rename on either side fails
// its own test rather than silently resolving nothing on a live cluster.
func TestCRDOwnerAnnotationLiteral(t *testing.T) {
	if crdOwnerAnnotation != "krateo.io/owned-by-restdefinition" {
		t.Errorf("annotation = %q; oasgen-provider writes krateo.io/owned-by-restdefinition (internal/tools/crd/apply.go)", crdOwnerAnnotation)
	}
}

// A CONSUMER PATH, not just the policy: declaredVerbsFor decides which verbs a management policy may use,
// so a substituted definition decided that too. This proves the policy is actually wired into one of the
// three paths rather than merely existing.
func TestDeclaredVerbsHonoursTheRecordedOwner(t *testing.T) {
	strangerDef := nsDef("alpha-second", "stranger", "TestResource", "test.io", "/x")
	unstructured.SetNestedSlice(strangerDef.Object, []interface{}{
		map[string]interface{}{"action": "get"},
		map[string]interface{}{"action": "create"},
		map[string]interface{}{"action": "delete"},
	}, "spec", "resource", "verbsDescription")

	ownerDef := nsDef("krateo-system", "owner", "TestResource", "test.io", "/x")
	unstructured.SetNestedSlice(ownerDef.Object, []interface{}{
		map[string]interface{}{"action": "get"},
	}, "spec", "resource", "verbsDescription")

	g, _ := ownerGetter(strangerDef, ownerDef, generatedCRD("krateo-system/owner"))

	verbs, err := g.declaredVerbsFor(context.Background(), testGVR)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// The owner declares ONLY get. Reading the stranger's definition would report create and delete as
	// declared, which is a management policy decision made by someone else's object.
	if len(verbs) != 1 {
		t.Fatalf("got %d verbs %v, want only the owner's single declared verb", len(verbs), verbs)
	}
}
