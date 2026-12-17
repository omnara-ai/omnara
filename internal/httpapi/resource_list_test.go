package httpapi

import (
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/publicid"
	"github.com/omnara-ai/omnara/internal/storage/listing"
	"github.com/stretchr/testify/require"
)

func TestResourceNameGlobToLike(t *testing.T) {
	t.Parallel()
	tests := map[string]struct {
		input, want string
		wantErr     bool
	}{
		"exact":             {input: "worker", want: "worker"},
		"wildcards":         {input: "work?r*", want: "work_r%"},
		"like literals":     {input: `a%_b`, want: `a\%\_b`},
		"escaped wildcard":  {input: `work\*`, want: "work*"},
		"canonical Unicode": {input: "Cafe\u0301*", want: "Café%"},
		"only wildcards":    {input: "*?", wantErr: true},
		"bad escape":        {input: `a\x`, wantErr: true},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got, err := resourceNameGlobToLike(test.input)
			if test.wantErr {
				require.ErrorIs(t, err, errInvalidListQuery, "expected invalid query, got %v", err)
				return
			}
			require.NoError(t, err, "got")
			require.Equal(t, test.want, got, "got")
		})
	}
}

func TestResourceListCursorBindsScopeAndFilters(t *testing.T) {
	t.Parallel()
	sorts := sortSet("name", "created_at")
	sortValue := "name"
	base := resourceListQueryInput{
		ListKind: "agents", Scope: "org/project-a", IDKind: publicid.KindAgent,
		AllowedSorts: sorts, Sort: &sortValue, Extra: []string{"active"},
	}
	options, err := parseResourceListQuery(base)
	require.NoError(t, err)
	id := uuid.MustParse("018f0f4d-48ac-7d7d-8d91-111111111111")
	cursor, err := encodeResourceListNextCursor(true, listing.Cursor{Set: true, Key: "alpha", ID: id}, options,
		base.ListKind, base.Scope, base.IDKind, base.Extra)
	require.NoError(t, err)
	base.Cursor = cursor
	decoded, err := parseResourceListQuery(base)
	require.NoError(t, err)
	if !decoded.After.Set || decoded.After.Key != "alpha" || decoded.After.ID != id {
		t.Fatalf("unexpected decoded cursor: %#v", decoded.After)
	}
	base.Scope = "org/project-b"
	_, err = parseResourceListQuery(base)
	require.ErrorIs(t, err, errMalformedCursor, "expected scope mismatch")
	base.Scope = "org/project-a"
	base.Extra = []string{"archived"}
	_, err = parseResourceListQuery(base)
	require.ErrorIs(t, err, errMalformedCursor, "expected filter mismatch")
}
