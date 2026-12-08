package oas2jsonschema

import "fmt"

// warnPageNumberWithoutEndSignal reports every verb that declares pageNumber pagination with no response
// header or body signal (issue 1242).
//
// There used to be a fallback, the short-page rule, and it is gone: a page shorter than the requested
// size cannot be told apart from a server that caps the page size, so it ended the walk on page one and
// reported the collection complete. The controller now refuses to walk a block with no declared signal.
// The CRD cannot refuse it at admission (the block lives in a list that is not correlatable, so neither a
// required field nor a transition rule can grandfather stored definitions), which makes this the point
// where an author hears about it before anything is deployed.
func (g *OASSchemaGenerator) warnPageNumberWithoutEndSignal() []error {
	var out []error
	for i, v := range g.resourceConfig.Verbs {
		if !v.PageNumberWithoutEndSignal {
			continue
		}
		out = append(out, WithCodeAt(CodePageNumberWithoutEndSignal,
			fmt.Sprintf("spec.resource.verbsDescription[%d]", i), fmt.Errorf(
				"the %s verb declares pageNumber pagination with no response end-signal, and the controller "+
					"refuses to walk it: a page shorter than the requested size is not evidence of the last page, "+
					"because a server that caps the page size returns short pages throughout. Declare "+
					"pagination.pageNumber.response.header (for example Link matching rel=\"next\"; add "+
					"absentMeans: lastPage if the vendor omits the header on a single page, accepting that a "+
					"proxy stripping it from page one would then read as a complete collection) or "+
					"pagination.pageNumber.response.body (totalPagesPath or totalItemsPath). A vendor with "+
					"neither cannot use pageNumber", v.Action)))
	}
	return out
}
