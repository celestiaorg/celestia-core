package main

import (
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	e2e "github.com/cometbft/cometbft/test/e2e/pkg"
	"github.com/cometbft/cometbft/version"
)

// TestGenerator tests that only valid manifests are generated
func TestGenerator(t *testing.T) {
	cfg := &generateConfig{
		randSource: rand.New(rand.NewSource(randomSeed)),
	}
	manifests, err := Generate(cfg)
	require.NoError(t, err)

	for idx, m := range manifests {
		t.Run(fmt.Sprintf("Case%04d", idx), func(t *testing.T) {
			infra, err := e2e.NewDockerInfrastructureData(m)
			require.NoError(t, err)
			_, err = e2e.NewTestnetFromManifest(m, filepath.Join(t.TempDir(), fmt.Sprintf("Case%04d", idx)), infra)
			require.NoError(t, err)
		})
	}
}

func TestVersionFinder(t *testing.T) {
	testCases := []struct {
		baseVer        string
		tags           []string
		expectedLatest string
	}{
		{
			baseVer:        "v0.34.0",
			tags:           []string{"v0.34.0", "v0.34.1", "v0.34.2", "v0.34.3-rc1", "v0.34.3", "v0.35.0", "v0.35.1", "v0.36.0-rc1"},
			expectedLatest: "v0.34.3",
		},
		{
			baseVer:        "v0.38.0-dev",
			tags:           []string{"v0.34.0", "v0.34.1", "v0.34.2", "v0.37.0-rc2", "dev-v0.38.0"},
			expectedLatest: "",
		},
		{
			baseVer:        "v0.37.1-rc1",
			tags:           []string{"v0.36.0", "v0.37.0-rc1", "v0.37.0"},
			expectedLatest: "v0.37.0",
		},
		{
			baseVer:        "v1.0.0",
			tags:           []string{"v0.34.0", "v0.35.0", "v1.0.0", "v1.0.1"},
			expectedLatest: "v1.0.1",
		},
		{
			baseVer:        "v1.1.5",
			tags:           []string{"v0.35.0", "v1.0.0", "v1.0.1", "v1.1.1", "v1.1.2", "v1.1.3", "v1.1.4"},
			expectedLatest: "v1.1.4",
		},
	}
	for _, tc := range testCases {
		actualLatest, err := findLatestReleaseTag(tc.baseVer, tc.tags)
		require.NoError(t, err)
		assert.Equal(t, tc.expectedLatest, actualLatest)
	}
}

// TestGitRepoLatestReleaseVersion reads the tags of a repository that the git
// command made. Only annotated tags count as releases.
func TestGitRepoLatestReleaseVersion(t *testing.T) {
	dir := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(),
			"GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1",
			"GIT_AUTHOR_NAME=test", "GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=test", "GIT_COMMITTER_EMAIL=test@example.com",
		)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
	}
	parts := strings.Split(version.TMCoreSemVer, ".")
	tag := func(patch int) string { return fmt.Sprintf("v%s.%s.%d", parts[0], parts[1], patch) }

	git("init", "-q")
	git("commit", "-q", "--allow-empty", "-m", "first")
	git("tag", "-a", tag(1), "-m", "release")
	git("tag", "-a", tag(2), "-m", "release")
	git("tag", tag(3))

	// Start below the root of the repository, as the generator can.
	sub := filepath.Join(dir, "sub")
	require.NoError(t, os.Mkdir(sub, 0o755))
	latest, err := gitRepoLatestReleaseVersion(sub)
	require.NoError(t, err)
	require.Equal(t, tag(2), latest)

	// A clone keeps its objects and tags in packs.
	git("gc", "-q")
	latest, err = gitRepoLatestReleaseVersion(sub)
	require.NoError(t, err)
	require.Equal(t, tag(2), latest)

	_, err = gitRepoLatestReleaseVersion(t.TempDir())
	require.Error(t, err)
}

// TestGeneratorNetemPerturbations tests that random testnets include the
// latency and partition perturbations.
func TestGeneratorNetemPerturbations(t *testing.T) {
	cfg := &generateConfig{
		randSource: rand.New(rand.NewSource(randomSeed)),
	}
	manifests, err := Generate(cfg)
	require.NoError(t, err)

	found := map[string]bool{}
	for _, m := range manifests {
		for _, node := range m.Nodes {
			for _, p := range node.Perturb {
				found[p] = true
			}
		}
	}
	assert.True(t, found[string(e2e.PerturbationLatency)], "no node has the latency perturbation")
	assert.True(t, found[string(e2e.PerturbationPartition)], "no node has the partition perturbation")
}
