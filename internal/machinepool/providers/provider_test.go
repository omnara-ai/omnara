package providers

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

func TestMachineAllocationNameIncludesInstallation(t *testing.T) {
	machineID := uuid.New()
	installationID := uuid.MustParse("00000000-0000-0000-0000-000000000002")
	first, err := MachineAllocationName(installationID, machineID)
	require.NoError(t, err, "first allocation name")
	second, err := MachineAllocationName(uuid.New(), machineID)
	require.NoError(t, err, "second allocation name")
	require.NotEqual(t, second, first, "allocation names for different installations are equal")
	require.LessOrEqual(t, len(first), 49, "allocation name length")
}
