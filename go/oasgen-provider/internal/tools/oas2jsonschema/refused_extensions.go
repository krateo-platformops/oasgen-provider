package oas2jsonschema

import "fmt"

// warnRefusedExtensions reports every extension value the allowlist refused anywhere in the schema, with
// the schema path in the same notation validatePatterns uses. Without it a declared CEL rule that failed
// shape normalisation would vanish with no trace (issue 847).
func warnRefusedExtensions(schema *Schema, path string) []error {
	if schema == nil {
		return nil
	}
	var warnings []error
	for _, r := range schema.ExtensionRejections {
		where := fmt.Sprintf("%s.%s", path, r.Key)
		if r.Index >= 0 {
			where = fmt.Sprintf("%s.%s[%d]", path, r.Key, r.Index)
		}
		warnings = append(warnings, WithCodeAt(CodeCELRuleDropped, path,
			fmt.Errorf("%s was dropped and is not in the generated CRD: %s", where, r.Reason)))
	}
	for _, p := range schema.Properties {
		warnings = append(warnings, warnRefusedExtensions(p.Schema, path+"."+p.Name)...)
	}
	warnings = append(warnings, warnRefusedExtensions(schema.Items, path+"[]")...)
	for i, a := range schema.AllOf {
		warnings = append(warnings, warnRefusedExtensions(a, fmt.Sprintf("%s.allOf[%d]", path, i))...)
	}
	for i, a := range schema.OneOf {
		warnings = append(warnings, warnRefusedExtensions(a, fmt.Sprintf("%s.oneOf[%d]", path, i))...)
	}
	for i, a := range schema.AnyOf {
		warnings = append(warnings, warnRefusedExtensions(a, fmt.Sprintf("%s.anyOf[%d]", path, i))...)
	}
	if schema.AdditionalProperties != nil {
		warnings = append(warnings, warnRefusedExtensions(schema.AdditionalProperties.Schema, path+".additionalProperties")...)
	}
	return warnings
}
