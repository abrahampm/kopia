package server

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kopia/kopia/repo"
)

func Test_validateRepoID_valid(t *testing.T) {
	cases := []string{
		"repository",
		"repository-1733368000000",
		"nas_backup",
		"b2-cloud-01",
		"A",
	}

	for _, id := range cases {
		t.Run(id, func(t *testing.T) {
			require.NoError(t, validateRepoID(id))
		})
	}
}

func Test_validateRepoID_invalid(t *testing.T) {
	cases := []struct {
		name string
		id   string
	}{
		{"empty", ""},
		{"leading_dash", "-repo"},
		{"leading_underscore", "_repo"},
		{"dot", "repo.1"},
		{"path_traversal", "../secret"},
		{"slash", "a/b"},
		{"backslash", `a\b`},
		{"space", "my repo"},
		{"too_long", "a" + string(make([]byte, 65))},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Error(t, validateRepoID(tc.id))
		})
	}
}

func Test_repoIDFromConfigFile_success(t *testing.T) {
	cases := []struct {
		path string
		want string
	}{
		{"/app/config/repository.config", "repository"},
		{"/app/config/nas-backup.config", "nas-backup"},
		{"/app/config/custom.json", "repository"},
		{"repository.config", "repository"},
	}

	for _, tc := range cases {
		t.Run(tc.path, func(t *testing.T) {
			require.Equal(t, tc.want, repoIDFromConfigFile(tc.path))
		})
	}
}

func Test_discoverConfigFiles_success(t *testing.T) {
	dir := t.TempDir()
	primary := filepath.Join(dir, "repository.config")

	// Create valid secondary configs, invalid files, and a subdirectory.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "b2-cloud.config"), []byte("{}"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "nas.config"), []byte("{}"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ui-preferences.json"), []byte("{}"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "bad name.config"), []byte("{}"), 0o600))
	require.NoError(t, os.Mkdir(filepath.Join(dir, "subdir.config"), 0o700))

	got, err := discoverConfigFiles(primary)
	require.NoError(t, err)
	require.Equal(t, []discoveredRepoConfig{
		{id: "repository", configFile: primary},
		{id: "b2-cloud", configFile: filepath.Join(dir, "b2-cloud.config")},
		{id: "nas", configFile: filepath.Join(dir, "nas.config")},
	}, got)
}

func Test_discoverConfigFiles_missingDir(t *testing.T) {
	primary := filepath.Join(t.TempDir(), "does-not-exist", "repository.config")

	got, err := discoverConfigFiles(primary)
	require.NoError(t, err)
	require.Equal(t, []discoveredRepoConfig{
		{id: "repository", configFile: primary},
	}, got)
}

func Test_optionsForRepo_cacheIsolation(t *testing.T) {
	baseCache := filepath.Join(t.TempDir(), "cache")
	connOpts := &repo.ConnectOptions{}
	connOpts.CacheDirectory = baseCache

	base := Options{
		ConfigFile:     "/app/config/repository.config",
		ConnectOptions: connOpts,
	}

	primaryOpts := optionsForRepo(&base, "repository", "repository", "/app/config/repository.config")
	require.Equal(t, baseCache, primaryOpts.ConnectOptions.CacheDirectory)
	require.Equal(t, "/app/config/repository.config", primaryOpts.ConfigFile)

	secondaryOpts := optionsForRepo(&base, "b2-cloud", "repository", "/app/config/b2-cloud.config")
	require.Equal(t, filepath.Join(baseCache, "b2-cloud"), secondaryOpts.ConnectOptions.CacheDirectory)
	require.Equal(t, "/app/config/b2-cloud.config", secondaryOpts.ConfigFile)

	// Verify base ConnectOptions was not mutated.
	require.Equal(t, baseCache, base.ConnectOptions.CacheDirectory)
}
