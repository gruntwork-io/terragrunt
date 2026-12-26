package config_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/gruntwork-io/terragrunt/internal/ctyhelper"
	"github.com/gruntwork-io/terragrunt/internal/engine"
	"github.com/gruntwork-io/terragrunt/internal/experiment"
	"github.com/gruntwork-io/terragrunt/internal/iacargs"
	"github.com/gruntwork-io/terragrunt/internal/strict/controls"
	"github.com/gruntwork-io/terragrunt/internal/telemetry"
	"github.com/gruntwork-io/terragrunt/internal/util"
	"github.com/gruntwork-io/terragrunt/internal/vendored/opentofu/upstream/lang/funcs"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/internal/vfs"
	"github.com/gruntwork-io/terragrunt/pkg/config"
	"github.com/gruntwork-io/terragrunt/test/helpers"
	"github.com/gruntwork-io/terragrunt/test/helpers/logger"
	"github.com/gruntwork-io/terragrunt/test/helpers/venvtest"
	"github.com/hashicorp/hcl/v2"
	"github.com/hashicorp/hcl/v2/hclsyntax"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zclconf/go-cty/cty"
	"golang.org/x/sync/errgroup"
)

func TestPathRelativeToInclude(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		include      map[string]config.IncludeConfig
		configPath   string
		expectedPath string
		params       []string
	}{
		{
			configPath: filepath.Join(
				helpers.RootFolder,
				"child",
				config.DefaultTerragruntConfigPath,
			),
			expectedPath: ".",
		},
		{
			include: map[string]config.IncludeConfig{
				"": {Path: filepath.Join("..", config.DefaultTerragruntConfigPath)},
			},
			configPath: filepath.Join(
				helpers.RootFolder,
				"child",
				config.DefaultTerragruntConfigPath,
			),
			expectedPath: "child",
		},
		{
			include: map[string]config.IncludeConfig{
				"": {Path: filepath.Join(helpers.RootFolder, config.DefaultTerragruntConfigPath)},
			},
			configPath: filepath.Join(
				helpers.RootFolder,
				"child",
				config.DefaultTerragruntConfigPath,
			),
			expectedPath: "child",
		},
		{
			include: map[string]config.IncludeConfig{
				"": {Path: filepath.Join("../../..", config.DefaultTerragruntConfigPath)},
			},
			configPath: filepath.Join(
				helpers.RootFolder,
				"child",
				"sub-child",
				"sub-sub-child",
				config.DefaultTerragruntConfigPath,
			),
			expectedPath: "child/sub-child/sub-sub-child",
		},
		{
			include: map[string]config.IncludeConfig{
				"": {Path: filepath.Join(helpers.RootFolder, config.DefaultTerragruntConfigPath)},
			},
			configPath: filepath.Join(
				helpers.RootFolder,
				"child",
				"sub-child",
				"sub-sub-child",
				config.DefaultTerragruntConfigPath,
			),
			expectedPath: "child/sub-child/sub-sub-child",
		},
		{
			include: map[string]config.IncludeConfig{
				"": {
					Path: filepath.Join("../..", "other-child", config.DefaultTerragruntConfigPath),
				},
			},
			configPath: filepath.Join(
				helpers.RootFolder,
				"child",
				"sub-child",
				config.DefaultTerragruntConfigPath,
			),
			expectedPath: "../child/sub-child",
		},
		{
			include: map[string]config.IncludeConfig{
				"": {Path: filepath.Join("../..", config.DefaultTerragruntConfigPath)},
			},
			configPath: filepath.Join(
				"..",
				"child",
				"sub-child",
				config.DefaultTerragruntConfigPath,
			),
			expectedPath: "child/sub-child",
		},
		{
			include: map[string]config.IncludeConfig{
				"root": {Path: filepath.Join("../..", config.DefaultTerragruntConfigPath)},
				"child": {
					Path: filepath.Join("../..", "other-child", config.DefaultTerragruntConfigPath),
				},
			},
			params: []string{"child"},
			configPath: filepath.Join(
				"..",
				"child",
				"sub-child",
				config.DefaultTerragruntConfigPath,
			),
			expectedPath: "../child/sub-child",
		},
	}

	for _, tc := range testCases {
		trackInclude := getTrackIncludeFromTestData(tc.include, tc.params, tc.configPath)
		l := logger.CreateLogger()
		v := venvtest.NewWithOSFS()
		ctx, pctx := newTestParsingContext(t, tc.configPath)
		pctx = pctx.WithTrackInclude(trackInclude)
		actualPath, actualErr := config.PathRelativeToInclude(ctx, l, v, pctx, tc.params)
		actualPath = filepath.ToSlash(actualPath)

		require.NoError(
			t,
			actualErr,
			"For include %v and configPath %v, unexpected error: %v",
			tc.include,
			tc.configPath,
			actualErr,
		)
		assert.Equal(
			t,
			tc.expectedPath,
			actualPath,
			"For include %v and configPath %v",
			tc.include,
			tc.configPath,
		)
	}
}

func TestPathRelativeFromInclude(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		include      map[string]config.IncludeConfig
		configPath   string
		expectedPath string
		params       []string
	}{
		{
			configPath: filepath.Join(
				helpers.RootFolder,
				"child",
				config.DefaultTerragruntConfigPath,
			),
			expectedPath: ".",
		},
		{
			include: map[string]config.IncludeConfig{
				"": {Path: filepath.Join("..", config.DefaultTerragruntConfigPath)},
			},
			configPath: filepath.Join(
				helpers.RootFolder,
				"child",
				config.DefaultTerragruntConfigPath,
			),
			expectedPath: "..",
		},
		{
			include: map[string]config.IncludeConfig{
				"": {Path: filepath.Join(helpers.RootFolder, config.DefaultTerragruntConfigPath)},
			},
			configPath: filepath.Join(
				helpers.RootFolder,
				"child",
				config.DefaultTerragruntConfigPath,
			),
			expectedPath: "..",
		},
		{
			include: map[string]config.IncludeConfig{
				"": {Path: filepath.Join("../../..", config.DefaultTerragruntConfigPath)},
			},
			configPath: filepath.Join(
				helpers.RootFolder,
				"child",
				"sub-child",
				"sub-sub-child",
				config.DefaultTerragruntConfigPath,
			),
			expectedPath: "../../..",
		},
		{
			include: map[string]config.IncludeConfig{
				"": {Path: filepath.Join(helpers.RootFolder, config.DefaultTerragruntConfigPath)},
			},
			configPath: filepath.Join(
				helpers.RootFolder,
				"child",
				"sub-child",
				"sub-sub-child",
				config.DefaultTerragruntConfigPath,
			),
			expectedPath: "../../..",
		},
		{
			include: map[string]config.IncludeConfig{
				"": {
					Path: filepath.Join("../..", "other-child", config.DefaultTerragruntConfigPath),
				},
			},
			configPath: filepath.Join(
				helpers.RootFolder,
				"child",
				"sub-child",
				config.DefaultTerragruntConfigPath,
			),
			expectedPath: "../../other-child",
		},
		{
			include: map[string]config.IncludeConfig{
				"": {Path: filepath.Join("../..", config.DefaultTerragruntConfigPath)},
			},
			configPath: filepath.Join(
				"..",
				"child",
				"sub-child",
				config.DefaultTerragruntConfigPath,
			),
			expectedPath: "../..",
		},
		{
			include: map[string]config.IncludeConfig{
				"root": {Path: filepath.Join("../..", config.DefaultTerragruntConfigPath)},
				"child": {
					Path: filepath.Join("../..", "other-child", config.DefaultTerragruntConfigPath),
				},
			},
			params: []string{"child"},
			configPath: filepath.Join(
				helpers.RootFolder,
				"child",
				"sub-child",
				config.DefaultTerragruntConfigPath,
			),
			expectedPath: "../../other-child",
		},
	}

	for _, tc := range testCases {
		trackInclude := getTrackIncludeFromTestData(tc.include, tc.params, tc.configPath)
		l := logger.CreateLogger()
		v := venvtest.NewWithOSFS()
		ctx, pctx := newTestParsingContext(t, tc.configPath)
		pctx = pctx.WithTrackInclude(trackInclude)
		actualPath, actualErr := config.PathRelativeFromInclude(ctx, l, v, pctx, tc.params)
		actualPath = filepath.ToSlash(actualPath)

		require.NoError(
			t,
			actualErr,
			"For include %v and configPath %v, unexpected error: %v",
			tc.include,
			tc.configPath,
			actualErr,
		)
		assert.Equal(
			t,
			tc.expectedPath,
			actualPath,
			"For include %v and configPath %v",
			tc.include,
			tc.configPath,
		)
	}
}

func absPath(t *testing.T, path string) string {
	t.Helper()

	if filepath.IsAbs(path) {
		return filepath.Clean(path)
	}

	absPath, err := filepath.Abs(path)
	require.NoError(t, err)

	return filepath.Clean(absPath)
}

func TestFindInParentFolders(t *testing.T) {
	t.Parallel()

	expectParentFileNotFound := func(t *testing.T, err error) {
		t.Helper()
		require.ErrorAs(t, err, new(config.ParentFileNotFoundError))
	}

	testCases := []struct {
		expectErr         func(t *testing.T, err error)
		configPath        string
		name              string
		expectedPath      string
		params            []string
		maxFoldersToCheck int
	}{
		{
			name:   "simple-lookup",
			params: []string{"root.hcl"},
			configPath: absPath(
				t,
				filepath.Join(
					"../..",
					"test",
					"fixtures",
					"parent-folders",
					"terragrunt-in-root",
					"child",
					config.DefaultTerragruntConfigPath,
				),
			),
			expectedPath: absPath(
				t,
				"../../test/fixtures/parent-folders/terragrunt-in-root/root.hcl",
			),
		},
		{
			name:   "nested-lookup",
			params: []string{"root.hcl"},
			configPath: absPath(
				t,
				filepath.Join(
					"../..",
					"test",
					"fixtures",
					"parent-folders",
					"terragrunt-in-root",
					"child",
					"sub-child",
					"sub-sub-child",
					config.DefaultTerragruntConfigPath,
				),
			),
			expectedPath: absPath(
				t,
				"../../test/fixtures/parent-folders/terragrunt-in-root/root.hcl",
			),
		},
		{
			name:   "lookup-with-max-folders",
			params: []string{"root.hcl"},
			configPath: absPath(
				t,
				filepath.Join(
					"../..",
					"test",
					"fixtures",
					"parent-folders",
					"no-terragrunt-in-root",
					"child",
					"sub-child",
					config.DefaultTerragruntConfigPath,
				),
			),
			maxFoldersToCheck: 3,
			expectErr:         expectParentFileNotFound,
		},
		{
			name:   "multiple-terragrunt-in-parents",
			params: []string{"root.hcl"},
			configPath: absPath(
				t,
				filepath.Join(
					"../..",
					"test",
					"fixtures",
					"parent-folders",
					"multiple-terragrunt-in-parents",
					"child",
					config.DefaultTerragruntConfigPath,
				),
			),
			expectedPath: absPath(
				t,
				"../../test/fixtures/parent-folders/multiple-terragrunt-in-parents/root.hcl",
			),
		},
		{
			name:   "multiple-terragrunt-in-parents-under-child",
			params: []string{"root.hcl"},
			configPath: absPath(
				t,
				filepath.Join(
					"../..",
					"test",
					"fixtures",
					"parent-folders",
					"multiple-terragrunt-in-parents",
					"child",
					"sub-child",
					config.DefaultTerragruntConfigPath,
				),
			),
			expectedPath: absPath(
				t,
				"../../test/fixtures/parent-folders/multiple-terragrunt-in-parents/child/root.hcl",
			),
		},
		{
			name:   "multiple-terragrunt-in-parents-under-sub-child",
			params: []string{"root.hcl"},
			configPath: absPath(
				t,
				filepath.Join(
					"../..",
					"test",
					"fixtures",
					"parent-folders",
					"multiple-terragrunt-in-parents",
					"child",
					"sub-child",
					"sub-sub-child",
					config.DefaultTerragruntConfigPath,
				),
			),
			expectedPath: absPath(
				t,
				"../../test/fixtures/parent-folders/multiple-terragrunt-in-parents/child/sub-child/root.hcl",
			),
		},
		{
			name:   "parent-file-that-isnt-terragrunt",
			params: []string{"foo.txt"},
			configPath: absPath(
				t,
				filepath.Join(
					"../..",
					"test",
					"fixtures",
					"parent-folders",
					"other-file-names",
					"child",
					config.DefaultTerragruntConfigPath,
				),
			),
			expectedPath: absPath(t, "../../test/fixtures/parent-folders/other-file-names/foo.txt"),
		},
		{
			name:   "parent-file-that-isnt-terragrunt-in-another-subfolder",
			params: []string{"common/foo.txt"},
			configPath: absPath(
				t,
				filepath.Join(
					"../..",
					"test",
					"fixtures",
					"parent-folders",
					"in-another-subfolder",
					"live",
					config.DefaultTerragruntConfigPath,
				),
			),
			expectedPath: absPath(
				t,
				"../../test/fixtures/parent-folders/in-another-subfolder/common/foo.txt",
			),
		},
		{
			name:   "parent-file-that-isnt-terragrunt-in-another-subfolder-with-params",
			params: []string{"tfwork"},
			configPath: absPath(
				t,
				filepath.Join(
					"../..",
					"test",
					"fixtures",
					"parent-folders",
					"with-params",
					"tfwork",
					"tg",
					config.DefaultTerragruntConfigPath,
				),
			),
			expectedPath: absPath(t, "../../test/fixtures/parent-folders/with-params/tfwork"),
		},
		{
			name:       "not-found",
			configPath: "/",
			expectErr:  expectParentFileNotFound,
		},
		{
			name:       "not-found-with-path",
			configPath: "/fake/path",
			expectErr:  expectParentFileNotFound,
		},
		{
			name:         "fallback",
			params:       []string{"foo.txt", "fallback.txt"},
			configPath:   "/fake/path",
			expectedPath: "fallback.txt",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			l := logger.CreateLogger()
			v := venvtest.NewWithOSFS()
			ctx, pctx := newTestParsingContext(t, tc.configPath)

			if tc.maxFoldersToCheck != 0 {
				pctx.MaxFoldersToCheck = tc.maxFoldersToCheck
			}

			actualPath, actualErr := config.FindInParentFolders(ctx, l, v, pctx, tc.params)
			if tc.expectErr != nil {
				require.Error(t, actualErr)
				tc.expectErr(t, actualErr)

				return
			}

			require.NoError(t, actualErr)
			assert.Equal(t, tc.expectedPath, actualPath)
		})
	}
}

func TestFindInParentFoldersRootTerragruntHCLStrictControl(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		symlinks map[string]string
		name     string
		param    string
		files    []string
		want     rootTerragruntHCLWant
		strict   bool
	}{
		{
			name:   "terragrunt.hcl as a path under the strict control",
			files:  []string{config.DefaultTerragruntConfigPath},
			param:  "./terragrunt.hcl",
			strict: true,
			want:   rootTerragruntHCLWant{outcome: rootRejected},
		},
		{
			name:  "terragrunt.hcl as a path with the control disabled",
			files: []string{config.DefaultTerragruntConfigPath},
			param: "./terragrunt.hcl",
			want:  rootTerragruntHCLWant{path: config.DefaultTerragruntConfigPath, outcome: rootWarned},
		},
		{
			name:   "terragrunt.hcl in a subdirectory under the strict control",
			files:  []string{subConfigPath},
			param:  subConfigPath,
			strict: true,
			want:   rootTerragruntHCLWant{path: subConfigPath},
		},
		{
			name:  "terragrunt.hcl in a subdirectory with the control disabled",
			files: []string{subConfigPath},
			param: subConfigPath,
			want:  rootTerragruntHCLWant{path: subConfigPath},
		},
		{
			name:   "terragrunt.hcl through a parent directory under the strict control",
			files:  []string{parentConfigPath},
			param:  parentConfigPath,
			strict: true,
			want:   rootTerragruntHCLWant{outcome: rootRejected},
		},
		{
			name:  "terragrunt.hcl through a parent directory with the control disabled",
			files: []string{parentConfigPath},
			param: parentConfigPath,
			want:  rootTerragruntHCLWant{path: parentConfigPath, outcome: rootWarned},
		},
		{
			name:   "another unit's terragrunt.hcl through a parent directory under the strict control",
			files:  []string{"../" + subConfigPath},
			param:  "../" + subConfigPath,
			strict: true,
			want:   rootTerragruntHCLWant{path: "../" + subConfigPath},
		},
		{
			name:   "differently cased name distinct from terragrunt.hcl under the strict control",
			files:  []string{config.DefaultTerragruntConfigPath, otherCaseConfigName},
			param:  otherCaseConfigName,
			strict: true,
			want:   rootTerragruntHCLWant{path: otherCaseConfigName},
		},
		{
			name:  "differently cased name distinct from terragrunt.hcl with the control disabled",
			files: []string{config.DefaultTerragruntConfigPath, otherCaseConfigName},
			param: otherCaseConfigName,
			want:  rootTerragruntHCLWant{path: otherCaseConfigName},
		},
		{
			name:     "differently cased symlink to terragrunt.hcl under the strict control",
			files:    []string{config.DefaultTerragruntConfigPath},
			symlinks: map[string]string{otherCaseConfigName: config.DefaultTerragruntConfigPath},
			param:    otherCaseConfigName,
			strict:   true,
			want:     rootTerragruntHCLWant{outcome: rootRejected},
		},
		{
			name:     "differently cased symlink to terragrunt.hcl with the control disabled",
			files:    []string{config.DefaultTerragruntConfigPath},
			symlinks: map[string]string{otherCaseConfigName: config.DefaultTerragruntConfigPath},
			param:    otherCaseConfigName,
			want:     rootTerragruntHCLWant{path: otherCaseConfigName, outcome: rootWarned},
		},
		{
			name:     "differently cased symlink in a subdirectory under the strict control",
			files:    []string{subConfigPath},
			symlinks: map[string]string{"sub/TERRAGRUNT.HCL": subConfigPath},
			param:    "sub/TERRAGRUNT.HCL",
			strict:   true,
			want:     rootTerragruntHCLWant{path: "sub/TERRAGRUNT.HCL"},
		},
		{
			name:     "differently cased symlink to terragrunt.hcl elsewhere under the strict control",
			files:    []string{"other/terragrunt.hcl"},
			symlinks: map[string]string{otherCaseConfigName: "other/terragrunt.hcl"},
			param:    otherCaseConfigName,
			strict:   true,
			want:     rootTerragruntHCLWant{outcome: rootRejected},
		},
		{
			name:     "differently cased symlink to another file under the strict control",
			files:    []string{config.RecommendedParentConfigName},
			symlinks: map[string]string{otherCaseConfigName: config.RecommendedParentConfigName},
			param:    otherCaseConfigName,
			strict:   true,
			want:     rootTerragruntHCLWant{path: otherCaseConfigName},
		},
		{
			name:   "another file name under the strict control",
			files:  []string{config.RecommendedParentConfigName},
			param:  config.RecommendedParentConfigName,
			strict: true,
			want:   rootTerragruntHCLWant{path: config.RecommendedParentConfigName},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			root := venvtest.Root("/live")
			files := make(map[string]string, len(tc.files))

			for _, name := range tc.files {
				files[name] = name
			}

			fsys := venvtest.NewFS(t, root, files)

			for link, target := range tc.symlinks {
				require.NoError(t, vfs.Symlink(fsys, filepath.Join(root, target), filepath.Join(root, link)))
			}

			want := tc.want
			if want.path != "" {
				want.path = filepath.Join(root, want.path)
			}

			assertRootTerragruntHCLLookup(t, venv.MemVenv().WithFS(fsys), root, tc.param, tc.strict, want)
		})
	}
}

func TestFindInParentFoldersRootTerragruntHCLOtherCaseOnOS(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name    string
		dir     string
		outcome rootLookupOutcome
		strict  bool
	}{
		{name: "under the strict control", strict: true, outcome: rootRejected},
		{name: "with the control disabled", outcome: rootWarned},
		{name: "in a subdirectory under the strict control", dir: "sub", strict: true, outcome: rootFound},
		{name: "in a subdirectory with the control disabled", dir: "sub", outcome: rootFound},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			fsys := vfs.NewOSFS()
			root := t.TempDir()
			dir := filepath.Join(root, tc.dir)

			require.NoError(t, vfs.WriteFile(fsys, filepath.Join(dir, config.DefaultTerragruntConfigPath), nil, 0o644))

			otherCase := filepath.Join(dir, otherCaseConfigName)

			if !vfs.Exists(fsys, otherCase) {
				require.NoError(t, vfs.Link(fsys, filepath.Join(dir, config.DefaultTerragruntConfigPath), otherCase))
			}

			want := rootTerragruntHCLWant{outcome: tc.outcome}
			if tc.outcome != rootRejected {
				want.path = otherCase
			}

			param := filepath.Join(tc.dir, otherCaseConfigName)

			assertRootTerragruntHCLLookup(t, venv.MemVenv().WithFS(fsys), root, param, tc.strict, want)
		})
	}
}

func TestFindInParentFoldersWithStackFile(t *testing.T) {
	t.Parallel()

	tempDir := helpers.TmpDirWOSymlinks(t)

	regionHclPath := filepath.Join(tempDir, "region.hcl")
	regionHclContent := `locals {
  aws_region = "us-east-1"
}`
	err := os.WriteFile(regionHclPath, []byte(regionHclContent), 0644)
	require.NoError(t, err)

	stackDir := filepath.Join(tempDir, "stack")
	err = os.MkdirAll(stackDir, 0755)
	require.NoError(t, err)

	stackHclPath := filepath.Join(stackDir, "terragrunt.stack.hcl")
	stackHclContent := `locals {
  regions_vars = read_terragrunt_config(find_in_parent_folders("region.hcl"))
  region       = local.regions_vars.locals.aws_region
}

unit "test" {
  source = "."
  path   = "test"
}`
	err = os.WriteFile(stackHclPath, []byte(stackHclContent), 0644)
	require.NoError(t, err)

	l := logger.CreateLogger()
	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, stackHclPath)
	pctx.WorkingDir = tempDir

	stackConfig, err := config.ReadStackConfigFile(ctx, l, v, new(config.Store), pctx, stackHclPath)
	require.NoError(t, err)
	require.NotNil(t, stackConfig)

	region, exists := stackConfig.Locals["region"]
	require.True(t, exists, "Expected 'region' local to be parsed")
	require.Equal(t, "us-east-1", region)
}

func TestFindInParentFoldersSharedRunContext(t *testing.T) {
	t.Parallel()

	tempDir := helpers.TmpDirWOSymlinks(t)
	rootHclPath := filepath.Join(tempDir, "root.hcl")
	require.NoError(t, os.WriteFile(rootHclPath, nil, 0644))

	first := filepath.Join(tempDir, "region", "unit-a", config.DefaultTerragruntConfigPath)
	second := filepath.Join(tempDir, "region", "unit-b", config.DefaultTerragruntConfigPath)

	for _, configPath := range []string{first, second} {
		require.NoError(t, os.MkdirAll(filepath.Dir(configPath), 0755))
	}

	l := logger.CreateLogger()
	v := venvtest.NewWithOSFS()
	baseCtx, pctx := newTestParsingContext(t, first)
	ctx := config.WithCaches(baseCtx)

	firstPath, err := config.FindInParentFolders(ctx, l, v, pctx, []string{"root.hcl"})
	require.NoError(t, err)
	assert.Equal(t, rootHclPath, firstPath)

	// The sibling shares every ancestor with the first unit, so it reads the
	// probes the first unit recorded rather than re-running them.
	pctx.TerragruntConfigPath = second

	secondPath, err := config.FindInParentFolders(ctx, l, v, pctx, []string{"root.hcl"})
	require.NoError(t, err)
	assert.Equal(t, rootHclPath, secondPath)

	// A nearer root.hcl appearing after the ancestor was probed is picked up by
	// the next run, since the probes live only as long as one run's context.
	nearerPath := filepath.Join(tempDir, "region", "root.hcl")
	require.NoError(t, os.WriteFile(nearerPath, nil, 0644))

	nextRunPath, err := config.FindInParentFolders(
		config.WithCaches(baseCtx),
		l,
		v,
		pctx,
		[]string{"root.hcl"},
	)
	require.NoError(t, err)
	assert.Equal(t, nearerPath, nextRunPath)
}

func TestFindInParentFoldersSharedRunContextWithRacing(t *testing.T) {
	t.Parallel()

	tempDir := helpers.TmpDirWOSymlinks(t)
	rootHclPath := filepath.Join(tempDir, "root.hcl")
	require.NoError(t, os.WriteFile(rootHclPath, nil, 0644))

	const units = 32

	configPaths := make([]string, units)

	for i := range units {
		unitDir := filepath.Join(tempDir, "account", "region", "unit-"+strconv.Itoa(i))
		require.NoError(t, os.MkdirAll(unitDir, 0755))

		configPaths[i] = filepath.Join(unitDir, config.DefaultTerragruntConfigPath)
	}

	l := logger.CreateLogger()
	v := venvtest.NewWithOSFS()
	baseCtx, basePctx := newTestParsingContext(t, configPaths[0])
	ctx := config.WithCaches(baseCtx)

	group, groupCtx := errgroup.WithContext(ctx)

	for _, configPath := range configPaths {
		group.Go(func() error {
			pctx := basePctx.Clone()
			pctx.TerragruntConfigPath = configPath

			found, err := config.FindInParentFolders(groupCtx, l, v, pctx, []string{"root.hcl"})
			if err != nil {
				return err
			}

			if found != rootHclPath {
				return fmt.Errorf("got %q, want %q", found, rootHclPath)
			}

			return nil
		})
	}

	require.NoError(t, group.Wait())
}

func TestResolveTerragruntInterpolation(t *testing.T) {
	t.Parallel()

	root := t.TempDir()

	testCases := []struct {
		parent            string
		str               string
		configPath        string
		expectedOut       string
		expectedErr       string
		maxFoldersToCheck int
	}{
		{
			str: "terraform { source = path_relative_to_include() }",
			configPath: filepath.Join(
				root,
				"child",
				config.DefaultTerragruntConfigPath,
			),
			expectedOut: ".",
		},
		{
			str:    `include "root" { path = "../` + config.DefaultTerragruntConfigPath + `" }`,
			parent: "terraform { source = path_relative_to_include() }",
			configPath: filepath.Join(
				root,
				"child",
				config.DefaultTerragruntConfigPath,
			),
			expectedOut: "child",
		},
		{
			str: "terraform { source = find_in_parent_folders(\"root.hcl\") }",
			configPath: absPath(
				t,
				filepath.Join(
					"../..",
					"test",
					"fixtures",
					"parent-folders",
					"terragrunt-in-root",
					"child",
					"sub-child",
					config.DefaultTerragruntConfigPath,
				),
			),
			expectedOut: absPath(
				t,
				"../../test/fixtures/parent-folders/terragrunt-in-root/root.hcl",
			),
		},
		{
			str: "terraform { source = find_in_parent_folders(\"root.hcl\") }",
			configPath: absPath(
				t,
				filepath.Join(
					"../..",
					"test",
					"fixtures",
					"parent-folders",
					"terragrunt-in-root",
					"child",
					"sub-child",
					config.DefaultTerragruntConfigPath,
				),
			),
			expectedErr:       "ParentFileNotFoundError",
			maxFoldersToCheck: 1,
		},
		{
			str: "terraform { source = find_in_parent_folders(\"root.hcl\") }",
			configPath: absPath(
				t,
				filepath.Join(
					"../..",
					"test",
					"fixtures",
					"parent-folders",
					"no-terragrunt-in-root",
					"child",
					"sub-child",
					config.DefaultTerragruntConfigPath,
				),
			),
			expectedErr:       "ParentFileNotFoundError",
			maxFoldersToCheck: 3,
		},
	}

	for _, tc := range testCases {
		// The following is necessary to make sure tc's values don't
		// get updated due to concurrency within the scope of t.Run(..) below
		t.Run(fmt.Sprintf("%s--%s", tc.str, tc.configPath), func(t *testing.T) {
			t.Parallel()

			l := logger.CreateLogger()
			v := venvtest.NewWithOSFS()
			ctx, pctx := newTestParsingContext(t, tc.configPath)

			if tc.maxFoldersToCheck != 0 {
				pctx.MaxFoldersToCheck = tc.maxFoldersToCheck
			}

			if tc.parent != "" {
				parentPath := filepath.Join(filepath.Dir(filepath.Dir(tc.configPath)), config.DefaultTerragruntConfigPath)
				v = withConfigFile(t, v, parentPath, tc.parent)
			}

			s := new(config.Store)

			actualOut, actualErr := resolveRunConfigString(t, ctx, l, v, s, pctx, tc.configPath, tc.str)
			if tc.expectedErr != "" {
				require.Error(t, actualErr)
				assert.Contains(t, actualErr.Error(), tc.expectedErr)
			} else {
				require.NoError(t, actualErr)
				assert.NotNil(t, actualOut)
				assert.NotNil(t, actualOut.Terraform)
				assert.NotNil(t, actualOut.Terraform.Source)
				assert.Equal(t, tc.expectedOut, *actualOut.Terraform.Source)
			}
		})
	}
}

func TestResolveEnvInterpolationConfigString(t *testing.T) {
	t.Parallel()

	root := t.TempDir()

	testCases := []struct {
		env         map[string]string
		str         string
		configPath  string
		expectedOut string
		expectedErr string
	}{
		{
			str:         `iam_role = "foo/${get_env()}/bar"`,
			configPath:  filepath.Join(root, "child", config.DefaultTerragruntConfigPath),
			expectedErr: "InvalidGetEnvParamsError",
		},
		{
			str:         `iam_role = "foo/${get_env("","")}/bar"`,
			configPath:  filepath.Join(root, "child", config.DefaultTerragruntConfigPath),
			expectedErr: "InvalidEnvParamNameError",
		},
		{
			str:         `iam_role = get_env()`,
			configPath:  filepath.Join(root, "child", config.DefaultTerragruntConfigPath),
			expectedErr: "InvalidGetEnvParamsError",
		},
		{
			str:         `iam_role = get_env("TEST_VAR_1", "TEST_VAR_2", "TEST_VAR_3")`,
			configPath:  filepath.Join(root, "child", config.DefaultTerragruntConfigPath),
			expectedErr: "InvalidGetEnvParamsError",
		},
		{
			str:         `iam_role = get_env("TEST_ENV_TERRAGRUNT_VAR")`,
			configPath:  filepath.Join(root, "child", config.DefaultTerragruntConfigPath),
			expectedOut: "SOMETHING",
			env:         map[string]string{"TEST_ENV_TERRAGRUNT_VAR": "SOMETHING"},
		},
		{
			str:         `iam_role = get_env("SOME_VAR", "SOME_VALUE")`,
			configPath:  filepath.Join(root, "child", config.DefaultTerragruntConfigPath),
			expectedOut: "SOME_VALUE",
		},
		{
			str:         `iam_role = "foo/${get_env("TEST_ENV_TERRAGRUNT_HIT","")}/bar"`,
			configPath:  filepath.Join(root, "child", config.DefaultTerragruntConfigPath),
			expectedOut: "foo//bar",
			env:         map[string]string{"TEST_ENV_TERRAGRUNT_OTHER": "SOMETHING"},
		},
		{
			str:         `iam_role = "foo/${get_env("TEST_ENV_TERRAGRUNT_HIT","DEFAULT")}/bar"`,
			configPath:  filepath.Join(root, "child", config.DefaultTerragruntConfigPath),
			expectedOut: "foo/DEFAULT/bar",
			env:         map[string]string{"TEST_ENV_TERRAGRUNT_OTHER": "SOMETHING"},
		},
		{
			str:         `iam_role = "foo/${get_env("TEST_ENV_TERRAGRUNT_VAR")}/bar"`,
			configPath:  filepath.Join(root, "child", config.DefaultTerragruntConfigPath),
			expectedOut: "foo/SOMETHING/bar",
			env:         map[string]string{"TEST_ENV_TERRAGRUNT_VAR": "SOMETHING"},
		},
	}

	for _, tc := range testCases {
		// The following is necessary to make sure tc's values don't
		// get updated due to concurrency within the scope of t.Run(..) below
		t.Run(tc.str, func(t *testing.T) {
			t.Parallel()

			l := logger.CreateLogger()
			v := venvtest.NewWithOSFS()
			ctx, pctx := newTestParsingContext(t, tc.configPath)

			if tc.env != nil {
				v.Env = tc.env
			}

			s := new(config.Store)

			actualOut, actualErr := resolveRunConfigString(t, ctx, l, v, s, pctx, tc.configPath, tc.str)
			if tc.expectedErr != "" {
				require.Error(t, actualErr)
				assert.Contains(t, actualErr.Error(), tc.expectedErr)
			} else {
				require.NoError(t, actualErr)
				assert.Equal(t, tc.expectedOut, actualOut.IamRole)
			}
		})
	}
}

func TestResolveCommandsInterpolationConfigString(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		str              string
		configPath       string
		expectedFooInput []string
	}{
		{
			str:              "inputs = { foo = get_terraform_commands_that_need_locking() }",
			configPath:       config.DefaultTerragruntConfigPath,
			expectedFooInput: config.TerraformCommandsNeedLocking,
		},
		{
			str:              `inputs = { foo = get_terraform_commands_that_need_vars() }`,
			configPath:       config.DefaultTerragruntConfigPath,
			expectedFooInput: config.TerraformCommandsNeedVars,
		},
		{
			str:              "inputs = { foo = get_terraform_commands_that_need_parallelism() }",
			configPath:       config.DefaultTerragruntConfigPath,
			expectedFooInput: config.TerraformCommandsNeedParallelism,
		},
	}

	for _, tc := range testCases {
		// The following is necessary to make sure tc's values don't
		// get updated due to concurrency within the scope of t.Run(..) below
		t.Run(tc.str, func(t *testing.T) {
			t.Parallel()

			l := logger.CreateLogger()
			v := venvtest.NewWithOSFS()
			ctx, pctx := newTestParsingContext(t, tc.configPath)
			s := new(config.Store)

			actualOut, actualErr := resolveRunConfigString(t, ctx, l, v, s, pctx, tc.configPath, tc.str)
			require.NoError(t, actualErr)

			assert.NotNil(t, actualOut)

			inputs := actualOut.Inputs
			assert.NotNil(t, inputs)

			foo, containsFoo := inputs["foo"]
			assert.True(t, containsFoo)

			fooSlice := toStringSlice(t, foo)

			assert.Equal(t, tc.expectedFooInput, fooSlice)
		})
	}
}

func TestResolveCliArgsInterpolationConfigString(t *testing.T) {
	t.Parallel()

	for _, cliArgs := range [][]string{nil, {}, {"apply"}, {"plan", "-out=planfile"}} {
		expectedFooInput := cliArgs
		// Expecting nil to be returned for get_terraform_cli_args() call for
		// either nil or empty array of input args
		if len(cliArgs) == 0 {
			expectedFooInput = nil
		}

		str := "inputs = { foo = get_terraform_cli_args() }"
		t.Run(str, func(t *testing.T) {
			t.Parallel()

			l := logger.CreateLogger()
			v := venvtest.NewWithOSFS()
			ctx, pctx := newTestParsingContext(t, config.DefaultTerragruntConfigPath)

			pctx.TerraformCliArgs = iacargs.New(cliArgs...)

			actualOut, actualErr := resolveRunConfigString(t, ctx, l, v, new(config.Store), pctx, "mock-path-for-test.hcl", str)
			require.NoError(t, actualErr, "For string '%s', unexpected error: %v", str, actualErr)

			assert.NotNil(t, actualOut)

			inputs := actualOut.Inputs
			assert.NotNil(t, inputs)

			foo, containsFoo := inputs["foo"]
			assert.True(t, containsFoo)

			fooSlice := toStringSlice(t, foo)
			assert.Equal(t, expectedFooInput, fooSlice, "For string '%s'", str)
		})
	}
}

func toStringSlice(t *testing.T, value any) []string {
	t.Helper()

	if value == nil {
		return nil
	}

	asInterfaceSlice, isInterfaceSlice := value.([]any)
	assert.True(t, isInterfaceSlice)

	// TODO: See if this logic is desired
	if len(asInterfaceSlice) == 0 {
		return nil
	}

	var out = make([]string, 0, len(asInterfaceSlice))
	for _, item := range asInterfaceSlice {
		asStr, isStr := item.(string)
		assert.True(t, isStr)

		out = append(out, asStr)
	}

	return out
}

func TestGetTerragruntDirAbsPath(t *testing.T) {
	t.Parallel()

	testGetTerragruntDir(t, venvtest.Root("/foo/bar/terragrunt.hcl"), venvtest.Root("/foo/bar"))
}

func TestGetTerragruntDirRelPath(t *testing.T) {
	t.Parallel()

	testGetTerragruntDir(t, "foo/bar/terragrunt.hcl", filepath.Join("foo", "bar"))
}

func testGetTerragruntDir(t *testing.T, configPath string, expectedPath string) {
	t.Helper()

	l := logger.CreateLogger()
	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, configPath)
	actualPath, err := config.GetTerragruntDir(ctx, l, v, pctx)

	require.NoError(t, err, "Unexpected error: %v", err)
	assert.Equal(t, expectedPath, actualPath)
}

// newMemTestDir returns an in-memory venv and a root path for a test's config tree, so a
// test that builds one never touches the real filesystem.
//
// The path comes from TempDir because it is absolute on every platform, which a hand-rolled
// "/name" is not on Windows. Nothing is written to it on disk.
func newMemTestDir(tb testing.TB) (*venv.Venv, string) {
	tb.Helper()

	return venv.MemVenv(), tb.TempDir()
}

// newTestParsingContext creates a ParsingContext for configPath with the defaults
// NewTerragruntOptionsForTest and configbridge.populateFromOpts would set.
func newTestParsingContext(tb testing.TB, configPath string) (context.Context, *config.ParsingContext) {
	tb.Helper()

	ctx := config.WithCaches(tb.Context())
	pctx := config.NewParsingContext(config.WithStrictControls(controls.New()))

	workingDir, downloadDir := util.DefaultWorkingAndDownloadDirs(configPath)

	pctx.TerragruntConfigPath = configPath
	pctx.WorkingDir = workingDir
	pctx.RootWorkingDir = workingDir
	pctx.DownloadDir = downloadDir
	pctx.TFPath = "tofu"
	pctx.AutoInit = true
	pctx.SourceMap = map[string]string{}
	pctx.TerraformCliArgs = iacargs.New()
	pctx.MaxFoldersToCheck = 100
	pctx.Experiments = experiment.NewExperiments()
	pctx.Telemetry = new(telemetry.Options)
	pctx.EngineOptions = new(engine.EngineOptions)
	pctx.FeatureFlags = map[string]string{}

	return ctx, pctx
}

func TestGetParentTerragruntDir(t *testing.T) {
	t.Parallel()

	currentDir, err := os.Getwd()
	require.NoError(t, err, "Could not get current working dir: %v", err)

	parentDir := filepath.Dir(currentDir)

	testCases := []struct {
		include      map[string]config.IncludeConfig
		configPath   string
		expectedPath string
		params       []string
	}{
		{
			configPath: filepath.Join(
				helpers.RootFolder,
				"child",
				config.DefaultTerragruntConfigPath,
			),
			expectedPath: filepath.Join(helpers.RootFolder, "child"),
		},
		{
			include: map[string]config.IncludeConfig{
				"": {Path: filepath.Join("..", config.DefaultTerragruntConfigPath)},
			},
			configPath: filepath.Join(
				helpers.RootFolder,
				"child",
				config.DefaultTerragruntConfigPath,
			),
			expectedPath: filepath.Clean(helpers.RootFolder),
		},
		{
			include: map[string]config.IncludeConfig{
				"": {Path: filepath.Join(helpers.RootFolder, config.DefaultTerragruntConfigPath)},
			},
			configPath: filepath.Join(
				helpers.RootFolder,
				"child",
				config.DefaultTerragruntConfigPath,
			),
			expectedPath: filepath.Clean(helpers.RootFolder),
		},
		{
			include: map[string]config.IncludeConfig{
				"": {Path: filepath.Join("../../..", config.DefaultTerragruntConfigPath)},
			},
			configPath: filepath.Join(
				helpers.RootFolder,
				"child",
				"sub-child",
				"sub-sub-child",
				config.DefaultTerragruntConfigPath,
			),
			expectedPath: filepath.Clean(helpers.RootFolder),
		},
		{
			include: map[string]config.IncludeConfig{
				"": {Path: filepath.Join(helpers.RootFolder, config.DefaultTerragruntConfigPath)},
			},
			configPath: filepath.Join(
				helpers.RootFolder,
				"child",
				"sub-child",
				"sub-sub-child",
				config.DefaultTerragruntConfigPath,
			),
			expectedPath: filepath.Clean(helpers.RootFolder),
		},
		{
			include: map[string]config.IncludeConfig{
				"": {
					Path: filepath.Join("../..", "other-child", config.DefaultTerragruntConfigPath),
				},
			},
			configPath: filepath.Join(
				helpers.RootFolder,
				"child",
				"sub-child",
				config.DefaultTerragruntConfigPath,
			),
			expectedPath: filepath.Clean(filepath.VolumeName(parentDir) + "/other-child"),
		},
		{
			include: map[string]config.IncludeConfig{
				"": {Path: filepath.Join("../..", config.DefaultTerragruntConfigPath)},
			},
			configPath: filepath.Join(
				"..",
				"child",
				"sub-child",
				config.DefaultTerragruntConfigPath,
			),
			expectedPath: "..",
		},
		{
			include: map[string]config.IncludeConfig{
				"root": {Path: filepath.Join("../..", config.DefaultTerragruntConfigPath)},
				"child": {
					Path: filepath.Join("../..", "other-child", config.DefaultTerragruntConfigPath),
				},
			},
			params: []string{"child"},
			configPath: filepath.Join(
				helpers.RootFolder,
				"child",
				"sub-child",
				config.DefaultTerragruntConfigPath,
			),
			expectedPath: filepath.Clean(filepath.VolumeName(parentDir) + "/other-child"),
		},
	}

	for _, tc := range testCases {
		trackInclude := getTrackIncludeFromTestData(tc.include, tc.params, tc.configPath)
		l := logger.CreateLogger()
		v := venvtest.NewWithOSFS()
		ctx, pctx := newTestParsingContext(t, tc.configPath)
		pctx = pctx.WithTrackInclude(trackInclude)
		actualPath, actualErr := config.GetParentTerragruntDir(ctx, l, v, pctx, tc.params)
		require.NoError(
			t,
			actualErr,
			"For include %v and configPath %v, unexpected error: %v",
			tc.include,
			tc.configPath,
			actualErr,
		)
		assert.Equal(
			t,
			tc.expectedPath,
			actualPath,
			"For include %v and configPath %v",
			tc.include,
			tc.configPath,
		)
	}
}

func TestTerraformBuiltInFunctions(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		expected any
		input    string
	}{
		{
			input:    "abs(-1)",
			expected: json.Number("1"),
		},
		{
			input:    `element(["one", "two", "three"], 1)`,
			expected: "two",
		},
		{
			input:    `chomp(file("other-file.txt"))`,
			expected: "This is a test file",
		},
		{
			input:    `sha1("input")`,
			expected: "140f86aae51ab9e1cda9b4254fe98a74eb54c1a1",
		},
		{
			input:    `split("|", "one|two|three")`,
			expected: []any{"one", "two", "three"},
		},
		{
			input:    `!tobool("false")`,
			expected: true,
		},
		{
			input:    `trimspace("     content     ")`,
			expected: "content",
		},
		{
			input: `zipmap(["one", "two", "three"], [1, 2, 3])`,
			expected: map[string]any{
				"one":   json.Number("1"),
				"two":   json.Number("2"),
				"three": json.Number("3"),
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.input, func(t *testing.T) {
			t.Parallel()

			cfgPath := filepath.Join(
				"../..",
				"test",
				"fixtures",
				"config-terraform-functions",
				config.DefaultTerragruntConfigPath,
			)
			configString := fmt.Sprintf("inputs = { test = %s }", tc.input)
			l := logger.CreateLogger()
			v := venvtest.NewWithOSFS()
			ctx, pctx := newTestParsingContext(t, cfgPath)
			actual, err := resolveRunConfigString(t, ctx, l, v, new(config.Store), pctx, cfgPath, configString)
			require.NoError(t, err, "For hcl '%s', unexpected error: %v", tc.input, err)

			assert.NotNil(t, actual)

			inputs := actual.Inputs
			assert.NotNil(t, inputs)

			test, containsTest := inputs["test"]
			assert.True(t, containsTest)

			assert.Equal(t, tc.expected, test, "For hcl '%s'", tc.input)
		})
	}
}

func TestBase64GzipCompat(t *testing.T) {
	t.Parallel()

	const (
		input          = "some text"
		legacyExpected = "H4sIAAAAAAAA/yrOz01VKEmtKAEAAAD//wEAAP//ur26TwkAAAA="
	)

	currentExpected, err := funcs.Base64Gzip(cty.StringVal(input))
	require.NoError(t, err)

	testCases := []struct {
		name             string
		funcName         string
		expected         string
		enableControl    bool
		enableExperiment bool
	}{
		{
			name:     "base64gzip returns the current encoder bytes by default",
			funcName: config.FuncNameBase64Gzip,
			expected: currentExpected.AsString(),
		},
		{
			name:          "base64gzip is unaffected by the completed strict control",
			funcName:      config.FuncNameBase64Gzip,
			expected:      currentExpected.AsString(),
			enableControl: true,
		},
		{
			name:             "base64gzip_compat returns the v1.1.3 bytes",
			funcName:         config.FuncNameBase64GzipCompat,
			expected:         legacyExpected,
			enableExperiment: true,
		},
		{
			name:             "base64gzip_compat ignores the strict control",
			funcName:         config.FuncNameBase64GzipCompat,
			expected:         legacyExpected,
			enableControl:    true,
			enableExperiment: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			venv, rootDir := newMemTestDir(t)
			cfgPath := filepath.Join(rootDir, config.DefaultTerragruntConfigPath)
			ctx, pctx := newTestParsingContext(t, cfgPath)

			if tc.enableControl {
				require.NoError(t, pctx.StrictControls.EnableControl(controls.LegacyBase64Gzip))
			}

			if tc.enableExperiment {
				require.NoError(t, pctx.Experiments.EnableExperiment(experiment.Base64GzipCompat))
			}

			actual, err := resolveRunConfigString(
				t,
				ctx,
				logger.CreateLogger(),
				venv,
				new(config.Store),
				pctx,
				cfgPath,
				fmt.Sprintf("inputs = { test = %s(%s) }", tc.funcName, strconv.Quote(input)),
			)
			require.NoError(t, err)
			require.NotNil(t, actual)

			assert.Equal(t, tc.expected, actual.Inputs["test"])
		})
	}
}

func TestBase64GzipCompatRequiresExperiment(t *testing.T) {
	t.Parallel()

	venv, rootDir := newMemTestDir(t)
	ctx, pctx := newTestParsingContext(t, filepath.Join(rootDir, config.DefaultTerragruntConfigPath))

	funcs, err := config.EarlyStackParseFunctions(ctx, logger.CreateLogger(), venv, new(config.Store), pctx, rootDir)
	require.NoError(t, err)

	_, err = funcs[config.FuncNameBase64GzipCompat].Call([]cty.Value{cty.StringVal("some text")})
	require.ErrorAs(t, err, &config.Base64GzipCompatRequiresExperimentError{})
}

func TestSlashFunctions(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name            string
		funcName        string
		path            string
		expected        string
		expectedWindows string
	}{
		{
			name:            "to_slash replaces the separators of a joined path",
			funcName:        config.FuncNameToSlash,
			path:            filepath.Join("live", "prod", "app"),
			expected:        "live/prod/app",
			expectedWindows: "live/prod/app",
		},
		{
			name:            "to_slash replaces backslashes only on Windows",
			funcName:        config.FuncNameToSlash,
			path:            `C:\live\prod/app`,
			expected:        `C:\live\prod/app`,
			expectedWindows: "C:/live/prod/app",
		},
		{
			name:            "to_slash keeps an empty path",
			funcName:        config.FuncNameToSlash,
			expected:        "",
			expectedWindows: "",
		},
		{
			name:            "from_slash returns the joined path",
			funcName:        config.FuncNameFromSlash,
			path:            "live/prod/app",
			expected:        filepath.Join("live", "prod", "app"),
			expectedWindows: filepath.Join("live", "prod", "app"),
		},
		{
			name:            "from_slash replaces slashes only on Windows",
			funcName:        config.FuncNameFromSlash,
			path:            `C:/live/prod\app`,
			expected:        `C:/live/prod\app`,
			expectedWindows: `C:\live\prod\app`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			venv, rootDir := newMemTestDir(t)
			cfgPath := filepath.Join(rootDir, config.DefaultTerragruntConfigPath)
			ctx, pctx := newTestParsingContext(t, cfgPath)

			actual, err := resolveRunConfigString(
				t,
				ctx,
				logger.CreateLogger(),
				venv,
				new(config.Store),
				pctx,
				cfgPath,
				fmt.Sprintf("inputs = { test = %s(%s) }", tc.funcName, strconv.Quote(tc.path)),
			)
			require.NoError(t, err)

			expected := tc.expected
			if filepath.Separator == '\\' {
				expected = tc.expectedWindows
			}

			assert.Equal(t, expected, actual.Inputs["test"])
		})
	}
}

func TestSlashFunctionsInStack(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		funcName string
		path     string
		expected string
	}{
		{funcName: config.FuncNameToSlash, path: filepath.Join("live", "app"), expected: "live/app"},
		{funcName: config.FuncNameFromSlash, path: "live/app", expected: filepath.Join("live", "app")},
	}

	for _, tc := range testCases {
		t.Run(tc.funcName, func(t *testing.T) {
			t.Parallel()

			venv, rootDir := newMemTestDir(t)
			ctx, pctx := newTestParsingContext(t, filepath.Join(rootDir, config.DefaultTerragruntConfigPath))

			funcs, err := config.EarlyStackParseFunctions(ctx, logger.CreateLogger(), venv, new(config.Store), pctx, rootDir)
			require.NoError(t, err)

			actual, err := funcs[tc.funcName].Call([]cty.Value{cty.StringVal(tc.path)})
			require.NoError(t, err)
			assert.Equal(t, tc.expected, actual.AsString())
		})
	}
}

func TestTerragruntDeepMergeFunction(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		expected map[string]any
		input    string
	}{
		{
			input:    `deep_merge()`,
			expected: map[string]any{},
		},
		{
			input: `deep_merge(
				{ service = { retries = 1, mode = "safe" } },
				{ service = { retries = 3 } }
			)`,
			expected: map[string]any{
				"service": map[string]any{
					"retries": json.Number("3"),
					"mode":    "safe",
				},
			},
		},
		{
			input: `deep_merge(
				{ base = { enabled = true } },
				null,
				{ extra = { enabled = false } }
			)`,
			expected: map[string]any{
				"base": map[string]any{
					"enabled": true,
				},
				"extra": map[string]any{
					"enabled": false,
				},
			},
		},
		{
			input: `deep_merge(
				jsondecode("{\"env\":{\"region\":\"us-east-1\",\"tags\":{\"owner\":\"platform\"}},\"allow\":[1]}"),
				jsondecode("{\"env\":{\"tags\":{\"app\":\"api\"}},\"allow\":[2]}")
			)`,
			expected: map[string]any{
				"env": map[string]any{
					"region": "us-east-1",
					"tags": map[string]any{
						"owner": "platform",
						"app":   "api",
					},
				},
				"allow": []any{json.Number("1"), json.Number("2")},
			},
		},
		{
			input: `deep_merge(
				{
					config = {
						retries = 1
						flags   = { enabled = true }
					}
				},
				jsondecode("{\"config\":{\"timeout\":30,\"flags\":{\"debug\":false}}}")
			)`,
			expected: map[string]any{
				"config": map[string]any{
					"retries": json.Number("1"),
					"timeout": json.Number("30"),
					"flags": map[string]any{
						"enabled": true,
						"debug":   false,
					},
				},
			},
		},
		{
			input: `deep_merge(
				{
					env = {
						region = "us-east-1"
						tags   = { owner = "platform" }
					}
					allow = [1]
				},
				{
					env = {
						tags = { app = "api" }
					}
					allow = [2]
				},
				{
					env = {
						region = "us-west-2"
					}
				}
			)`,
			expected: map[string]any{
				"env": map[string]any{
					"region": "us-west-2",
					"tags": map[string]any{
						"owner": "platform",
						"app":   "api",
					},
				},
				"allow": []any{json.Number("1"), json.Number("2")},
			},
		},
		{
			input: `deep_merge({ a = "s" }, { a = [1] })`,
			expected: map[string]any{
				"a": []any{json.Number("1")},
			},
		},
		{
			input: `deep_merge({ a = { x = 1 } }, { a = [1] })`,
			expected: map[string]any{
				"a": []any{json.Number("1")},
			},
		},
		{
			input: `deep_merge({ a = { b = "s", c = 1 } }, { a = { b = [1] } })`,
			expected: map[string]any{
				"a": map[string]any{
					"b": []any{json.Number("1")},
					"c": json.Number("1"),
				},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.input, func(t *testing.T) {
			t.Parallel()

			cfgPath := "../../test/fixtures/config-terraform-functions/" + config.DefaultTerragruntConfigPath
			configString := fmt.Sprintf("inputs = { test = %s }", tc.input)
			l := logger.CreateLogger()
			v := venvtest.NewWithOSFS()
			ctx, pctx := newTestParsingContext(t, cfgPath)
			require.NoError(t, pctx.Experiments.EnableExperiment(experiment.DeepMerge))
			actual, err := resolveRunConfigString(t, ctx, l, v, new(config.Store), pctx, cfgPath, configString)
			require.NoError(t, err)
			require.NotNil(t, actual)

			test, containsTest := actual.Inputs["test"]
			require.True(t, containsTest)

			assert.Equal(t, tc.expected, test)
		})
	}
}

func TestTerragruntDeepMergeFunctionRequiresExperiment(t *testing.T) {
	t.Parallel()

	cfgPath := "../../test/fixtures/config-terraform-functions/" + config.DefaultTerragruntConfigPath
	configString := `inputs = { test = deep_merge({ a = 1 }, { b = 2 }) }`
	l := logger.CreateLogger()
	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, cfgPath)
	_, err := resolveRunConfigString(t, ctx, l, v, new(config.Store), pctx, cfgPath, configString)

	require.Error(t, err)
	require.ErrorContains(t, err, "deep-merge")
}

func TestTerragruntDeepMergeFunctionInvalidType(t *testing.T) {
	t.Parallel()

	cfgPath := "../../test/fixtures/config-terraform-functions/" + config.DefaultTerragruntConfigPath
	configString := `inputs = { test = deep_merge({ a = 1 }, "invalid") }`
	l := logger.CreateLogger()
	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, cfgPath)
	require.NoError(t, pctx.Experiments.EnableExperiment(experiment.DeepMerge))
	_, err := resolveRunConfigString(t, ctx, l, v, new(config.Store), pctx, cfgPath, configString)

	require.Error(t, err)
	require.ErrorContains(
		t,
		err,
		`Call to function "deep_merge" failed: Expected param of type map or object but got string.`,
	)
}

func TestTerragruntDeepMergeFunctionFilesetJSONEndToEnd(t *testing.T) {
	t.Parallel()

	cfgPath, err := filepath.Abs(
		"../../test/fixtures/deep-merge-fileset/" + config.DefaultTerragruntConfigPath,
	)
	require.NoError(t, err)

	l := logger.CreateLogger()
	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, cfgPath)
	require.NoError(t, pctx.Experiments.EnableExperiment(experiment.DeepMerge))

	s := new(config.Store)

	cfg, err := s.ResolveRunConfig(ctx, l, v, pctx, cfgPath)
	require.NoError(t, err)
	require.NotNil(t, cfg)
	require.NotNil(t, cfg.Inputs)

	expected := map[string]any{
		"app": map[string]any{
			"name": "svc-prod",
			"settings": map[string]any{
				"retries": json.Number("2"),
				"timeout": json.Number("30"),
				"tags": map[string]any{
					"owner": "platform",
					"team":  "core",
				},
			},
		},
		"ports": []any{json.Number("80"), json.Number("443")},
		"env":   "prod",
		"extra": map[string]any{
			"enabled": true,
		},
	}

	assert.Equal(t, expected, cfg.Inputs)
}

func TestTerraformOutputJsonToCtyValueMap(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		expected map[string]cty.Value
		input    string
	}{
		{
			input:    `{"bool": {"sensitive": false, "type": "bool", "value": true}}`,
			expected: map[string]cty.Value{"bool": cty.True},
		},
		{
			input:    `{"number": {"sensitive": false, "type": "number", "value": 42}}`,
			expected: map[string]cty.Value{"number": cty.NumberIntVal(42)},
		},
		{
			input: `{"list_string": {"sensitive": false, "type": ["list", "string"], "value": ["4", "2"]}}`,
			expected: map[string]cty.Value{
				"list_string": cty.ListVal([]cty.Value{cty.StringVal("4"), cty.StringVal("2")}),
			},
		},
		{
			input: `{"map_string": {"sensitive": false, "type": ["map", "string"], "value": {"x": "foo", "y": "bar"}}}`,
			expected: map[string]cty.Value{
				"map_string": cty.MapVal(
					map[string]cty.Value{"x": cty.StringVal("foo"), "y": cty.StringVal("bar")},
				),
			},
		},
		{
			input: `{"map_list_number": {"sensitive": false, "type": ["map", ["list", "number"]], "value": {"x": [4, 2]}}}`,
			expected: map[string]cty.Value{
				"map_list_number": cty.MapVal(
					map[string]cty.Value{
						"x": cty.ListVal([]cty.Value{cty.NumberIntVal(4), cty.NumberIntVal(2)}),
					},
				),
			},
		},
		{
			input: `{"object": {"sensitive": false, "type": ["object", {"x": "number", "y": "string", "lst": ["list", "string"]}], "value": {"x": 42, "y": "the truth", "lst": ["foo", "bar"]}}}`,
			expected: map[string]cty.Value{
				"object": cty.ObjectVal(
					map[string]cty.Value{
						"x":   cty.NumberIntVal(42),
						"y":   cty.StringVal("the truth"),
						"lst": cty.ListVal([]cty.Value{cty.StringVal("foo"), cty.StringVal("bar")}),
					},
				),
			},
		},
		{
			input: `{"out1": {"sensitive": false, "type": "number", "value": 42}, "out2": {"sensitive": false, "type": "string", "value": "foo bar"}}`,
			expected: map[string]cty.Value{
				"out1": cty.NumberIntVal(42),
				"out2": cty.StringVal("foo bar"),
			},
		},
	}

	mockTargetConfig := config.DefaultTerragruntConfigPath
	for _, tc := range testCases {
		converted, err := config.TerraformOutputJSONToCtyValueMap(
			mockTargetConfig,
			[]byte(tc.input),
		)
		require.NoError(t, err)
		assert.Equal(t, getKeys(converted), getKeys(tc.expected))

		for k, v := range converted {
			assert.True(t, v.Equals(tc.expected[k]).True())
		}
	}
}

// TestParseTerragruntConfigReadsTerragruntHCLBesideTheJSONConfig pins that read_terragrunt_config on a directory
// holding both terragrunt.hcl and terragrunt.hcl.json reads terragrunt.hcl.
func TestParseTerragruntConfigReadsTerragruntHCLBesideTheJSONConfig(t *testing.T) {
	t.Parallel()

	root := venvtest.Root("/repo")
	v := venv.MemVenv().WithFS(venvtest.NewFS(t, root, map[string]string{
		"app/terragrunt.hcl":       "",
		"dual/terragrunt.hcl":      "inputs = {\n  from = \"hcl\"\n}\n",
		"dual/terragrunt.hcl.json": `{"inputs": {"from": "json"}}`,
	}))
	ctx, pctx := newTestParsingContext(t, filepath.Join(root, "app", config.DefaultTerragruntConfigPath))

	got, err := config.ParseTerragruntConfig(ctx, logger.CreateLogger(), v, new(config.Store), pctx, "../dual", nil)
	require.NoError(t, err)

	gotMap, err := ctyhelper.ParseCtyValueToMap(got)
	require.NoError(t, err)
	assert.Equal(t, "hcl", gotMap["inputs"].(map[string]any)["from"])
}

func TestReadTerragruntConfigInputs(t *testing.T) {
	t.Parallel()

	l := logger.CreateLogger()
	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, config.DefaultTerragruntConfigPath)

	tgConfigCty, err := config.ParseTerragruntConfig(
		ctx,
		l,
		v,
		new(config.Store),
		pctx,
		"../../test/fixtures/inputs/terragrunt.hcl",
		nil,
	)
	require.NoError(t, err)

	tgConfigMap, err := ctyhelper.ParseCtyValueToMap(tgConfigCty)
	require.NoError(t, err)

	inputsMap := tgConfigMap["inputs"].(map[string]any)

	assert.Equal(t, "string", inputsMap["string"].(string))
	assert.Equal(t, json.Number("42"), inputsMap["number"].(json.Number))
	assert.True(t, inputsMap["bool"].(bool))
	assert.Equal(t, []any{"a", "b", "c"}, inputsMap["list_string"].([]any))
	assert.Equal(
		t,
		[]any{json.Number("1"), json.Number("2"), json.Number("3")},
		inputsMap["list_number"].([]any),
	)
	assert.Equal(t, []any{true, false}, inputsMap["list_bool"].([]any))
	assert.Equal(t, map[string]any{"foo": "bar"}, inputsMap["map_string"].(map[string]any))
	assert.Equal(
		t,
		map[string]any{"foo": json.Number("42"), "bar": json.Number("12345")},
		inputsMap["map_number"].(map[string]any),
	)
	assert.Equal(
		t,
		map[string]any{"foo": true, "bar": false, "baz": true},
		inputsMap["map_bool"].(map[string]any),
	)

	assert.Equal(
		t,
		map[string]any{
			"str":  "string",
			"num":  json.Number("42"),
			"list": []any{json.Number("1"), json.Number("2"), json.Number("3")},
			"map":  map[string]any{"foo": "bar"},
		},
		inputsMap["object"].(map[string]any),
	)

	assert.Equal(t, "default", inputsMap["from_env"].(string))
}

func TestReadTerragruntConfigRemoteState(t *testing.T) {
	t.Parallel()

	l := logger.CreateLogger()
	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, config.DefaultTerragruntConfigPath)

	tgConfigCty, err := config.ParseTerragruntConfig(
		ctx,
		l,
		v,
		new(config.Store),
		pctx,
		"../../test/fixtures/terragrunt/terragrunt.hcl",
		nil,
	)
	require.NoError(t, err)

	tgConfigMap, err := ctyhelper.ParseCtyValueToMap(tgConfigCty)
	require.NoError(t, err)

	remoteStateMap := tgConfigMap["remote_state"].(map[string]any)
	assert.Equal(t, "s3", remoteStateMap["backend"].(string))
	configMap := remoteStateMap["config"].(map[string]any)
	assert.True(t, configMap["encrypt"].(bool))
	assert.Equal(t, "terraform.tfstate", configMap["key"].(string))
	assert.Equal(
		t,
		map[string]any{"owner": "terragrunt integration test", "name": "Terraform state storage"},
		configMap["s3_bucket_tags"].(map[string]any),
	)
	assert.Equal(
		t,
		map[string]any{"owner": "terragrunt integration test", "name": "Terraform lock table"},
		configMap["dynamodb_table_tags"].(map[string]any),
	)
	assert.Equal(
		t,
		map[string]any{
			"owner": "terragrunt integration test",
			"name":  "Terraform access log storage",
		},
		configMap["accesslogging_bucket_tags"].(map[string]any),
	)
}

func TestReadTerragruntConfigHooks(t *testing.T) {
	t.Parallel()

	l := logger.CreateLogger()
	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, config.DefaultTerragruntConfigPath)

	tgConfigCty, err := config.ParseTerragruntConfig(
		ctx,
		l,
		v,
		new(config.Store),
		pctx,
		"../../test/fixtures/hooks/before-after-and-on-error/terragrunt.hcl",
		nil,
	)
	require.NoError(t, err)

	tgConfigMap, err := ctyhelper.ParseCtyValueToMap(tgConfigCty)
	require.NoError(t, err)

	terraformMap := tgConfigMap["terraform"].(map[string]any)
	beforeHooksMap := terraformMap["before_hook"].(map[string]any)
	assert.Equal(
		t,
		[]any{"touch", "before.out"},
		beforeHooksMap["before_hook_1"].(map[string]any)["execute"].([]any),
	)
	assert.Equal(
		t,
		[]any{"echo", "BEFORE_TERRAGRUNT_READ_CONFIG"},
		beforeHooksMap["before_hook_2"].(map[string]any)["execute"].([]any),
	)

	afterHooksMap := terraformMap["after_hook"].(map[string]any)
	assert.Equal(
		t,
		[]any{"touch", "after.out"},
		afterHooksMap["after_hook_1"].(map[string]any)["execute"].([]any),
	)
	assert.Equal(
		t,
		[]any{"echo", "AFTER_TERRAGRUNT_READ_CONFIG"},
		afterHooksMap["after_hook_2"].(map[string]any)["execute"].([]any),
	)

	errorHooksMap := terraformMap["error_hook"].(map[string]any)
	assert.Equal(
		t,
		[]any{"echo", "ON_APPLY_ERROR"},
		errorHooksMap["error_hook_1"].(map[string]any)["execute"].([]any),
	)
}

func TestReadTerragruntConfigLocals(t *testing.T) {
	t.Parallel()

	l := logger.CreateLogger()
	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, config.DefaultTerragruntConfigPath)

	tgConfigCty, err := config.ParseTerragruntConfig(
		ctx,
		l,
		v,
		new(config.Store),
		pctx,
		"../../test/fixtures/locals/canonical/terragrunt.hcl",
		nil,
	)
	require.NoError(t, err)

	tgConfigMap, err := ctyhelper.ParseCtyValueToMap(tgConfigCty)
	require.NoError(t, err)

	localsMap := tgConfigMap["locals"].(map[string]any)
	assert.Equal(t, json.Number("2"), localsMap["x"].(json.Number))
	assert.Equal(t, "Hello world", strings.TrimSpace(localsMap["file_contents"].(string)))
	assert.Equal(t, json.Number("42"), localsMap["number_expression"].(json.Number))
}

// pins that read_terragrunt_config resolves get_original_terragrunt_dir() relative to OriginalTerragruntConfigPath
func TestReadTerragruntConfigResolvesRelativeToOriginalTerragruntDir(t *testing.T) {
	t.Parallel()

	unitFilename, err := filepath.Abs(
		filepath.Join(
			"..",
			"..",
			"test",
			"fixtures",
			"hcl-validate-original-dir",
			"unit",
			"terragrunt.hcl",
		),
	)
	require.NoError(t, err)

	// correct original path: get_original_terragrunt_dir() resolves to the unit dir
	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, unitFilename)
	pctx.OriginalTerragruntConfigPath = unitFilename
	pctx.SkipOutput = true

	s := new(config.Store)

	cfg, err := s.ResolveRunConfig(ctx, logger.CreateLogger(), v, pctx, unitFilename)
	require.NoError(t, err)
	require.NotNil(t, cfg)
	assert.Equal(t, "hello from original terragrunt dir", cfg.Inputs["input"])

	// wrong original path (pre-fix): the relative read escapes the fixture and fails
	parentFilename := filepath.Join(
		filepath.Dir(filepath.Dir(unitFilename)),
		config.DefaultTerragruntConfigPath,
	)

	vWrong := venvtest.NewWithOSFS()
	ctxWrong, pctxWrong := newTestParsingContext(t, unitFilename)
	pctxWrong.OriginalTerragruntConfigPath = parentFilename
	pctxWrong.SkipOutput = true

	_, err = s.ResolveRunConfig(
		ctxWrong,
		logger.CreateLogger(),
		vWrong,
		pctxWrong,
		unitFilename,
	)
	require.Error(t, err)
}

func TestGetTerragruntSourceForModuleHappyPath(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		config   *config.TerragruntConfig
		source   string
		expected string
	}{
		{config: mockConfigWithSource(""), source: "", expected: ""},
		{config: mockConfigWithSource(""), source: "/source/modules", expected: ""},
		{
			config:   mockConfigWithSource("git::git@github.com:acme/modules.git//foo/bar"),
			source:   "/source/modules",
			expected: "/source/modules//foo/bar",
		},
		{
			config: mockConfigWithSource(
				"git::git@github.com:acme/modules.git//foo/bar?ref=v0.0.1",
			),
			source:   "/source/modules",
			expected: "/source/modules//foo/bar",
		},
		{
			config: mockConfigWithSource(
				"git::git@github.com:acme/emr_cluster.git?ref=feature/fix_bugs",
			),
			source:   "/source/modules",
			expected: "/source/modules//emr_cluster",
		},
		{
			config:   mockConfigWithSource("git::ssh://git@ghe.ourcorp.com/OurOrg/some-module.git"),
			source:   "/source/modules",
			expected: "/source/modules//some-module",
		},
		{
			config:   mockConfigWithSource("github.com/hashicorp/example"),
			source:   "/source/modules",
			expected: "/source/modules//example",
		},
		{
			config:   mockConfigWithSource("github.com/hashicorp/example//subdir"),
			source:   "/source/modules",
			expected: "/source/modules//subdir",
		},
		{
			config:   mockConfigWithSource("git@github.com:hashicorp/example.git//subdir"),
			source:   "/source/modules",
			expected: "/source/modules//subdir",
		},
		{
			config:   mockConfigWithSource("./some/path//to/modulename"),
			source:   "/source/modules",
			expected: "/source/modules//to/modulename",
		},
	}

	for _, tc := range testCases {
		t.Run(fmt.Sprintf("%v-%s", *tc.config.Terraform.Source, tc.source), func(t *testing.T) {
			t.Parallel()

			actual, err := config.GetTerragruntSourceForModule(
				tc.source,
				"mock-for-test",
				tc.config,
			)
			require.NoError(t, err)
			assert.Equal(t, tc.expected, actual)
		})
	}
}

func TestReadTFVarsFiles(t *testing.T) {
	t.Parallel()

	l := logger.CreateLogger()
	v := venvtest.NewWithOSFS()
	ctx, pctx := newTestParsingContext(t, config.DefaultTerragruntConfigPath)

	tgConfigCty, err := config.ParseTerragruntConfig(
		ctx,
		l,
		v,
		new(config.Store),
		pctx,
		"../../test/fixtures/read-tf-vars/terragrunt.hcl",
		nil,
	)
	require.NoError(t, err)

	tgConfigMap, err := ctyhelper.ParseCtyValueToMap(tgConfigCty)
	require.NoError(t, err)

	locals := tgConfigMap["locals"].(map[string]any)

	assert.Equal(t, "string", locals["string_var"].(string))
	assert.Equal(t, json.Number("42"), locals["number_var"].(json.Number))
	assert.True(t, locals["bool_var"].(bool))
	assert.Equal(t, []any{"hello", "world"}, locals["list_var"].([]any))

	assert.Equal(t, json.Number("24"), locals["json_number_var"].(json.Number))
	assert.Equal(t, "another string", locals["json_string_var"].(string))
	assert.False(t, locals["json_bool_var"].(bool))
}

func mockConfigWithSource(sourceURL string) *config.TerragruntConfig {
	cfg := config.TerragruntConfig{Terraform: &config.TerraformConfig{Source: &sourceURL}}

	return &cfg
}

// Return keys as a map so it is treated like a set, and order doesn't matter when comparing equivalence
func getKeys(valueMap map[string]cty.Value) map[string]bool {
	keys := map[string]bool{}
	for k := range valueMap {
		keys[k] = true
	}

	return keys
}

// getTrackIncludeFromTestData mirrors getTrackInclude: include paths are resolved to absolute against the directory of
// configPath so production callers can rely on IncludeConfig.Path being absolute.
func getTrackIncludeFromTestData(
	includeMap map[string]config.IncludeConfig,
	params []string,
	configPath string,
) *config.TrackInclude {
	if len(includeMap) == 0 {
		return nil
	}

	configDir := filepath.Dir(configPath)
	normalizedMap := make(map[string]config.IncludeConfig, len(includeMap))
	currentList := make([]config.IncludeConfig, 0, len(includeMap))

	for name, val := range includeMap {
		val.Name = name

		if val.Path != "" && !filepath.IsAbs(val.Path) {
			val.Path = filepath.Clean(filepath.Join(configDir, val.Path))
		}

		normalizedMap[name] = val
		currentList = append(currentList, val)
	}

	trackInclude := &config.TrackInclude{
		CurrentList: currentList,
		CurrentMap:  normalizedMap,
	}
	if len(params) == 0 {
		trackInclude.Original = &currentList[0]
	}

	return trackInclude
}

func TestConstraintCheck(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		err   string
		args  []string
		value bool
	}{
		{
			args:  []string{"1.2", ">= 1.0, < 1.4"},
			value: true,
		},
		{
			args:  []string{"1.0", ">= 1.0, < 1.4"},
			value: true,
		},
		{
			args:  []string{"1.4", ">= 1.0, < 1.4"},
			value: false,
		},
		{
			args:  []string{"1.E", ">= 1.0, < 1.4"},
			value: false,
			err:   "invalid version 1.E: malformed version: 1.E",
		},
		{
			args:  []string{"1.4", ">== 1.0, < 1.4"},
			value: false,
			err:   "invalid constraint >== 1.0, < 1.4: malformed constraint: >== 1.0",
		},
	}

	for _, tc := range testCases {
		t.Run(
			fmt.Sprintf("constraint_check(%#v, %#v)", tc.args[0], tc.args[1]),
			func(t *testing.T) {
				t.Parallel()

				actual, err := config.ConstraintCheck(tc.args)
				if tc.err != "" {
					require.EqualError(t, err, tc.err)
				} else {
					require.NoError(t, err)
				}

				assert.Equal(t, tc.value, actual)
			},
		)
	}
}

// TestRunCommandOptionsOnlyArityRegression: run_cmd with only option flags must return EmptyStringNotAllowedError, not panic.
func TestRunCommandOptionsOnlyArityRegression(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name   string
		params []string
	}{
		{name: "single quiet flag", params: []string{"--terragrunt-quiet"}},
		{name: "single no-cache flag", params: []string{"--terragrunt-no-cache"}},
		{name: "single global-cache flag", params: []string{"--terragrunt-global-cache"}},
		{
			name:   "two compatible flags",
			params: []string{"--terragrunt-quiet", "--terragrunt-no-cache"},
		},
		{
			name:   "two compatible flags reversed",
			params: []string{"--terragrunt-no-cache", "--terragrunt-quiet"},
		},
		{name: "duplicate quiet", params: []string{"--terragrunt-quiet", "--terragrunt-quiet"}},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			l := logger.CreateLogger()
			v := venvtest.NewWithOSFS()
			ctx, pctx := newTestParsingContext(t, "")

			require.NotPanics(t, func() {
				_, err := config.RunCommand(ctx, l, v, pctx, tc.params)
				require.Error(
					t,
					err,
					"must return error when only option flags are supplied (%v)",
					tc.params,
				)
				require.ErrorAs(t, err, new(config.EmptyStringNotAllowedError))
			}, "run_cmd with options-only %v must not panic", tc.params)
		})
	}
}

func TestReadTerragruntConfigCycle(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		files  map[string]string
		inputs map[string]any
		name   string
		chain  []string
	}{
		{
			name: "self by file",
			files: map[string]string{
				config.DefaultTerragruntConfigPath: `locals { self = read_terragrunt_config("terragrunt.hcl") }`,
			},
			chain: []string{config.DefaultTerragruntConfigPath, config.DefaultTerragruntConfigPath},
		},
		{
			name: "self by directory",
			files: map[string]string{
				config.DefaultTerragruntConfigPath: `locals { self = read_terragrunt_config(get_terragrunt_dir()) }`,
			},
			chain: []string{config.DefaultTerragruntConfigPath, config.DefaultTerragruntConfigPath},
		},
		{
			name: "mutual",
			files: map[string]string{
				config.DefaultTerragruntConfigPath: `locals { a = read_terragrunt_config("a.hcl") }`,
				"a.hcl":                            `locals { b = read_terragrunt_config("b.hcl") }`,
				"b.hcl":                            `locals { a = read_terragrunt_config("a.hcl") }`,
			},
			chain: []string{config.DefaultTerragruntConfigPath, "a.hcl", "b.hcl", "a.hcl"},
		},
		{
			name: "read then dependency back",
			files: map[string]string{
				config.DefaultTerragruntConfigPath: `locals { b = read_terragrunt_config("b/terragrunt.hcl") }`,
				"b/terragrunt.hcl": `
dependency "root" {
  config_path  = "../"
  mock_outputs = { x = 1 }
}`,
			},
			chain: []string{
				config.DefaultTerragruntConfigPath,
				"b/terragrunt.hcl",
				config.DefaultTerragruntConfigPath,
				"b/terragrunt.hcl",
			},
		},
		{
			name: "read stack file back",
			files: map[string]string{
				config.DefaultTerragruntConfigPath: `locals { st = read_terragrunt_config("st/terragrunt.stack.hcl") }`,
				"st/terragrunt.stack.hcl":          `locals { root = read_terragrunt_config("../terragrunt.hcl") }`,
			},
			chain: []string{
				config.DefaultTerragruntConfigPath,
				"st/terragrunt.stack.hcl",
				config.DefaultTerragruntConfigPath,
				"st/terragrunt.stack.hcl",
			},
		},
		{
			name: "same file read twice",
			files: map[string]string{
				config.DefaultTerragruntConfigPath: `
locals {
  first  = read_terragrunt_config("common.hcl")
  second = read_terragrunt_config("common.hcl")
}
inputs = {
  first  = local.first.locals.value
  second = local.second.locals.value
}`,
				"common.hcl": `locals { value = "shared" }`,
			},
			inputs: map[string]any{"first": "shared", "second": "shared"},
		},
		{
			name: "reread under dependency original dir",
			files: map[string]string{
				config.DefaultTerragruntConfigPath: `locals { deps = read_terragrunt_config("deps.hcl") }`,
				"deps.hcl": `
dependency "net" {
  config_path  = "net"
  enabled      = basename(get_original_terragrunt_dir()) != "net"
  skip_outputs = true
  mock_outputs = { x = 1 }
}`,
				"net/terragrunt.hcl": `locals { deps = read_terragrunt_config("../deps.hcl") }`,
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			v, rootDir := newMemTestDir(t)

			for name, contents := range tc.files {
				require.NoError(
					t,
					vfs.WriteFile(v.FS, filepath.Join(rootDir, name), []byte(contents), 0o644),
				)
			}

			cfgPath := filepath.Join(rootDir, config.DefaultTerragruntConfigPath)
			ctx, pctx := newTestParsingContext(t, cfgPath)
			pctx.OriginalTerragruntConfigPath = cfgPath

			s := new(config.Store)

			cfg, err := s.ResolveRunConfig(ctx, logger.CreateLogger(), v, pctx, cfgPath)

			if tc.chain != nil {
				chain := make([]string, 0, len(tc.chain))
				for _, name := range tc.chain {
					chain = append(chain, filepath.Join(rootDir, name))
				}

				// HCL ends the function error with a period, which pins the end of the chain.
				require.ErrorContains(
					t,
					err,
					config.ReadTerragruntConfigCycleError{Chain: chain}.Error()+".",
				)

				return
			}

			require.NoError(t, err)

			for name, value := range tc.inputs {
				assert.Equal(t, value, cfg.Inputs[name])
			}
		})
	}
}

// pins that read_terragrunt_config decodes only a file named exactly terragrunt.values.hcl as a
// values file, and reads the requested file rather than the directory's terragrunt.values.hcl.
func TestReadTerragruntConfigValuesFile(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		files map[string]string
		name  string
	}{
		{
			name: "values file",
			files: map[string]string{
				config.DefaultTerragruntConfigPath: `
locals { v = read_terragrunt_config("env/terragrunt.values.hcl") }
inputs = { region = local.v.region }`,
				"env/terragrunt.values.hcl": `region = "eu-west-1"`,
			},
		},
		{
			name: "suffix named file",
			files: map[string]string{
				config.DefaultTerragruntConfigPath: `
locals { v = read_terragrunt_config("env/prod.terragrunt.values.hcl") }
inputs = { region = local.v.locals.region }`,
				"env/prod.terragrunt.values.hcl": `locals { region = "eu-west-1" }`,
			},
		},
		{
			name: "suffix named file next to values file",
			files: map[string]string{
				config.DefaultTerragruntConfigPath: `
locals { v = read_terragrunt_config("env/prod.terragrunt.values.hcl") }
inputs = { region = local.v.locals.region }`,
				"env/prod.terragrunt.values.hcl": `locals { region = "eu-west-1" }`,
				"env/terragrunt.values.hcl":      `region = "us-east-1"`,
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			v, rootDir := newMemTestDir(t)

			for name, contents := range tc.files {
				require.NoError(
					t,
					vfs.WriteFile(v.FS, filepath.Join(rootDir, name), []byte(contents), 0o644),
				)
			}

			cfgPath := filepath.Join(rootDir, config.DefaultTerragruntConfigPath)
			ctx, pctx := newTestParsingContext(t, cfgPath)

			s := new(config.Store)

			cfg, err := s.ResolveRunConfig(ctx, logger.CreateLogger(), v, pctx, cfgPath)
			require.NoError(t, err)
			assert.Equal(t, "eu-west-1", cfg.Inputs["region"])
		})
	}
}

func TestDeepMergeIncludeWithNonStringDependencyConfigPath(t *testing.T) {
	t.Parallel()

	v, rootDir := newMemTestDir(t)
	files := map[string]string{
		"root.hcl": `
dependency "vpc" {
  config_path = 42
}
`,
		filepath.Join("unit", config.DefaultTerragruntConfigPath): `
include "root" {
  path           = find_in_parent_folders("root.hcl")
  merge_strategy = "deep"
}

dependency "vpc" {
  config_path = "../vpc"
}
`,
	}

	for name, contents := range files {
		require.NoError(
			t,
			vfs.WriteFile(v.FS, filepath.Join(rootDir, name), []byte(contents), 0o644),
		)
	}

	cfgPath := filepath.Join(rootDir, "unit", config.DefaultTerragruntConfigPath)
	ctx, pctx := newTestParsingContext(t, cfgPath)
	pctx.SkipOutput = true

	s := new(config.Store)

	cfg, err := s.ResolvePartialConfig(
		ctx,
		logger.CreateLogger(),
		v,
		pctx.WithDecodeList(config.DependencyBlock),
		cfgPath,
	)
	require.NoError(t, err)
	require.Len(t, cfg.TerragruntDependencies, 1)
	assert.Equal(t, "../vpc", cfg.TerragruntDependencies[0].ConfigPath.AsString())
}

const subConfigPath = "sub/" + config.DefaultTerragruntConfigPath

const parentConfigPath = "../" + config.DefaultTerragruntConfigPath

const otherCaseConfigName = "TERRAGRUNT.HCL"

type rootLookupOutcome int

const (
	rootFound rootLookupOutcome = iota
	rootWarned
	rootRejected
)

type rootTerragruntHCLWant struct {
	path    string
	outcome rootLookupOutcome
}

// assertRootTerragruntHCLLookup looks param up from a unit directly under root and checks the result against want.
func assertRootTerragruntHCLLookup(
	t *testing.T,
	v *venv.Venv,
	root, param string,
	strict bool,
	want rootTerragruntHCLWant,
) {
	t.Helper()

	ctx, pctx := newTestParsingContext(t, filepath.Join(root, "unit", config.DefaultTerragruntConfigPath))

	if strict {
		require.NoError(t, pctx.StrictControls.EnableControl(controls.RootTerragruntHCL))
	}

	ctrl, ok := pctx.StrictControls.Find(controls.RootTerragruntHCL).(*controls.Control)
	require.True(t, ok, "control %s should be a *controls.Control", controls.RootTerragruntHCL)

	got, err := config.FindInParentFolders(ctx, logger.CreateLogger(), v, pctx, []string{param})

	switch want.outcome {
	case rootRejected:
		require.ErrorIs(t, err, ctrl.Error, "the enabled control should reject a terragrunt.hcl root")
	case rootFound, rootWarned:
		require.NoError(t, err)
		assert.Equal(t, want.path, got)
	}

	warned := true

	ctrl.OnceWarn.Do(func() { warned = false })

	assert.Equal(t, want.outcome == rootWarned, warned, "the disabled control should warn only for a terragrunt.hcl root")
}

func TestJSONDecodeRejectsKeysThatNormalizeToTheSameString(t *testing.T) {
	t.Parallel()

	v, rootDir := newMemTestDir(t)
	configPath := filepath.Join(rootDir, config.DefaultTerragruntConfigPath)

	require.NoError(t, vfs.WriteFile(v.FS, filepath.Join(rootDir, "keys.json"), []byte(`{"\u00e9":1,"e\u0301":2}`), 0644))
	require.NoError(t, vfs.WriteFile(v.FS, configPath, []byte(`
locals {
  keys = jsondecode(file("keys.json"))
}
`), 0644))

	ctx, pctx := newTestParsingContext(t, configPath)

	_, err := new(config.Store).ReadTerragruntConfig(ctx, logger.CreateLogger(), v, pctx)

	var diags hcl.Diagnostics

	require.ErrorAs(t, err, &diags)
	require.Len(t, diags, 1)

	call, ok := diags[0].Extra.(hclsyntax.FunctionCallDiagExtra)
	require.True(t, ok)
	require.ErrorAs(t, call.FunctionCallError(), new(ctyhelper.JSONKeyCollisionError))
}

func TestTerraformOutputJSONToCtyValueMapRejectsKeysThatNormalizeToTheSameString(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		output string
	}{
		{
			name:   "output names",
			output: `{"\u00e9":{"type":"number","value":1},"e\u0301":{"type":"number","value":2}}`,
		},
		{
			name:   "object type attributes",
			output: `{"out":{"type":["object",{"\u00e9":"number","e\u0301":"number"}],"value":{"\u00e9":1,"e\u0301":2}}}`,
		},
		{
			name:   "map keys",
			output: `{"out":{"type":["map","number"],"value":{"\u00e9":1,"e\u0301":2}}}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			_, err := config.TerraformOutputJSONToCtyValueMap(config.DefaultTerragruntConfigPath, []byte(tt.output))

			var parsingErr config.TerragruntOutputParsingError

			require.ErrorAs(t, err, &parsingErr)
			require.ErrorAs(t, parsingErr.Err, new(ctyhelper.JSONKeyCollisionError))
		})
	}
}

// TestHCLRepoRootPathsThroughSymlink pins that get_path_from_repo_root() and
// get_path_to_repo_root() return paths inside the repository when the working
// directory is reached through a symlink. The repository root lookup resolves
// symlinks, so the working directory has to be compared in the same form.
func TestHCLRepoRootPathsThroughSymlink(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" {
		t.Skip("os.Symlink on Windows requires special permissions")
	}

	testCases := []struct {
		name string
		// link and target are the symlink to create, and workingDir is the
		// directory to evaluate in. All are relative to the test's directory,
		// which holds the repository in repo.
		link       string
		target     string
		workingDir string
		from       string
		to         string
	}{
		{
			name:       "symlink to the repository",
			link:       "workspace/link",
			target:     "repo",
			workingDir: "workspace/link/live/app",
			from:       "live/app",
			to:         "../..",
		},
		{
			name:       "symlink to a directory in the repository",
			link:       "workspace/link",
			target:     "repo/live",
			workingDir: "workspace/link/app",
			from:       "live/app",
			to:         "../..",
		},
		{
			name:       "symlink in the repository to its root",
			link:       "repo/alias",
			target:     "repo",
			workingDir: "repo/alias/live/app",
			from:       "alias/live/app",
			to:         "../../..",
		},
		{
			name:       "symlink in the repository to another directory in it",
			link:       "repo/current",
			target:     "repo/live",
			workingDir: "repo/current/app",
			from:       "current/app",
			to:         "../..",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			tmpDir, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(t, err)

			require.NoError(t, os.MkdirAll(filepath.Join(tmpDir, "repo", ".git"), 0o755))
			require.NoError(t, os.MkdirAll(filepath.Join(tmpDir, "repo", "live", "app"), 0o755))

			link := filepath.Join(tmpDir, filepath.FromSlash(tc.link))
			require.NoError(t, os.MkdirAll(filepath.Dir(link), 0o755))
			require.NoError(t, os.Symlink(filepath.Join(tmpDir, filepath.FromSlash(tc.target)), link))

			workingDir := filepath.Join(tmpDir, filepath.FromSlash(tc.workingDir))

			configPath := filepath.Join(workingDir, config.DefaultTerragruntConfigPath)
			require.NoError(t, os.WriteFile(configPath, []byte(`inputs = {
  from = get_path_from_repo_root()
  to   = get_path_to_repo_root()
}`), 0o644))

			v := venvtest.NewWithOSFS()
			ctx, pctx := newTestParsingContext(t, configPath)
			pctx.WorkingDir = workingDir

			out, err := new(config.Store).ResolveRunConfig(ctx, logger.CreateLogger(), v, pctx, configPath)
			require.NoError(t, err)
			assert.Equal(t, filepath.FromSlash(tc.from), out.Inputs["from"])
			assert.Equal(t, filepath.FromSlash(tc.to), out.Inputs["to"])
		})
	}
}
