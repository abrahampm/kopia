package server

import (
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/pkg/errors"
)

const (
	configFileSuffix    = ".config"
	defaultRepositoryID = "repository"
)

var validRepoIDPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,63}$`)

type discoveredRepoConfig struct {
	id         string
	configFile string
}

// validateRepoID validates that a repository identifier is a safe single-segment filename stem.
func validateRepoID(id string) error {
	if !validRepoIDPattern.MatchString(id) {
		return errors.Errorf("invalid repository ID %q: must match %s", id, validRepoIDPattern.String())
	}

	return nil
}

// repoIDFromConfigFile derives a repository ID from a config file path.
func repoIDFromConfigFile(configFile string) string {
	base := filepath.Base(configFile)
	id := strings.TrimSuffix(base, configFileSuffix)

	if id == "" || validateRepoID(id) != nil {
		return defaultRepositoryID
	}

	return id
}

// discoverConfigFiles discovers the primary repository config file and any sibling *.config files
// in the same directory, matching KopiaUI's multi-repository naming convention.
func discoverConfigFiles(primaryConfigFile string) ([]discoveredRepoConfig, error) {
	defaultID := repoIDFromConfigFile(primaryConfigFile)
	configDir := filepath.Dir(primaryConfigFile)

	result := []discoveredRepoConfig{
		{
			id:         defaultID,
			configFile: primaryConfigFile,
		},
	}

	entries, err := os.ReadDir(configDir)
	if err != nil {
		if os.IsNotExist(err) {
			return result, nil
		}

		return nil, errors.Wrap(err, "unable to read configuration directory")
	}

	var secondary []discoveredRepoConfig

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}

		name := entry.Name()
		if !strings.HasSuffix(name, configFileSuffix) {
			continue
		}

		id := strings.TrimSuffix(name, configFileSuffix)
		if id == defaultID || validateRepoID(id) != nil {
			continue
		}

		secondary = append(secondary, discoveredRepoConfig{
			id:         id,
			configFile: filepath.Join(configDir, name),
		})
	}

	sort.Slice(secondary, func(i, j int) bool {
		return secondary[i].id < secondary[j].id
	})

	return append(result, secondary...), nil
}

// optionsForRepo creates an isolated per-repository copy of Options.
// Secondary repositories receive a dedicated cache subdirectory when a shared CacheDirectory is configured.
func optionsForRepo(base *Options, repoID, defaultID, configFile string) Options {
	o := *base
	o.ConfigFile = configFile

	if base.ConnectOptions != nil {
		co := *base.ConnectOptions
		if repoID != defaultID && co.CacheDirectory != "" {
			co.CacheDirectory = filepath.Join(co.CacheDirectory, repoID)
		}

		o.ConnectOptions = &co
	}

	return o
}
