package comparison

import (
	"strings"
	"testing"
)

func TestComparisonResult_String(t *testing.T) {
	tests := []struct {
		name     string
		result   ComparisonResult
		expected string
	}{
		{
			name:     "equal result",
			result:   ComparisonResult{IsEqual: true},
			expected: "ComparisonResult: IsEqual=true",
		},
		{
			name:     "not equal with nil reason",
			result:   ComparisonResult{IsEqual: false, Reason: nil},
			expected: "ComparisonResult: IsEqual=false, Reason=nil",
		},
		{
			name: "not equal with reason",
			result: ComparisonResult{
				IsEqual: false,
				Reason: &Reason{
					Reason:      "values differ",
					FirstValue:  "a",
					SecondValue: "b",
				},
			},
			expected: `ComparisonResult: IsEqual=false, Reason=values differ, FirstValue="a" (string), SecondValue="b" (string)`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := tt.result.String()
			if result != tt.expected {
				t.Errorf("expected %q, got %q", tt.expected, result)
			}
		})
	}
}

func TestCompareAny(t *testing.T) {
	tests := []struct {
		name        string
		a           interface{}
		b           interface{}
		expected    bool
		expectError bool
	}{
		{"equal integers", 42, 42, true, false},
		{"different integers", 42, 43, false, false},
		{"int and float equal", 42, 42.0, true, false},
		{"equal strings", "hello", "hello", true, false},
		{"different strings", "hello", "world", false, false},
		{"equal floats", 3.14, 3.14, true, false},
		{"different floats", 3.14, 2.71, false, false},
		{"float equal with different precision", float64(42.7), float32(42.7), true, false},
		{"int and float different", 42, 42.1, false, false},
		{"equal booleans", true, true, true, false},
		{"equal bools", true, true, true, false},
		{"different bools", true, false, false, false},
		{"equal slices", []int{1, 2, 3}, []int{1, 2, 3}, true, false},
		{"different slices", []int{1, 2, 3}, []int{1, 2, 4}, false, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := CompareAny(tt.a, tt.b)
			if tt.expectError {
				t.Error("expected error but got none")
			}
			if result != tt.expected {
				t.Errorf("expected %v, got %v", tt.expected, result)
			}
		})
	}
}

func TestCompareExisting(t *testing.T) {
	t.Attr("okf-feature", "drift-comparison")
	tests := []struct {
		name        string
		mg          map[string]interface{}
		rm          map[string]interface{}
		expected    bool
		expectError bool
	}{
		{
			name:        "equal maps",
			mg:          map[string]interface{}{"key1": "value1", "key2": 42},
			rm:          map[string]interface{}{"key1": "value1", "key2": 42},
			expected:    true,
			expectError: false,
		},
		{
			name:        "different values",
			mg:          map[string]interface{}{"key1": "value1"},
			rm:          map[string]interface{}{"key1": "value2"},
			expected:    false,
			expectError: false,
		},
		{
			name:        "missing key in rm",
			mg:          map[string]interface{}{"key1": "value1", "key2": "value2"},
			rm:          map[string]interface{}{"key1": "value1"},
			expected:    true,
			expectError: false,
		},
		{
			name:        "different types",
			mg:          map[string]interface{}{"key1": "value1"},
			rm:          map[string]interface{}{"key1": 42},
			expected:    false,
			expectError: false,
		},
		{
			name: "nested maps equal",
			mg: map[string]interface{}{
				"nested": map[string]interface{}{"inner": "value"},
			},
			rm: map[string]interface{}{
				"nested": map[string]interface{}{"inner": "value"},
			},
			expected:    true,
			expectError: false,
		},
		{
			name: "nested maps different",
			mg: map[string]interface{}{
				"nested": map[string]interface{}{"inner": "value1"},
			},
			rm: map[string]interface{}{
				"nested": map[string]interface{}{"inner": "value2"},
			},
			expected:    false,
			expectError: false,
		},
		{
			name: "equal slices",
			mg: map[string]interface{}{
				"slice": []interface{}{"a", "b", "c"},
			},
			rm: map[string]interface{}{
				"slice": []interface{}{"a", "b", "c"},
			},
			expected:    true,
			expectError: false,
		},
		{
			name: "different slices",
			mg: map[string]interface{}{
				"slice": []interface{}{"a", "b", "c"},
			},
			rm: map[string]interface{}{
				"slice": []interface{}{"a", "b", "d"},
			},
			expected:    false,
			expectError: false,
		},
		{
			name: "slices with same strings in different order",
			mg: map[string]interface{}{
				"slice": []interface{}{"a", "b", "c"},
			},
			rm: map[string]interface{}{
				"slice": []interface{}{"c", "b", "a"},
			},
			expected:    false,
			expectError: false,
		},
		{
			name: "slice with same maps in different order",
			mg: map[string]interface{}{
				"slice": []interface{}{
					map[string]interface{}{"id": 1, "val": "a"},
					map[string]interface{}{"id": 2, "val": "b"},
				},
			},
			rm: map[string]interface{}{
				"slice": []interface{}{
					map[string]interface{}{"id": 2, "val": "b"},
					map[string]interface{}{"id": 1, "val": "a"},
				},
			},
			expected:    false,
			expectError: false,
		},
		{
			name: "slice with maps equal",
			mg: map[string]interface{}{
				"slice": []interface{}{
					map[string]interface{}{"key": "value1"},
					map[string]interface{}{"key": "value2"},
				},
			},
			rm: map[string]interface{}{
				"slice": []interface{}{
					map[string]interface{}{"key": "value1"},
					map[string]interface{}{"key": "value2"},
				},
			},
			expected:    true,
			expectError: false,
		},
		{
			name: "slice with maps different",
			mg: map[string]interface{}{
				"slice": []interface{}{
					map[string]interface{}{"key": "value1"},
				},
			},
			rm: map[string]interface{}{
				"slice": []interface{}{
					map[string]interface{}{"key": "value2"},
				},
			},
			expected:    false,
			expectError: false,
		},
		{
			name: "different numeric types but equal values",
			mg: map[string]interface{}{
				"value": int64(123),
			},
			rm: map[string]interface{}{
				"value": int(123),
			},
			expected:    true,
			expectError: false,
		},
		{
			name: "different numeric types but equal values (2)",
			mg: map[string]interface{}{
				"value": int64(123),
			},
			rm: map[string]interface{}{
				"value": float64(123),
			},
			expected:    true,
			expectError: false,
		},
		{
			name: "different numeric types but equal values (3)",
			mg: map[string]interface{}{
				"value": int64(123),
			},
			rm: map[string]interface{}{
				"value": float64(123.4),
			},
			expected:    false,
			expectError: false,
		},
		{
			name: "slice shorter in CR than remote is drift",
			mg: map[string]interface{}{
				"slice": []interface{}{"a", "b"},
			},
			rm: map[string]interface{}{
				"slice": []interface{}{"a", "b", "c"},
			},
			// Was expected: true, on the reasoning that the CR's elements are all present in the
			// remote. That subset rule is right for map KEYS (a key absent from the CR is an
			// opinion not expressed) but wrong for a slice, whose length is part of its value: it
			// made a CR slice unable to remove an element, and an EMPTY CR slice equal to any
			// remote slice at all (#76).
			expected:    false,
			expectError: false,
		},
		{
			name: "slice shorter in CR and differing in content is drift",
			mg: map[string]interface{}{
				"slice": []interface{}{"a", "b", "d"},
			},
			rm: map[string]interface{}{
				"slice": []interface{}{"a", "b", "c", "e"},
			},
			expected:    false,
			expectError: false,
		},
		{
			name: "slice with different maps",
			mg: map[string]interface{}{
				"slice": []interface{}{
					map[string]interface{}{"id": 1, "val": "a"},
					map[string]interface{}{"id": 2, "val": "b"},
				},
			},
			rm: map[string]interface{}{
				"slice": []interface{}{
					map[string]interface{}{"id": 1, "val": "a"},
					map[string]interface{}{"id": 3, "val": "c"},
				},
			},
			expected:    false,
			expectError: false,
		},
		{
			name: "maps with nil value",
			mg: map[string]interface{}{
				"key1": "value1",
				"key2": nil,
			},
			rm: map[string]interface{}{
				"key1": "value1",
				"key2": nil,
			},
			expected:    true,
			expectError: false,
		},
		{
			name: "both maps with all nil values",
			mg: map[string]interface{}{
				"key1": nil,
				"key2": nil,
			},
			rm: map[string]interface{}{
				"key1": nil,
				"key2": nil,
			},
			expected:    true,
			expectError: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := CompareExisting(tt.mg, tt.rm)
			if tt.expectError && err == nil {
				t.Error("expected error but got none")
			}
			if !tt.expectError && err != nil {
				t.Errorf("unexpected error: %v", err)
			}
			if result.IsEqual != tt.expected {
				t.Errorf("expected IsEqual=%v, got IsEqual=%v", tt.expected, result.IsEqual)
			}
		})
	}
}
func TestCompareExisting_ErrorCases(t *testing.T) {
	tests := []struct {
		name        string
		mg          map[string]interface{}
		rm          map[string]interface{}
		expectError bool
		errorMsg    string
	}{
		{
			name: "map type assertion failure in mg",
			mg: map[string]interface{}{
				"nested": map[int]string{1: "invalid"}, // Not map[string]interface{}
			},
			rm: map[string]interface{}{
				"nested": map[string]interface{}{"key": "value"},
			},
			expectError: true,
			errorMsg:    "type assertion failed for map",
		},
		{
			name: "map type assertion failure in rm",
			mg: map[string]interface{}{
				"nested": map[string]interface{}{"key": "value"},
			},
			rm: map[string]interface{}{
				"nested": map[int]string{1: "invalid"}, // Not map[string]interface{}
			},
			expectError: true,
			errorMsg:    "type assertion failed for map",
		},
		{
			name: "slice type assertion failure - different types",
			mg: map[string]interface{}{
				"slice": []interface{}{"a", "b"},
			},
			rm: map[string]interface{}{
				"slice": "not a slice",
			},
			expectError: true,
			errorMsg:    "values are not both slices",
		},
		{
			name: "slice type assertion failure in rm",
			mg: map[string]interface{}{
				"slice": []interface{}{"a", "b"},
			},
			rm: map[string]interface{}{
				"slice": []string{"a", "b"}, // Not []interface{}
			},
			expectError: true,
			errorMsg:    "type assertion failed for slice",
		},
		{
			name: "slice with map type assertion failure in mg",
			mg: map[string]interface{}{
				"slice": []interface{}{
					map[int]string{1: "invalid"}, // Not map[string]interface{}
				},
			},
			rm: map[string]interface{}{
				"slice": []interface{}{
					map[string]interface{}{"key": "value"},
				},
			},
			expectError: true,
			errorMsg:    "type assertion failed for map",
		},
		{
			name: "slice with map type assertion failure in rm",
			mg: map[string]interface{}{
				"slice": []interface{}{
					map[string]interface{}{"key": "value"},
				},
			},
			rm: map[string]interface{}{
				"slice": []interface{}{
					map[int]string{1: "invalid"}, // Not map[string]interface{}
				},
			},
			expectError: true,
			errorMsg:    "type assertion failed for map",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := CompareExisting(tt.mg, tt.rm)
			if tt.expectError {
				if err == nil {
					t.Error("expected error but got none")
				} else if tt.errorMsg != "" && !strings.Contains(err.Error(), tt.errorMsg) {
					t.Errorf("expected error message to contain %q, got %q", tt.errorMsg, err.Error())
				}
				if result.IsEqual {
					t.Error("expected result to be not equal when error occurs")
				}
			} else {
				if err != nil {
					t.Errorf("unexpected error: %v", err)
				}
			}
		})
	}
}

func TestCompareExisting_SliceIndexOutOfBounds(t *testing.T) {
	tests := []struct {
		name     string
		mg       map[string]interface{}
		rm       map[string]interface{}
		expected bool
	}{
		{
			name: "slice with different lengths - mg longer",
			mg: map[string]interface{}{
				"slice": []interface{}{
					map[string]interface{}{"key": "value1"},
					map[string]interface{}{"key": "value2"},
				},
			},
			rm: map[string]interface{}{
				"slice": []interface{}{
					map[string]interface{}{"key": "value1"},
				},
			},
			expected: false, // This should cause an index out of bounds issue
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// This test should either handle the case gracefully or panic
			// depending on the implementation
			defer func() {
				if r := recover(); r != nil {
					// If it panics, that's a bug that should be fixed
					t.Errorf("Function panicked: %v", r)
				}
			}()

			result, err := CompareExisting(tt.mg, tt.rm)
			if err != nil {
				// Error is acceptable in this edge case
				t.Logf("Got expected error for edge case: %v", err)
			} else {
				if result.IsEqual != tt.expected {
					t.Errorf("expected IsEqual=%v, got IsEqual=%v", tt.expected, result.IsEqual)
				}
			}
		})
	}
}

func TestCompareExisting_NilHandling(t *testing.T) {
	tests := []struct {
		name     string
		mg       map[string]interface{}
		rm       map[string]interface{}
		expected bool
	}{
		{
			name: "one value nil, other not nil",
			mg: map[string]interface{}{
				"key": nil,
			},
			rm: map[string]interface{}{
				"key": "not nil",
			},
			expected: false,
		},
		{
			name: "first value not nil, second nil",
			mg: map[string]interface{}{
				"key": "not nil",
			},
			rm: map[string]interface{}{
				"key": nil,
			},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := CompareExisting(tt.mg, tt.rm)
			if err != nil {
				t.Errorf("unexpected error: %v", err)
			}
			if result.IsEqual != tt.expected {
				t.Errorf("expected IsEqual=%v, got IsEqual=%v", tt.expected, result.IsEqual)
			}
		})
	}
}

func TestCompareExisting_NestedErrors(t *testing.T) {
	// Create a scenario where nested comparison returns an error
	mg := map[string]interface{}{
		"nested": map[string]interface{}{
			"inner": map[int]string{1: "invalid"}, // This will cause type assertion to fail
		},
	}
	rm := map[string]interface{}{
		"nested": map[string]interface{}{
			"inner": map[string]interface{}{"key": "value"},
		},
	}

	result, err := CompareExisting(mg, rm)
	if err == nil {
		t.Error("expected error from nested comparison")
	}
	if result.IsEqual {
		t.Error("expected result to be not equal when nested error occurs")
	}
	if result.Reason == nil {
		t.Error("expected reason to be set when error occurs")
	}
	if result.Reason.Reason != "error comparing maps" {
		t.Errorf("expected reason to be 'error comparing maps', got %q", result.Reason.Reason)
	}
}

func TestCompareExisting_SliceNestedErrors(t *testing.T) {
	// Create a scenario where slice nested comparison returns an error
	mg := map[string]interface{}{
		"slice": []interface{}{
			map[string]interface{}{
				"inner": map[int]string{1: "invalid"}, // This will cause type assertion to fail
			},
		},
	}
	rm := map[string]interface{}{
		"slice": []interface{}{
			map[string]interface{}{
				"inner": map[string]interface{}{"key": "value"},
			},
		},
	}

	result, err := CompareExisting(mg, rm)
	if err == nil {
		t.Error("expected error from nested slice comparison")
	}
	if result.IsEqual {
		t.Error("expected result to be not equal when nested error occurs")
	}
	if result.Reason == nil {
		t.Error("expected reason to be set when error occurs")
	}
	if result.Reason.Reason != "error comparing maps" {
		t.Errorf("expected reason to be 'error comparing maps', got %q", result.Reason.Reason)
	}
}

func TestCompareAny_EdgeCases(t *testing.T) {
	tests := []struct {
		name     string
		a        interface{}
		b        interface{}
		expected bool
	}{
		{
			name:     "nil values",
			a:        nil,
			b:        nil,
			expected: true,
		},
		{
			name:     "one nil, one not nil",
			a:        nil,
			b:        "not nil",
			expected: false,
		},
		{
			name:     "complex types",
			a:        []interface{}{1, 2, 3},
			b:        []interface{}{1, 2, 3},
			expected: true,
		},
		{
			name:     "different complex types",
			a:        []interface{}{1, 2, 3},
			b:        []interface{}{1, 2, 4},
			expected: false,
		},
		{
			name:     "map comparison",
			a:        map[string]interface{}{"key": "value"},
			b:        map[string]interface{}{"key": "value"},
			expected: true,
		},
		{
			name:     "different maps",
			a:        map[string]interface{}{"key": "value1"},
			b:        map[string]interface{}{"key": "value2"},
			expected: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := CompareAny(tt.a, tt.b)
			if result != tt.expected {
				t.Errorf("expected %v, got %v", tt.expected, result)
			}
		})
	}
}

func TestCompareExisting_EmptyMaps(t *testing.T) {
	mg := map[string]interface{}{}
	rm := map[string]interface{}{}

	result, err := CompareExisting(mg, rm)
	if err != nil {
		t.Errorf("unexpected error: %v", err)
	}
	if !result.IsEqual {
		t.Error("expected empty maps to be equal")
	}
}

func TestCompareExisting_SliceTypeAssertionFailure(t *testing.T) {
	mg := map[string]interface{}{
		"slice": []string{"a", "b"}, // Different slice type
	}
	rm := map[string]interface{}{
		"slice": []interface{}{"a", "b"},
	}

	result, err := CompareExisting(mg, rm)
	if err == nil {
		t.Error("expected error for slice type assertion failure")
	}
	if result.IsEqual {
		t.Error("expected IsEqual=false for type assertion failure")
	}
}

func TestDeepEqual(t *testing.T) {
	tests := []struct {
		name string
		a    interface{}
		b    interface{}
		want bool
	}{
		// Primary Types & Normalization
		{name: "equal integers", a: 42, b: 42, want: true},
		{name: "different integers", a: 42, b: 43, want: false},
		{name: "equal floats", a: 3.14, b: 3.14, want: true},
		{name: "equal strings", a: "hello", b: "hello", want: true},
		{name: "different strings", a: "hello", b: "world", want: false},
		{name: "equal booleans", a: true, b: true, want: true},
		{name: "nil vs nil", a: nil, b: nil, want: true},
		{name: "nil vs non-nil", a: nil, b: 42, want: false},
		// For the following we need to decide on the desired behavior
		//{name: "int vs float64 (equal)", a: 42, b: 42.0, want: true},
		//{name: "int64 vs float64 (equal)", a: int64(42), b: 42.0, want: true},
		//{name: "int vs float32 (equal)", a: 42, b: float32(42.0), want: true},
		{name: "int vs float (unequal)", a: 42, b: 42.1, want: false},

		// Slices (will use direct cmp.Equal)
		{name: "equal int slices", a: []int{1, 2, 3}, b: []int{1, 2, 3}, want: true},
		{name: "unequal int slices (content)", a: []int{1, 2, 3}, b: []int{1, 2, 4}, want: false},
		{name: "unequal int slices (order)", a: []int{1, 2, 3}, b: []int{3, 2, 1}, want: false},
		{name: "equal interface slices", a: []interface{}{1, "a"}, b: []interface{}{1, "a"}, want: true},
		{name: "int vs float in slices", a: []interface{}{1, "a"}, b: []interface{}{1.0, "a"}, want: false},

		// Maps (will use direct cmp.Equal)
		{name: "equal maps", a: map[string]int{"a": 1}, b: map[string]int{"a": 1}, want: true},
		{name: "equal maps (different key order)", a: map[string]int{"a": 1, "b": 2}, b: map[string]int{"b": 2, "a": 1}, want: true},
		{name: "unequal maps (value)", a: map[string]int{"a": 1}, b: map[string]int{"a": 2}, want: false},
		{name: "unequal maps (key)", a: map[string]int{"a": 1}, b: map[string]int{"c": 1}, want: false},
		{name: "int vs float in maps", a: map[string]interface{}{"a": 1}, b: map[string]interface{}{"a": 1.0}, want: false},

		// Nested Structures (will use direct cmp.Equal)
		{name: "equal nested maps", a: map[string]interface{}{"data": map[string]int{"a": 1}}, b: map[string]interface{}{"data": map[string]int{"a": 1}}, want: true},
		{name: "equal map with slice", a: map[string]interface{}{"data": []int{1, 2}}, b: map[string]interface{}{"data": []int{1, 2}}, want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := DeepEqual(tt.a, tt.b); got != tt.want {
				t.Errorf("DeepEqual() = %v, want %v", got, tt.want)
			}
		})
	}
}

// TestCompareExisting_EmptySliceIsAnOpinion covers #76: a slice PRESENT in the CR but empty used to
// compare equal to any remote slice, because the length guard only rejected a CR slice longer than the
// remote one and the range body never executed for an empty one. The controller reported Ready=True and
// logged "External resource is up to date" while the resource was demonstrably diverged, so emptying a
// list could never be enforced. Reproduced live against Aruba Cloud with Vpc metadata.tags.
func TestCompareExisting_EmptySliceIsAnOpinion(t *testing.T) {
	tests := []struct {
		name     string
		mg       map[string]interface{}
		rm       map[string]interface{}
		expected bool
	}{
		{
			name:     "empty CR slice vs populated remote is drift (the #76 case)",
			mg:       map[string]interface{}{"tags": []interface{}{}},
			rm:       map[string]interface{}{"tags": []interface{}{"drifted-by-hand"}},
			expected: false,
		},
		{
			name:     "empty CR slice vs empty remote is equal",
			mg:       map[string]interface{}{"tags": []interface{}{}},
			rm:       map[string]interface{}{"tags": []interface{}{}},
			expected: true,
		},
		{
			name:     "populated CR slice vs empty remote is drift",
			mg:       map[string]interface{}{"tags": []interface{}{"ga-expected"}},
			rm:       map[string]interface{}{"tags": []interface{}{}},
			expected: false,
		},
		{
			name:     "equal length and content is equal",
			mg:       map[string]interface{}{"tags": []interface{}{"a", "b"}},
			rm:       map[string]interface{}{"tags": []interface{}{"a", "b"}},
			expected: true,
		},
		{
			name:     "same length, reordered content is drift (comparison is positional)",
			mg:       map[string]interface{}{"tags": []interface{}{"a", "b"}},
			rm:       map[string]interface{}{"tags": []interface{}{"b", "a"}},
			expected: false,
		},
		{
			name: "empty nested slice vs populated nested remote is drift",
			mg: map[string]interface{}{
				"metadata": map[string]interface{}{"tags": []interface{}{}},
			},
			rm: map[string]interface{}{
				"metadata": map[string]interface{}{"tags": []interface{}{"x"}},
			},
			expected: false,
		},
		{
			name: "a map key absent from the CR is still NOT drift (the subset rule survives)",
			mg:   map[string]interface{}{"tags": []interface{}{"a"}},
			rm: map[string]interface{}{
				"tags":             []interface{}{"a"},
				"configurationRef": "cluster-only-field",
			},
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := CompareExisting(tt.mg, tt.rm)
			if err != nil {
				t.Fatalf("CompareExisting() unexpected error: %v", err)
			}
			if got.IsEqual != tt.expected {
				t.Errorf("CompareExisting() IsEqual = %v, want %v (reason: %v)", got.IsEqual, tt.expected, got.String())
			}
		})
	}
}

// --- field paths (#213) ---
//
// The reason a difference is reported at all is to say WHICH field differs. Before these, a nested
// difference was reported with the enclosing container's values and no field name, so the one piece of
// information a reader needs was the one piece discarded.

func TestReportsTheLeafPathNotTheEnclosingMap(t *testing.T) {
	cr := map[string]interface{}{"properties": map[string]interface{}{"size": "small", "name": "n"}}
	rm := map[string]interface{}{"properties": map[string]interface{}{"size": "large", "name": "n"}}

	res, err := CompareExisting(cr, rm)

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if res.IsEqual {
		t.Fatal("expected a difference")
	}
	if got := res.Reason.FieldPath(); got != "properties.size" {
		t.Errorf("FieldPath() = %q, want %q", got, "properties.size")
	}
	if res.Reason.FirstValue != "small" || res.Reason.SecondValue != "large" {
		t.Errorf("values = %v/%v, want the LEAF's scalars, not the enclosing maps",
			res.Reason.FirstValue, res.Reason.SecondValue)
	}
}

func TestReportsTheSliceElementIndex(t *testing.T) {
	cr := map[string]interface{}{"pools": []interface{}{
		map[string]interface{}{"instance": "a"},
		map[string]interface{}{"instance": "b"},
	}}
	rm := map[string]interface{}{"pools": []interface{}{
		map[string]interface{}{"instance": "a"},
		map[string]interface{}{"instance": "CHANGED"},
	}}

	res, _ := CompareExisting(cr, rm)

	if res.IsEqual {
		t.Fatal("expected a difference")
	}
	if got := res.Reason.FieldPath(); got != "pools[1].instance" {
		t.Errorf("FieldPath() = %q, want %q — without the index both elements report the same location", got, "pools[1].instance")
	}
}

func TestScalarInRequestObjectInResponseIsReportedAgainstTheField(t *testing.T) {
	// The shape a vendor can ship in its own spec: request takes a name, response returns the object.
	cr := map[string]interface{}{"nodePools": []interface{}{map[string]interface{}{"instance": "K2A4"}}}
	rm := map[string]interface{}{"nodePools": []interface{}{map[string]interface{}{
		"instance": map[string]interface{}{"name": "K2A4", "cpu": float64(4)},
	}}}

	res, _ := CompareExisting(cr, rm)

	if res.IsEqual {
		t.Fatal("expected a difference")
	}
	if got := res.Reason.FieldPath(); got != "nodePools[0].instance" {
		t.Errorf("FieldPath() = %q, want %q", got, "nodePools[0].instance")
	}
}

func TestAKeyTheResponseDoesNotEchoIsNotADifference(t *testing.T) {
	// Recased, renamed and omitted keys are all absent-from-response, which the walk skips by design —
	// the same rule that stops configurationRef counting as drift. Pinned because the fix for the case
	// above must not turn these into drift.
	cr := map[string]interface{}{
		"properties":       map[string]interface{}{"nodeCidr": map[string]interface{}{"name": "d"}},
		"securityGroup":    map[string]interface{}{"name": "sg"},
		"configurationRef": map[string]interface{}{"name": "c", "namespace": "n"},
	}
	rm := map[string]interface{}{
		"properties":    map[string]interface{}{"nodecidr": map[string]interface{}{"address": "10.0.0.0/16"}},
		"securityGroup": map[string]interface{}{"uri": "/sg/1"},
	}

	res, err := CompareExisting(cr, rm)

	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !res.IsEqual {
		t.Errorf("expected equal, got a difference at %q (%s)", res.Reason.FieldPath(), res.Reason.Reason)
	}
}

func TestFieldPathIsNilSafeAndEmptyWhenUnattributable(t *testing.T) {
	var r *Reason
	if got := r.FieldPath(); got != "" {
		t.Errorf("nil receiver FieldPath() = %q, want empty", got)
	}
	if got := (&Reason{Reason: "mg is nil"}).FieldPath(); got != "" {
		t.Errorf("pathless FieldPath() = %q, want empty", got)
	}
}

// kaasShape returns the real Aruba Kaas divergence: NodePoolsDto declares instance and dataCenter as
// strings, NodePoolsResponseDto returns them as objects, so BOTH siblings of nodePools[0] drift and both
// are reportable as "the first difference".
func kaasShape() (map[string]interface{}, map[string]interface{}) {
	mg := map[string]interface{}{
		"nodePools": []interface{}{map[string]interface{}{
			"instance":   "A4",
			"dataCenter": "ITBG-Bergamo",
			"name":       "pool-1",
		}},
	}
	rm := map[string]interface{}{
		"nodePools": []interface{}{map[string]interface{}{
			"instance":   map[string]interface{}{"id": "A4"},
			"dataCenter": map[string]interface{}{"id": "ITBG-Bergamo"},
			"name":       "pool-1",
		}},
	}
	return mg, rm
}

// TestSiblingDifferencesReportAStableField is the regression test for a non-convergence budget that was
// not a bound. CompareExisting returns on the FIRST difference, so with Go's randomized map iteration two
// drifting siblings reported a different field path per call -- measured at a 173/27 split over 200
// comparisons before keys were sorted. driftSignature keys on that path and driftRepeats resets when it
// changes, so the budget halted when the coin landed the same way five times running rather than after a
// fixed number of futile updates.
//
// A single comparison cannot catch this; only repetition can, which is why the bug survived the original
// test suite.
func TestSiblingDifferencesReportAStableField(t *testing.T) {
	seen := map[string]int{}
	for i := 0; i < 200; i++ {
		mg, rm := kaasShape() // rebuilt each iteration: identical maps, freshly randomized iteration order
		res, err := CompareExisting(mg, rm)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res.IsEqual {
			t.Fatal("expected a difference between a string and an object")
		}
		seen[res.Reason.FieldPath()]++
	}

	if len(seen) != 1 {
		t.Fatalf("the reported field must be a deterministic function of the two documents, got %d distinct over 200 comparisons: %v", len(seen), seen)
	}
	if _, ok := seen["nodePools[0].dataCenter"]; !ok {
		t.Errorf("expected the lexicographically first drifting key, got %v", seen)
	}
}

// TestSortedWalkDoesNotChangeWhatCountsAsADifference guards the one thing the sort must not do: alter
// equality itself. Sorting picks WHICH difference is reported first, nothing more.
func TestSortedWalkDoesNotChangeWhatCountsAsADifference(t *testing.T) {
	// Equal documents stay equal whatever the key order.
	mg := map[string]interface{}{"b": "2", "a": "1", "c": map[string]interface{}{"z": "9", "y": "8"}}
	rm := map[string]interface{}{"a": "1", "b": "2", "c": map[string]interface{}{"y": "8", "z": "9"}}
	res, err := CompareExisting(mg, rm)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !res.IsEqual {
		t.Errorf("expected equal, got %s", res.String())
	}

	// A key the response does not echo is still not a difference (the configurationRef case).
	mg2 := map[string]interface{}{"aaa": "only-in-cr", "zzz": "same"}
	rm2 := map[string]interface{}{"zzz": "same"}
	res2, err := CompareExisting(mg2, rm2)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !res2.IsEqual {
		t.Errorf("a key absent from the response is not drift, got %s", res2.String())
	}
}

func TestIdentifierEqualFold(t *testing.T) {
	tests := []struct {
		name string
		a, b interface{}
		want bool
	}{
		{"case-only difference matches", "MyRepo", "myrepo", true},
		{"more than case does not", "MyRepo", "MyRepo2", false},
		{"identical", "x", "x", true},
		{"number equal", int64(1), int64(1), true},
		{"number differs", int64(1), int64(2), false},
		{"map values are not folded", map[string]interface{}{"k": "V"}, map[string]interface{}{"k": "v"}, false},
		{"slice elements are not folded", []interface{}{"A"}, []interface{}{"a"}, false},
		{"nil and nil", nil, nil, true},
		{"nil and string", nil, "a", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IdentifierEqualFold(tt.a, tt.b); got != tt.want {
				t.Fatalf("IdentifierEqualFold(%v, %v) = %v, want %v", tt.a, tt.b, got, tt.want)
			}
		})
	}
	// DeepEqual itself must stay exact: this is the control that no fold leaked into it.
	if DeepEqual("MyRepo", "myrepo") {
		t.Fatal("DeepEqual must remain case-sensitive")
	}
}

// identifierComparison: caseFold reaches the DRIFT comparison for the declared identifier paths ONLY (#1007).
//
// After a caseFold adoption the CR spec holds "MYREPO" while the vendor holds "myrepo". The findby already
// matched them (IdentifierEqualFold); if drift stayed exact, the next pass would send an update and a vendor
// that takes the identifier in the update body would re-case an object the user did not create.
//
// Arms: the fold applies to the declared identifier; it does not apply to a different spec field (the
// negative control that proves this is not a general drift fold); it does not apply without the option; it
// does not make a real difference (MyRepo vs MyRepo2) equal; non-string identifiers compare as before.
func TestCaseFoldPathsFoldTheDeclaredIdentifierInDrift(t *testing.T) {
	tests := []struct {
		name      string
		foldPaths []string
		cr        map[string]interface{}
		vendor    map[string]interface{}
		wantEqual bool
	}{
		{"identifier, case-only difference, caseFold: not drift",
			[]string{"name"}, map[string]interface{}{"name": "MYREPO"}, map[string]interface{}{"name": "myrepo"}, true},
		{"identifier differs by more than case, caseFold: drift",
			[]string{"name"}, map[string]interface{}{"name": "MyRepo"}, map[string]interface{}{"name": "MyRepo2"}, false},
		{"NON-identifier field, case-only difference, caseFold on another path: STILL drift",
			[]string{"name"}, map[string]interface{}{"name": "MYREPO", "description": "ABC"}, map[string]interface{}{"name": "myrepo", "description": "abc"}, false},
		{"identifier, case-only difference, no fold paths (exact/unset): drift",
			nil, map[string]interface{}{"name": "MYREPO"}, map[string]interface{}{"name": "myrepo"}, false},
		{"non-string identifier unchanged: equal numbers",
			[]string{"id"}, map[string]interface{}{"id": 7}, map[string]interface{}{"id": 7}, true},
		{"non-string identifier unchanged: different numbers are drift",
			[]string{"id"}, map[string]interface{}{"id": 7}, map[string]interface{}{"id": 8}, false},
		{"string vs number identifier is not folded",
			[]string{"id"}, map[string]interface{}{"id": "ABC"}, map[string]interface{}{"id": 7}, false},
		{"nested identifier path folds",
			[]string{"owner.login"}, map[string]interface{}{"owner": map[string]interface{}{"login": "ACME"}}, map[string]interface{}{"owner": map[string]interface{}{"login": "acme"}}, true},
		{"nested sibling of a folded path stays exact",
			[]string{"owner.login"}, map[string]interface{}{"owner": map[string]interface{}{"login": "acme", "kind": "ORG"}}, map[string]interface{}{"owner": map[string]interface{}{"login": "acme", "kind": "org"}}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res, err := NewComparer(nil).WithCaseFoldPaths(tt.foldPaths).CompareExisting(tt.cr, tt.vendor)
			if err != nil {
				t.Fatalf("CompareExisting: %v", err)
			}
			if res.IsEqual != tt.wantEqual {
				t.Fatalf("IsEqual = %v, want %v (reason: %+v)", res.IsEqual, tt.wantEqual, res.Reason)
			}
		})
	}

	// DeepEqual and CompareAny are untouched: no fold leaked into the shared comparators.
	if DeepEqual("MYREPO", "myrepo") || CompareAny("MYREPO", "myrepo") {
		t.Fatal("DeepEqual/CompareAny must remain case-sensitive")
	}
}
