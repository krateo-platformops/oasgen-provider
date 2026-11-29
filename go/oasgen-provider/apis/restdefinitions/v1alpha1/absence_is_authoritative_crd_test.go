package v1alpha1

import (
	"os"
	"regexp"
	"testing"

	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

// TestAbsenceIsAuthoritativeIsInBothShippedCRDCopies reads the generated schema, not the Go markers: a
// marker with a typo still generates SOMETHING, and the copy users install is the helm chart's, which
// is a different file from crds/ (the drift guard compares them, but only in CI).
func TestAbsenceIsAuthoritativeIsInBothShippedCRDCopies(t *testing.T) {
	for _, path := range []string{
		generatedCRDPath,
		"../../../../../helm/oasgen-provider-crds/templates/ogen.krateo.io_restdefinitions.yaml",
	} {
		t.Run(path, func(t *testing.T) {
			raw, err := os.ReadFile(path)
			require.NoError(t, err)
			var crd map[string]any
			require.NoError(t, yaml.Unmarshal(raw, &crd))

			var resource map[string]any
			for _, v := range crd["spec"].(map[string]any)["versions"].([]any) {
				vm := v.(map[string]any)
				if vm["name"] != Version {
					continue
				}
				node := vm["schema"].(map[string]any)["openAPIV3Schema"].(map[string]any)
				for _, step := range []string{"spec", "resource"} {
					node = node["properties"].(map[string]any)[step].(map[string]any)
				}
				resource = node
			}
			require.NotNil(t, resource, "spec.resource not found")

			// Optional: absent by default is the compatibility guarantee.
			for _, r := range resource["required"].([]any) {
				require.NotEqual(t, "absenceIsAuthoritative", r, "the block must be optional")
			}

			block, ok := resource["properties"].(map[string]any)["absenceIsAuthoritative"].(map[string]any)
			require.True(t, ok, "absenceIsAuthoritative missing from this copy of the CRD")
			require.Equal(t, []any{"matchFieldsAreImmutable"}, block["required"])

			props := block["properties"].(map[string]any)
			after := props["after"].(map[string]any)
			require.Equal(t, "string", after["type"])
			re := regexp.MustCompile(after["pattern"].(string))
			for _, ok := range []string{"30m", "90s", "1h30m", "2m", "500ms"} {
				require.True(t, re.MatchString(ok), "%q should be accepted", ok)
			}
			for _, bad := range []string{"", "30", "m", "30 m", "soon", "-5m"} {
				require.False(t, re.MatchString(bad), "%q should be rejected", bad)
			}

			immutable := props["matchFieldsAreImmutable"].(map[string]any)
			require.Equal(t, []any{true}, immutable["enum"], "false must be inadmissible")

			// lookupIsComplete: optional (the block's only required key stays matchFieldsAreImmutable,
			// asserted above) and true-only.
			complete, ok := props["lookupIsComplete"].(map[string]any)
			require.True(t, ok, "lookupIsComplete missing from this copy of the CRD")
			require.Equal(t, []any{true}, complete["enum"], "lookupIsComplete: false must be inadmissible")
		})
	}
}
