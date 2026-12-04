package httpapi

import (
	"testing"

	"github.com/omnara-ai/omnara/internal/httpapi/openapi"
	"github.com/omnara-ai/omnara/internal/processaction"
	"github.com/stretchr/testify/require"
)

func TestReconciliationEnumsAcceptEveryProcessActionKind(t *testing.T) {
	t.Parallel()
	for _, kind := range []processaction.Kind{
		processaction.KindWrite,
		processaction.KindRead,
		processaction.KindInterrupt,
		processaction.KindTerminate,
		processaction.KindWatch,
	} {
		require.True(t, kind.Valid(), "%s is not a valid process action kind", kind)
		require.True(t, openapi.ProcessActionReconciliationDirectiveActionKind(kind).Valid(),
			"reconciliation directives reject %s", kind)
		if kind.Mutating() && !openapi.ProcessActionReconciliationClaimActionKind(kind).Valid() {
			t.Fatalf("daemon reconciliation claims reject persisted %s actions", kind)
		}
	}
}
