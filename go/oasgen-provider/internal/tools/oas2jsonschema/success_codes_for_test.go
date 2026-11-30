//go:build unit

package oas2jsonschema

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #584: successCodesFor is the single definition of success. These pin the properties the design rests on.
func TestSuccessCodesForDefinesSuccessOnce(t *testing.T) {
	cfg := DefaultGeneratorConfig()
	require.Equal(t, []int{200, 201}, cfg.SuccessCodes, "SETUP: the premise is the {200, 201} default")

	resp := func(codes ...int) map[int]ResponseInfo {
		m := map[int]ResponseInfo{}
		for _, c := range codes {
			m[c] = ResponseInfo{}
		}
		return m
	}

	t.Run("defaults come FIRST, so a document declaring 200 or 201 matches as it always did", func(t *testing.T) {
		got := successCodesFor(cfg, nil, resp(206, 201, 200))
		assert.Equal(t, []int{200, 201, 200, 201, 206}, got,
			"defaults, then verb codes, then the document's 2xx ascending (the duplicates are harmless: first match wins)")
	})

	t.Run("the document's 2xx is added, in ascending order regardless of map order", func(t *testing.T) {
		for i := 0; i < 20; i++ {
			got := successCodesFor(cfg, nil, resp(206, 202, 204))
			assert.Equal(t, []int{200, 201, 202, 204, 206}, got)
		}
	})

	t.Run("a declared 4xx or 5xx never becomes a success", func(t *testing.T) {
		got := successCodesFor(cfg, nil, resp(404, 500, 300, 199, 202))
		assert.Equal(t, []int{200, 201, 202}, got)
	})

	t.Run("successCodes still ADDS a code the document does not declare as 2xx", func(t *testing.T) {
		got := successCodesFor(cfg, []int{409}, resp(200))
		assert.Contains(t, got, 409, "an override, not removed and not redundant")
		assert.Equal(t, 409, got[2], "verb codes sit between the defaults and the document's")
	})

	t.Run("it does not mutate the shared config", func(t *testing.T) {
		_ = successCodesFor(cfg, []int{202}, resp(206))
		assert.Equal(t, []int{200, 201}, cfg.SuccessCodes)
	})
}

// The correlation-observe path reads the same definition, so it cannot disagree with get/findby.
func TestSuccessCodesForServesTheDispatchPathToo(t *testing.T) {
	cfg := DefaultGeneratorConfig()
	got := successCodesFor(cfg, nil, map[int]ResponseInfo{206: {}})
	assert.Equal(t, []int{200, 201, 206}, got)
}
