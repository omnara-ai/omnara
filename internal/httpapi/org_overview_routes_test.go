package httpapi

import (
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/omnara-ai/omnara/internal/storage/identitystore"
)

func TestMostRecentlyActiveProjects(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	project := func(updatedAt time.Time) identitystore.VisibleProjectRecord {
		return identitystore.VisibleProjectRecord{
			Project: identitystore.ProjectRecord{ID: uuid.New(), UpdatedAt: updatedAt},
		}
	}
	idle := project(base)
	recentlyUpdated := project(base.Add(2 * time.Hour))
	recentlyActive := project(base)
	activity := map[uuid.UUID]time.Time{
		recentlyActive.Project.ID: base.Add(3 * time.Hour),
		// Activity older than the project's own update doesn't pull it back.
		recentlyUpdated.Project.ID: base.Add(time.Hour),
	}
	visible := []identitystore.VisibleProjectRecord{idle, recentlyUpdated, recentlyActive}

	got := mostRecentlyActiveProjects(visible, activity, 2)
	require.Len(t, got, 2, "mostRecentlyActiveProjects")
	require.Equal(t, recentlyActive.Project.ID, got[0].Project.ID, "mostRecentlyActiveProjects")
	require.Equal(t, recentlyUpdated.Project.ID, got[1].Project.ID, "mostRecentlyActiveProjects")
	require.Len(t, mostRecentlyActiveProjects(visible, activity, 10), 3, "mostRecentlyActiveProjects with room for all")
	require.Equal(t, idle.Project.ID, visible[0].Project.ID, "mostRecentlyActiveProjects reordered its input")
}
