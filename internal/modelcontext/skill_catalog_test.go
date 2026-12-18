package modelcontext

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/storage/skillstore"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSkillCatalogBlockPathHintDoesNotDoubleOmnaraSegment(t *testing.T) {
	got := skillCatalogBlock([]skillstore.SkillCatalogEntry{{
		Name:        "deploy-helper",
		Description: "Deploys the service.",
	}})
	assert.NotContains(t, got, "$OMNARA_HOME/omnara/", "catalog path hint doubled the omnara segment:\n%s", got)
	assert.NotContains(t, got, "installations/*/*/skills/", "catalog path hint missed the machines segment:\n%s", got)
	want := "$OMNARA_HOME/installations/*/machines/*/skills/{skill_public_id}/revisions/{skill_revision_public_id}/"
	require.Contains(t, got, want, "catalog is missing the expected %s hint:\n%s", want, got)
}

type stubSkillCatalogStore struct {
	entries map[uuid.UUID]skillstore.SkillCatalogEntry
	err     error
	calls   [][]uuid.UUID
}

func (s *stubSkillCatalogStore) ListSkillCatalogEntries(
	_ context.Context,
	_ uuid.UUID,
	ids []uuid.UUID,
) ([]skillstore.SkillCatalogEntry, error) {
	s.calls = append(s.calls, append([]uuid.UUID(nil), ids...))
	if s.err != nil {
		return nil, s.err
	}
	// Found entries come back in reverse request order, so the catalog order
	// must come from the contract rather than the store.
	var out []skillstore.SkillCatalogEntry
	for index := len(ids) - 1; index >= 0; index-- {
		if entry, ok := s.entries[ids[index]]; ok {
			out = append(out, entry)
		}
	}
	return out, nil
}

func TestLoadSkillCatalogBatchPreservesContractOrder(t *testing.T) {
	first, missing, second := uuid.New(), uuid.New(), uuid.New()
	entries := map[uuid.UUID]skillstore.SkillCatalogEntry{
		first:  {ID: first, Name: "first", Description: "First skill."},
		second: {ID: second, Name: "second", Description: "Second skill."},
	}
	contract := agentconfig.RuntimeContract{Skills: []agentconfig.SkillCompiled{
		{ID: second}, {ID: missing}, {ID: first}, {ID: second},
	}}
	want := []skillstore.SkillCatalogEntry{entries[second], entries[first], entries[second]}

	store := &stubSkillCatalogStore{entries: entries}
	got, err := loadSkillCatalog(t.Context(), store, uuid.New(), contract)
	require.NoError(t, err, "load catalog")
	require.Equal(t, want, got, "catalog order")
	require.Equal(t, [][]uuid.UUID{{second, missing, first, second}}, store.calls, "batch lookups")

	empty, err := loadSkillCatalog(t.Context(), store, uuid.New(), agentconfig.RuntimeContract{})
	require.NoError(t, err, "load empty catalog")
	require.Nil(t, empty, "empty catalog")
	require.Len(t, store.calls, 1, "empty catalog should not query skills")
}

func TestLoadSkillCatalogPropagatesErrors(t *testing.T) {
	failing := uuid.New()
	cause := errors.New("database unavailable")
	contract := agentconfig.RuntimeContract{Skills: []agentconfig.SkillCompiled{{ID: failing}}}

	_, err := loadSkillCatalog(t.Context(), &stubSkillCatalogStore{err: cause}, uuid.New(), contract)
	require.ErrorIs(t, err, cause, "catalog lookup error")
}
