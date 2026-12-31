package util_test

import (
	"testing"

	"github.com/gruntwork-io/terragrunt/internal/util"
	"github.com/stretchr/testify/require"
)

func TestFatalErrorNilUnderlyingError(t *testing.T) {
	t.Parallel()

	var err util.FatalError

	require.NotPanics(t, func() {
		require.Equal(t, "fatal error", err.Error())
	})
	require.Nil(t, err.Unwrap())
}
