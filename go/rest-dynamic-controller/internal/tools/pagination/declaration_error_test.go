package pagination

import (
	"net/http"
	"testing"

	getter "github.com/krateo-platformops/rest-dynamic-controller/internal/tools/definitiongetter"
)

// Issue 1251: Indeterminate covers declaration faults AND walk outcomes, so a consumer must key on
// DeclarationError. These pin which side of that line each refusal sits on.
func TestDeclarationErrorSeparatesDeclarationFaultsFromWalkOutcomes(t *testing.T) {
	// A declaration fault: NewPaginator refuses a block with no end signal.
	_, err := NewPaginator(&getter.Pagination{Type: "pageNumber", PageNumber: &getter.PageNumberConfig{
		Request: getter.PageNumberRequest{PageIn: "query", PagePath: "page", StartPage: 1}, MaxPages: 3}})
	if err == nil || !IsDeclarationError(err) {
		t.Fatalf("a block with no end signal must be a declaration error, got %v", err)
	}

	hdr := &getter.PageNumberResponse{Header: &getter.PageNumberHeaderSignal{Name: "Link", Matches: `rel="next"`}}
	build := func(maxPages int) Paginator {
		p, err := NewPaginator(&getter.Pagination{Type: "pageNumber", PageNumber: &getter.PageNumberConfig{
			Request: getter.PageNumberRequest{PageIn: "query", PagePath: "page", StartPage: 1}, Response: hdr, MaxPages: maxPages}})
		if err != nil {
			t.Fatalf("SETUP: %v", err)
		}
		p.Init()
		return p
	}

	// CONTROL: a declared header absent from one response is Indeterminate and NOT a declaration error.
	v, err := build(5).Next(Page{Response: &http.Response{Header: http.Header{}}, Index: 0})
	if v != Indeterminate || err == nil {
		t.Fatalf("SETUP: absent header should be Indeterminate with an error, got %v, %v", v, err)
	}
	if IsDeclarationError(err) {
		t.Errorf("CONTROL: an absent header is a walk outcome, not a declaration error: %v", err)
	}

	// CONTROL: maxPages exhausted likewise.
	h := http.Header{}
	h.Set("Link", `<x>; rel="next"`)
	v, err = build(1).Next(Page{Response: &http.Response{Header: h}, Index: 0})
	if v != Indeterminate || err == nil {
		t.Fatalf("SETUP: exhausted maxPages should be Indeterminate with an error, got %v, %v", v, err)
	}
	if IsDeclarationError(err) {
		t.Errorf("CONTROL: maxPages exhausted is a walk outcome, not a declaration error: %v", err)
	}
}
