package deploy

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
)

// maxLabelValueLength is Kubernetes' limit for a label VALUE. Object names allow 253, which is why a name
// derived from a RestDefinition can be legal while a label carrying the same string is not.
const maxLabelValueLength = 63

// labelValueHashLength is how much of the full value's digest is appended when shortening. Ten hex
// characters make an accidental collision between two real definition names implausible while leaving most
// of the readable prefix in place.
const labelValueHashLength = 10

// SafeLabelValue returns v unchanged when Kubernetes would accept it as a label value, and otherwise a
// shortened form that is still accepted and that stays DISTINCT for distinct inputs.
//
// It exists because issue 1420: the resolver digest-key Secret was labelled with the generated controller's
// full name, "<restdefinition>-controller". That is a legal object name at any length up to 253 and an
// illegal label value past 63, so every definition whose name exceeded 52 characters failed to deploy -- the
// Secret write was refused, and because the Secret is created BEFORE the Deployment that names it, the
// controller was never updated and went on running its previous image.
//
// Two properties matter beyond the length, and plain truncation has neither:
//
//   - DISTINCTNESS. Two definition names that agree up to the cut must not collapse to one value. The digest
//     is taken over the WHOLE input, so names differing only after the cut still differ here.
//   - A VALID LAST CHARACTER. A label value must begin and end alphanumeric. Truncating "<name>-controller"
//     at exactly 63 bytes lands on the "-" when the definition name is 62 characters long, which yields a
//     value Kubernetes refuses for a reason that has nothing to do with length. The prefix is therefore
//     trimmed of trailing separators, and the digest it is joined to always ends alphanumeric.
//
// The returned value is NOT reversible and must never be used to look an object up: the digest-key Secret is
// addressed by name. It is for grouping and display only.
func SafeLabelValue(v string) string {
	if len(validation.IsValidLabelValue(v)) == 0 {
		return v
	}

	sum := sha256.Sum256([]byte(v))
	suffix := hex.EncodeToString(sum[:])[:labelValueHashLength]

	keep := maxLabelValueLength - len(suffix) - 1 // room for the joining "-"
	if keep > len(v) {
		keep = len(v)
	}
	if keep < 0 {
		keep = 0
	}

	prefix := strings.TrimRight(v[:keep], "-._")
	if prefix == "" {
		// Nothing usable survived, e.g. a value that opens with separators. The digest alone is valid.
		return suffix
	}
	return prefix + "-" + suffix
}

// digestKeySecretLabels are the labels put on the resolver digest-key Secret. Every value derived from a
// name the user chose goes through SafeLabelValue; the constants do not need it.
//
// This is a function rather than an inline map so that a test can assert what the Secret will carry without
// standing up a Deploy. Issue 1420 shipped because the map was inline and nothing checked it.
func digestKeySecretLabels(controllerName, resource, version string) map[string]string {
	return map[string]string{
		"app.kubernetes.io/name":       SafeLabelValue(controllerName),
		"app.kubernetes.io/instance":   SafeLabelValue(resource),
		"app.kubernetes.io/version":    SafeLabelValue(version),
		"app.kubernetes.io/component":  "controller",
		"app.kubernetes.io/part-of":    "krateo",
		"app.kubernetes.io/managed-by": "krateo",
	}
}
