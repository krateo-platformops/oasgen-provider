package deploy

import (
	"context"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func secretScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatalf("adding corev1 to the scheme: %v", err)
	}
	return s
}

// name of exactly n characters, starting and ending alphanumeric so the NAME itself is always legal and only
// the label can be at fault.
func nameOfLength(n int) string {
	if n <= 1 {
		return strings.Repeat("a", n)
	}
	return "a" + strings.Repeat("b", n-2) + "c"
}

// TestSafeLabelValue_lengthBoundary walks the boundary issue 1420 turns on. The controller name is the
// definition name plus "-controller" (11 characters), so a 52-character definition is the longest whose
// label needs no shortening, and 53 is the first that does.
func TestSafeLabelValue_lengthBoundary(t *testing.T) {
	for _, defLen := range []int{1, 51, 52, 53, 62, 63, 64, 100, 231, 253} {
		controllerName := nameOfLength(defLen) + ControllerResourceSuffix
		got := SafeLabelValue(controllerName)

		if errs := validation.IsValidLabelValue(got); len(errs) != 0 {
			t.Errorf("definition length %d: produced an invalid label value %q: %v", defLen, got, errs)
		}
		if len(got) > maxLabelValueLength {
			t.Errorf("definition length %d: %d bytes, over the limit", defLen, len(got))
		}
		// Up to 52 the value must be untouched: these are the names deployed today and changing them
		// would be a gratuitous difference against every existing object.
		if defLen <= 52 && got != controllerName {
			t.Errorf("definition length %d: value was shortened though it fits: %q", defLen, got)
		}
		if defLen > 52 && got == controllerName {
			t.Errorf("definition length %d: value was NOT shortened though it cannot fit", defLen)
		}
	}
}

// TestSafeLabelValue_neverEndsInASeparator is the second defect in the same family, reported while reviewing
// 1420: a value cut at exactly 63 bytes can land on a "-" or ".", which Kubernetes refuses for a reason that
// has nothing to do with length. A definition name of 62 characters puts the "-" of "-controller" at byte 63.
func TestSafeLabelValue_neverEndsInASeparator(t *testing.T) {
	for _, defName := range []string{
		nameOfLength(62),                       // the "-" of "-controller" lands exactly on the cut
		strings.Repeat("a", 61) + "-" + "bbbb", // a dash of the user's own at the cut
		strings.Repeat("a", 62) + ".suffix",
	} {
		got := SafeLabelValue(defName + ControllerResourceSuffix)
		if strings.HasSuffix(got, "-") || strings.HasSuffix(got, ".") || strings.HasSuffix(got, "_") {
			t.Errorf("value ends in a separator: %q", got)
		}
		if errs := validation.IsValidLabelValue(got); len(errs) != 0 {
			t.Errorf("invalid label value %q: %v", got, errs)
		}
	}
}

// TestSafeLabelValue_distinctPastTheCut is PM's case: two names that differ only after the truncation point
// must not collapse onto one value. Plain truncation fails this and is why the fix hashes the whole input.
func TestSafeLabelValue_distinctPastTheCut(t *testing.T) {
	base := strings.Repeat("a", 80)
	first := SafeLabelValue(base + "one" + ControllerResourceSuffix)
	second := SafeLabelValue(base + "two" + ControllerResourceSuffix)

	if first == second {
		t.Fatalf("two names differing only past the cut produced one value: %q", first)
	}
	// A control on the test itself: identical inputs must still agree, or "distinct" would be trivially
	// satisfied by anything random.
	if SafeLabelValue(base+"one"+ControllerResourceSuffix) != first {
		t.Fatal("SafeLabelValue is not deterministic")
	}
}

// TestDigestKeySecretLabels_validAtEveryLength asserts the whole map, not just the one value that failed:
// issue 1420 shipped because an inline map was never checked at all.
func TestDigestKeySecretLabels_validAtEveryLength(t *testing.T) {
	for _, defLen := range []int{1, 52, 53, 62, 128, 253} {
		labels := digestKeySecretLabels(nameOfLength(defLen)+ControllerResourceSuffix, "widgets", "v1alpha1")
		for k, v := range labels {
			if errs := validation.IsValidLabelValue(v); len(errs) != 0 {
				t.Errorf("definition length %d: label %s=%q is invalid: %v", defLen, k, v, errs)
			}
		}
	}
}

// TestEnsureDigestKeySecret_writesValidLabels is the regression test proper: it drives the real call and
// inspects what reached the API. With the pre-fix inline map restored at the call site this fails, because
// the Secret carries a 64-byte value.
func TestEnsureDigestKeySecret_writesValidLabels(t *testing.T) {
	defName := nameOfLength(53) // the first length that could not deploy before the fix
	kube := fake.NewClientBuilder().WithScheme(secretScheme(t)).Build()

	name, err := EnsureDigestKeySecret(context.Background(), kube,
		types.NamespacedName{Namespace: "krateo-system", Name: defName},
		digestKeySecretLabels(defName+ControllerResourceSuffix, "widgets", "v1alpha1"), false)
	if err != nil {
		t.Fatalf("ensuring the secret: %v", err)
	}

	var got corev1.Secret
	if err := kube.Get(context.Background(),
		types.NamespacedName{Namespace: "krateo-system", Name: name}, &got); err != nil {
		t.Fatalf("reading back the secret: %v", err)
	}
	if len(got.Labels) == 0 {
		t.Fatal("the secret carries no labels, so this test would pass vacuously")
	}
	for k, v := range got.Labels {
		if errs := validation.IsValidLabelValue(v); len(errs) != 0 {
			t.Errorf("the API would refuse label %s=%q: %v", k, v, errs)
		}
	}
}

// TestEnsureDigestKeySecret_keepsAnExistingSecretAndItsKey covers the upgrade: a Secret written by 1.22.0 to
// 1.25.0 must still be found afterwards and its key left alone, or every credential counts as changed once.
// The name is what addresses it and the fix does not change the name.
func TestEnsureDigestKeySecret_keepsAnExistingSecretAndItsKey(t *testing.T) {
	defName := nameOfLength(53)
	existing := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: "krateo-system",
			Name:      DigestKeySecretName(defName),
			// deliberately the PRE-FIX, over-long value, as an upgraded cluster would hold
			Labels: map[string]string{"app.kubernetes.io/name": defName + ControllerResourceSuffix},
		},
		Data: map[string][]byte{DigestKeySecretEntry: []byte("the-original-key")},
	}
	kube := fake.NewClientBuilder().WithScheme(secretScheme(t)).WithObjects(existing).Build()

	name, err := EnsureDigestKeySecret(context.Background(), kube,
		types.NamespacedName{Namespace: "krateo-system", Name: defName},
		digestKeySecretLabels(defName+ControllerResourceSuffix, "widgets", "v1alpha1"), false)
	if err != nil {
		t.Fatalf("ensuring the secret over an existing one: %v", err)
	}
	if name != DigestKeySecretName(defName) {
		t.Fatalf("the secret was addressed by a different name after the fix: %q", name)
	}

	var got corev1.Secret
	if err := kube.Get(context.Background(),
		types.NamespacedName{Namespace: "krateo-system", Name: name}, &got); err != nil {
		t.Fatalf("the pre-existing secret was not found after the fix: %v", err)
	}
	if string(got.Data[DigestKeySecretEntry]) != "the-original-key" {
		t.Fatalf("the key changed: %q", got.Data[DigestKeySecretEntry])
	}
}
