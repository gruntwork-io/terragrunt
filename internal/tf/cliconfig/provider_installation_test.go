package cliconfig_test

import (
	"testing"

	"github.com/gruntwork-io/terragrunt/internal/tf/cliconfig"
	"github.com/stretchr/testify/assert"
)

// TestProviderInstallationMethodsMerge pins how the provider cache's methods merge into the
// methods of a user's CLI config.
func TestProviderInstallationMethodsMerge(t *testing.T) {
	t.Parallel()

	const (
		cacheDir  = "/cache"
		userDir   = "/user/mirror"
		mirrorURL = "https://mirror.example.test/providers/"
		otherURL  = "https://other-mirror.example.test/providers/"
		all       = "registry.opentofu.org/*/*"
		acme      = "registry.opentofu.org/acme/*"
		hashicorp = "registry.opentofu.org/hashicorp/*"
		zeta      = "registry.opentofu.org/zeta/*"
		example   = "example.com/*/*"
	)

	testCases := []struct {
		name  string
		user  cliconfig.ProviderInstallationMethods
		added []cliconfig.ProviderInstallationMethod
		want  cliconfig.ProviderInstallationMethods
	}{
		{
			name: "empty config takes the added methods",
			added: []cliconfig.ProviderInstallationMethod{
				cliconfig.NewProviderInstallationFilesystemMirror(cacheDir, []string{all}, nil),
				cliconfig.NewProviderInstallationDirect(nil, nil),
			},
			want: cliconfig.ProviderInstallationMethods{
				cliconfig.NewProviderInstallationFilesystemMirror(cacheDir, []string{all}, nil),
				cliconfig.NewProviderInstallationDirect(nil, nil),
			},
		},
		{
			name: "user direct moves after the added mirror",
			user: cliconfig.ProviderInstallationMethods{
				cliconfig.NewProviderInstallationDirect(nil, nil),
				cliconfig.NewProviderInstallationNetworkMirror(mirrorURL, nil, nil),
			},
			added: []cliconfig.ProviderInstallationMethod{
				cliconfig.NewProviderInstallationFilesystemMirror(cacheDir, []string{all}, nil),
			},
			want: cliconfig.ProviderInstallationMethods{
				cliconfig.NewProviderInstallationNetworkMirror(mirrorURL, nil, nil),
				cliconfig.NewProviderInstallationFilesystemMirror(cacheDir, []string{all}, nil),
				cliconfig.NewProviderInstallationDirect(nil, nil),
			},
		},
		{
			name: "filesystem mirror at the same path merges its lists",
			user: cliconfig.ProviderInstallationMethods{
				cliconfig.NewProviderInstallationFilesystemMirror(cacheDir, []string{hashicorp}, []string{acme}),
			},
			added: []cliconfig.ProviderInstallationMethod{
				cliconfig.NewProviderInstallationFilesystemMirror(cacheDir, []string{hashicorp, all}, []string{example}),
			},
			want: cliconfig.ProviderInstallationMethods{
				cliconfig.NewProviderInstallationFilesystemMirror(cacheDir, []string{all, hashicorp}, []string{example, acme}),
			},
		},
		{
			name: "filesystem mirror at another path is appended",
			user: cliconfig.ProviderInstallationMethods{
				cliconfig.NewProviderInstallationFilesystemMirror(userDir, nil, []string{acme}),
			},
			added: []cliconfig.ProviderInstallationMethod{
				cliconfig.NewProviderInstallationFilesystemMirror(cacheDir, []string{all}, nil),
			},
			want: cliconfig.ProviderInstallationMethods{
				cliconfig.NewProviderInstallationFilesystemMirror(userDir, nil, []string{acme}),
				cliconfig.NewProviderInstallationFilesystemMirror(cacheDir, []string{all}, nil),
			},
		},
		{
			name: "network mirror at the same URL merges its lists",
			user: cliconfig.ProviderInstallationMethods{
				cliconfig.NewProviderInstallationNetworkMirror(mirrorURL, []string{hashicorp}, []string{acme}),
			},
			added: []cliconfig.ProviderInstallationMethod{
				cliconfig.NewProviderInstallationNetworkMirror(mirrorURL, []string{all}, []string{acme, zeta}),
			},
			want: cliconfig.ProviderInstallationMethods{
				cliconfig.NewProviderInstallationNetworkMirror(mirrorURL, []string{all, hashicorp}, []string{acme, zeta}),
			},
		},
		{
			name: "network mirror at another URL is appended",
			user: cliconfig.ProviderInstallationMethods{
				cliconfig.NewProviderInstallationNetworkMirror(mirrorURL, []string{hashicorp}, nil),
			},
			added: []cliconfig.ProviderInstallationMethod{
				cliconfig.NewProviderInstallationNetworkMirror(otherURL, []string{all}, nil),
			},
			want: cliconfig.ProviderInstallationMethods{
				cliconfig.NewProviderInstallationNetworkMirror(mirrorURL, []string{hashicorp}, nil),
				cliconfig.NewProviderInstallationNetworkMirror(otherURL, []string{all}, nil),
			},
		},
		{
			name: "added direct merges into the user direct",
			user: cliconfig.ProviderInstallationMethods{
				cliconfig.NewProviderInstallationDirect([]string{hashicorp}, []string{acme}),
				cliconfig.NewProviderInstallationFilesystemMirror(userDir, nil, nil),
			},
			added: []cliconfig.ProviderInstallationMethod{
				cliconfig.NewProviderInstallationDirect([]string{all}, []string{example}),
			},
			want: cliconfig.ProviderInstallationMethods{
				cliconfig.NewProviderInstallationFilesystemMirror(userDir, nil, nil),
				cliconfig.NewProviderInstallationDirect([]string{all, hashicorp}, []string{example, acme}),
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, tc.want, tc.user.Merge(tc.added...))
		})
	}
}

// TestProviderInstallationMethodsMergeIntoCloneLeavesSourceUntouched pins that merging into a
// clone leaves the source methods unchanged. Every unit's generated CLI config merges the
// cache's methods into a clone of the same user config, so a shared list would collect the
// merges of every unit.
func TestProviderInstallationMethodsMergeIntoCloneLeavesSourceUntouched(t *testing.T) {
	t.Parallel()

	newUserMethods := func() cliconfig.ProviderInstallationMethods {
		return cliconfig.ProviderInstallationMethods{
			cliconfig.NewProviderInstallationFilesystemMirror("/cache", []string{"registry.opentofu.org/hashicorp/*"}, nil),
			cliconfig.NewProviderInstallationNetworkMirror(
				"https://mirror.example.test/providers/",
				nil,
				[]string{"registry.opentofu.org/acme/*"},
			),
			cliconfig.NewProviderInstallationDirect(nil, []string{"registry.opentofu.org/acme/*"}),
		}
	}

	source := newUserMethods()

	source.Clone().Merge(
		cliconfig.NewProviderInstallationFilesystemMirror("/cache", []string{"registry.opentofu.org/*/*"}, nil),
		cliconfig.NewProviderInstallationNetworkMirror("https://mirror.example.test/providers/", nil, []string{"example.com/*/*"}),
		cliconfig.NewProviderInstallationDirect([]string{"registry.opentofu.org/*/*"}, []string{"example.com/*/*"}),
	)

	assert.Equal(t, newUserMethods(), source)
}
