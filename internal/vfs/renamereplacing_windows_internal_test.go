//go:build windows

package vfs

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"golang.org/x/sys/windows"
)

func TestWindowsIsRenameUnsupported(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		err  error
		name string
		want bool
	}{
		{name: "no error", err: nil},
		{name: "invalid function", err: windows.ERROR_INVALID_FUNCTION, want: true},
		{name: "not supported", err: windows.ERROR_NOT_SUPPORTED, want: true},
		{name: "invalid parameter", err: windows.ERROR_INVALID_PARAMETER, want: true},
		{name: "joined error", err: errors.Join(windows.ERROR_NOT_SUPPORTED, windows.ERROR_INVALID_HANDLE), want: true},
		{name: "sharing violation", err: windows.ERROR_SHARING_VIOLATION},
		{name: "access denied", err: windows.ERROR_ACCESS_DENIED},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tc.want, isRenameUnsupported(tc.err))
		})
	}
}
