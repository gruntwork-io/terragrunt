package delete

import (
	"context"
	"errors"
	"testing"

	"github.com/gruntwork-io/terragrunt/internal/remotestate"
	"github.com/gruntwork-io/terragrunt/internal/remotestate/backend"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/pkg/log"
	"github.com/gruntwork-io/terragrunt/pkg/options"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stubRemoteStateDeleter struct {
	versioned    bool
	versionErr   error
	deleteCalled bool
}

func (s *stubRemoteStateDeleter) IsVersionControlEnabled(
	_ context.Context,
	_ log.Logger,
	_ *venv.Venv,
	_ *remotestate.Options,
) (bool, error) {
	return s.versioned, s.versionErr
}

func (s *stubRemoteStateDeleter) Delete(
	_ context.Context,
	_ log.Logger,
	_ *venv.Venv,
	_ *remotestate.Options,
) error {
	s.deleteCalled = true

	return nil
}

func TestDeleteRemoteStateMissingBucketWithoutForce(t *testing.T) {
	t.Parallel()

	stub := &stubRemoteStateDeleter{
		versioned:  false,
		versionErr: backend.NewBucketDoesNotExistError("example-state-bucket"),
	}

	err := deleteRemoteState(t.Context(), logger.CreateLogger(), venv.MemVenv(), options.NewTerragruntOptions(), stub)
	require.NoError(t, err)
	assert.False(t, stub.deleteCalled)
}

func TestDeleteRemoteStateVersionCheckErrorPropagates(t *testing.T) {
	t.Parallel()

	wantErr := errors.New("access denied")
	stub := &stubRemoteStateDeleter{
		versioned:  false,
		versionErr: wantErr,
	}

	err := deleteRemoteState(t.Context(), logger.CreateLogger(), venv.MemVenv(), options.NewTerragruntOptions(), stub)
	require.ErrorIs(t, err, wantErr)
	assert.False(t, stub.deleteCalled)
}

func TestDeleteRemoteStateUnversionedBucketRefusedWithoutForce(t *testing.T) {
	t.Parallel()

	stub := &stubRemoteStateDeleter{versioned: false}

	err := deleteRemoteState(t.Context(), logger.CreateLogger(), venv.MemVenv(), options.NewTerragruntOptions(), stub)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "bucket is not versioned")
	assert.False(t, stub.deleteCalled)
}
