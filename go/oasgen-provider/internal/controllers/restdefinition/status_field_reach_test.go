//go:build unit

package restdefinition

import (
	"context"
	"os"
	"strings"
	"testing"

	definitionv1alpha1 "github.com/krateo-platformops/oasgen-provider/apis/restdefinitions/v1alpha1"
	"github.com/krateo-platformops/oasgen-provider/internal/tools/oas2jsonschema"
	"github.com/krateo-platformops/oasgen-provider/internal/tools/render"
	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/tools/record"
)

// warnFragment is the emitted message text (the Event reason is SchemaWarnings), verified in
// internal/tools/oas2jsonschema/status_builder.go.
const warnFragment = "status field '%s' not found in response, defaulting to string"

// reachObservation is what one render of one declared status field produced, read from the two places
// a consumer can see it: the Event the controller emitted, and the CRD it generated.
type reachObservation struct {
	// events are the SchemaWarnings Event notes, as the recorder received them (reason + message).
	events []string
	// prop is the rendered status property for the declared key's first path segment, nil if absent.
	prop *apiextensionsv1.JSONSchemaProps
}

// renderStatusFieldArm renders one kind that reads response path `path` and declares `key` as an
// additional status field, all against the one synthetic document.
//
// The assertion target is the EMITTED Event (reason SchemaWarnings plus its message), not an internal
// GenerationCode: the codes appear in no Event and no log line, so a test keyed on one passes or fails
// without saying anything about what an operator sees.
func renderStatusFieldArm(t *testing.T, kind, path, key string) reachObservation {
	t.Helper()
	oasText, err := os.ReadFile("testdata/statusfieldreach/oas.yaml")
	require.NoError(t, err)
	doc, err := oas2jsonschema.NewLibOASParser().Parse(oasText)
	require.NoError(t, err)
	docs := oas2jsonschema.NewDocumentSet(doc)
	e := externalForWarningTest(t)
	cr := &definitionv1alpha1.RestDefinition{
		ObjectMeta: metav1.ObjectMeta{Name: strings.ToLower(kind), Namespace: "demo"},
		Spec: definitionv1alpha1.RestDefinitionSpec{
			ResourceGroup: "reach.ogen.krateo.io",
			Resource: definitionv1alpha1.Resource{
				Kind:                   kind,
				Identifiers:            []string{"id"},
				AdditionalStatusFields: []string{key},
				VerbsDescription:       []definitionv1alpha1.VerbsDescription{{Action: "get", Method: "GET", Path: path}},
			},
		},
	}
	require.NoError(t, e.generateAndApplyCRDs(context.Background(), cr, render.TargetGVK(cr, docs.Default()), docs, false))

	var out reachObservation
	rec := e.rec.(*record.FakeRecorder)
drain:
	for {
		select {
		case ev := <-rec.Events:
			// FakeRecorder renders "<type> <reason> <message>".
			if strings.HasPrefix(ev, "Warning SchemaWarnings ") {
				out.events = append(out.events, ev)
			}
		default:
			break drain
		}
	}

	var crds apiextensionsv1.CustomResourceDefinitionList
	require.NoError(t, e.kube.List(context.Background(), &crds))
	var found bool
	for _, c := range crds.Items {
		if c.Spec.Names.Kind != kind {
			continue
		}
		for _, v := range c.Spec.Versions {
			status := v.Schema.OpenAPIV3Schema.Properties["status"]
			// A control that the status schema was read at all: the identifier is rendered in every arm.
			_, hasID := status.Properties["id"]
			require.True(t, hasID, "setup control: the identifier must render, or an absent key means nothing")
			if p, ok := status.Properties[strings.Split(key, ".")[0]]; ok {
				out.prop = &p
			}
			found = true
		}
	}
	require.True(t, found, "setup control: the generated CRD for %s was not found", kind)
	return out
}

// TestStatusFieldReachabilityThreeArms records, for a declared status field, whether the render WARNS and
// whether the rendered status schema DECLARES the property. The two can disagree, and the disagreement is
// the finding: a field that renders a property and never populates passes every static check.
//
// The arms are readable only as a set. The first is the positive control (a key declared nowhere must
// warn), the third the negative control (declared and $ref-reachable must not), and the second is the
// question: the key's definition exists in the document but is not $ref-reachable from the response
// schema the kind reads.
//
// MEASURED at this module (plumbing v1.129.0), not inherited from another run at another version:
//
//	arm  warns  property rendered
//	1    yes    yes, type string (the fallback)
//	2    yes    yes, type string (the fallback)
//	3    no     yes, typed from the response (object with child "login")
//
// So arms 1 and 2 are indistinguishable to the consumer on BOTH observables: the property is present
// either way, and only the Event says it is a placeholder. A reader of the CRD alone would see a declared
// field in all three arms.
func TestStatusFieldReachabilityThreeArms(t *testing.T) {
	warnFor := func(key string) string {
		return strings.Replace(warnFragment, "%s", key, 1)
	}

	t.Run("arm 1 control: key declared nowhere warns", func(t *testing.T) {
		o := renderStatusFieldArm(t, "Alpha", "/alphas/{id}", "absent_key")
		require.Len(t, o.events, 1, "events: %v", o.events)
		require.Contains(t, o.events[0], "Warning SchemaWarnings 1 schema warning(s)")
		require.Contains(t, o.events[0], warnFor("absent_key"))
		require.NotNil(t, o.prop, "the render still declares the property")
		require.Equal(t, "string", o.prop.Type, "as the fallback placeholder")
	})

	t.Run("arm 2 question: defined in the document, not $ref-reachable, warns", func(t *testing.T) {
		// "region" is a real property of the Detail component, which this kind's response never refs.
		o := renderStatusFieldArm(t, "Beta", "/betas/{id}", "region")
		require.Len(t, o.events, 1, "events: %v", o.events)
		require.Contains(t, o.events[0], "Warning SchemaWarnings 1 schema warning(s)")
		require.Contains(t, o.events[0], warnFor("region"))
		require.NotNil(t, o.prop,
			"a property IS rendered although the response never carries it: only the Event distinguishes this "+
				"from a field that will populate")
		require.Equal(t, "string", o.prop.Type)
	})

	t.Run("arm 3 control: declared and reachable does not warn", func(t *testing.T) {
		o := renderStatusFieldArm(t, "Gamma", "/gammas/{id}", "owner.login")
		require.Empty(t, o.events, "a reachable key must not be reported: %v", o.events)
		require.NotNil(t, o.prop)
		require.Equal(t, "object", o.prop.Type, "typed from the response, not the fallback")
		login, ok := o.prop.Properties["login"]
		require.True(t, ok, "the child declared in the document renders under its parent")
		require.Equal(t, "string", login.Type)
	})
}
