package shell

import (
	"context"
	"net/url"
	"strings"

	semver "github.com/gruntwork-io/terragrunt/internal/semver"

	"github.com/gruntwork-io/terragrunt/internal/git"
	"github.com/gruntwork-io/terragrunt/internal/redact"
	"github.com/gruntwork-io/terragrunt/internal/venv"
	"github.com/gruntwork-io/terragrunt/pkg/log"
)

const (
	gitPrefix = "git::"
	refsTags  = "refs/tags/"
)

// GitRepoTags fetches git repository tags from passed url.
func GitRepoTags(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	workingDir string,
	gitRepo *url.URL,
) ([]string, error) {
	repoPath := gitRepo.String()
	// remove git:: part if present
	repoPath = strings.TrimPrefix(repoPath, gitPrefix)

	runner, err := git.NewGitRunner(v)
	if err != nil {
		return nil, err
	}

	l.Debugf("Listing the tags of %s", redact.NewURL(repoPath))

	results, err := runner.WithWorkDir(workingDir).LsRemoteTags(ctx, repoPath)
	if err != nil {
		return nil, err
	}

	tags := make([]string, 0, len(results))
	for _, result := range results {
		tags = append(tags, result.Ref)
	}

	return tags, nil
}

// GitLastReleaseTag fetches git repository last release tag.
func GitLastReleaseTag(
	ctx context.Context,
	l log.Logger,
	v *venv.Venv,
	workingDir string,
	gitRepo *url.URL,
) (string, error) {
	tags, err := GitRepoTags(ctx, l, v, workingDir, gitRepo)
	if err != nil {
		return "", err
	}

	if len(tags) == 0 {
		return "", nil
	}

	return LastReleaseTag(tags), nil
}

// LastReleaseTag returns last release tag from passed tags slice.
func LastReleaseTag(tags []string) string {
	semverTags := extractSemVerTags(tags)
	if len(semverTags) == 0 {
		return ""
	}
	// find last semver tag
	lastVersion := semverTags[0]
	for _, ver := range semverTags {
		if ver.GreaterThanOrEqual(lastVersion) {
			lastVersion = ver
		}
	}

	return lastVersion.Original()
}

// extractSemVerTags - extract semver tags from passed tags slice.
func extractSemVerTags(tags []string) []*semver.Version {
	var semverTags []*semver.Version

	for _, tag := range tags {
		t := strings.TrimPrefix(tag, refsTags)
		if v, err := semver.Parse(t); err == nil {
			// consider only semver tags
			semverTags = append(semverTags, v)
		}
	}

	return semverTags
}
