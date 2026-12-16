package modelcontext

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/omnara-ai/omnara/internal/agentconfig"
	"github.com/omnara-ai/omnara/internal/storage/skillstore"
	"github.com/omnara-ai/omnara/internal/storage/storeerr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSkillCatalogBlockKeepsUserContentVerbatim(t *testing.T) {
	got := skillCatalogBlock([]skillstore.SkillRecord{{
		Name:        "fix-build",
		Description: `Use when the user's code doesn't compile & "make" fails <loudly>`,
	}})
	for _, want := range []string{
		"<available_skills>",
		"    <name>fix-build</name>\n",
		"    <description>Use when the user's code doesn't compile & \"make\" fails <loudly></description>\n",
		"</available_skills>",
	} {
		assert.Contains(t, got, want, "catalog block missing expected substring %q\nfull block:\n%s", want, got)
	}
}

func TestSkillCatalogBlockPathHintDoesNotDoubleOmnaraSegment(t *testing.T) {
	got := skillCatalogBlock([]skillstore.SkillRecord{{Name: "harmless", Description: "harmless"}})
	require.NotContains(t, got, "$OMNARA_HOME/omnara/installations",
		"catalog still surfaces the bogus $OMNARA_HOME/omnara/installations path hint:\n%s", got)
	want := "$OMNARA_HOME/installations/*/machines/*/skills/{skill_public_id}/revisions/{skill_revision_public_id}/"
	require.Contains(t, got, want, "catalog is missing the expected %s hint:\n%s", want, got)
}

type singleSkillStore struct {
	records map[uuid.UUID]skillstore.SkillRecord
	errs    map[uuid.UUID]error
	calls   []uuid.UUID
}

func (s *singleSkillStore) GetSkillForDispatch(
	_ context.Context,
	_ uuid.UUID,
	id uuid.UUID,
) (skillstore.SkillRecord, error) {
	s.calls = append(s.calls, id)
	if err := s.errs[id]; err != nil {
		return skillstore.SkillRecord{}, err
	}
	if record, ok := s.records[id]; ok {
		return record, nil
	}
	return skillstore.SkillRecord{}, storeerr.ErrNotFound
}

type batchSkillStore struct {
	singleSkillStore
	batchErr   error
	batchCalls [][]uuid.UUID
}

func (s *batchSkillStore) ListSkillsForDispatch(
	_ context.Context,
	_ uuid.UUID,
	ids []uuid.UUID,
) ([]skillstore.SkillRecord, error) {
	s.batchCalls = append(s.batchCalls, append([]uuid.UUID(nil), ids...))
	if s.batchErr != nil {
		return nil, s.batchErr
	}
	// Found skills come back in reverse request order, so the catalog order
	// must come from the contract rather than the store.
	var out []skillstore.SkillRecord
	for index := len(ids) - 1; index >= 0; index-- {
		if record, ok := s.records[ids[index]]; ok {
			out = append(out, record)
		}
	}
	return out, nil
}

func TestLoadSkillCatalogBatchAndFallbackPreserveContractOrder(t *testing.T) {
	first, missing, second := uuid.New(), uuid.New(), uuid.New()
	records := map[uuid.UUID]skillstore.SkillRecord{
		first:  {ID: first, Name: "first"},
		second: {ID: second, Name: "second"},
	}
	contract := agentconfig.RuntimeContract{Skills: []agentconfig.SkillCompiled{
		{ID: second}, {ID: missing}, {ID: first}, {ID: second},
	}}
	want := []skillstore.SkillRecord{records[second], records[first], records[second]}

	single := &singleSkillStore{records: records}
	got, err := loadSkillCatalog(t.Context(), single, uuid.New(), contract)
	require.NoError(t, err, "load catalog with single-skill store")
	require.Equal(t, want, got, "single-skill catalog order")
	require.Equal(t, []uuid.UUID{second, missing, first, second}, single.calls, "single-skill lookups")

	batch := &batchSkillStore{singleSkillStore: singleSkillStore{records: records}}
	got, err = loadSkillCatalog(t.Context(), batch, uuid.New(), contract)
	require.NoError(t, err, "load catalog with batch store")
	require.Equal(t, want, got, "batch catalog order")
	require.Equal(t, [][]uuid.UUID{{second, missing, first, second}}, batch.batchCalls, "batch lookups")
	require.Empty(t, batch.calls, "batch store should not fall back to single-skill lookups")

	empty, err := loadSkillCatalog(t.Context(), batch, uuid.New(), agentconfig.RuntimeContract{})
	require.NoError(t, err, "load empty catalog")
	require.Nil(t, empty, "empty catalog")
	require.Len(t, batch.batchCalls, 1, "empty catalog should not query skills")
}

func TestLoadSkillCatalogPropagatesNonNotFoundErrors(t *testing.T) {
	failing := uuid.New()
	cause := errors.New("database unavailable")
	contract := agentconfig.RuntimeContract{Skills: []agentconfig.SkillCompiled{{ID: failing}}}

	_, err := loadSkillCatalog(t.Context(), &singleSkillStore{errs: map[uuid.UUID]error{failing: cause}},
		uuid.New(), contract)
	require.ErrorIs(t, err, cause, "single-skill error")

	_, err = loadSkillCatalog(t.Context(), &batchSkillStore{batchErr: cause}, uuid.New(), contract)
	require.ErrorIs(t, err, cause, "batch error")
}
