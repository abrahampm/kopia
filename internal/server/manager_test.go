package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/mux"
	"github.com/pkg/errors"
	"github.com/stretchr/testify/require"

	"github.com/kopia/kopia/internal/auth"
	"github.com/kopia/kopia/internal/passwordpersist"
	"github.com/kopia/kopia/internal/server"
	"github.com/kopia/kopia/internal/serverapi"
	"github.com/kopia/kopia/internal/testlogging"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/repo/blob/filesystem"
)

const (
	testMultiRepoUser = "ui-user"
	testMultiRepoPass = "ui-secret"
)

func createFilesystemRepoConfig(t *testing.T, ctx context.Context, configFile, storageDir, password, description string) {
	t.Helper()

	require.NoError(t, os.MkdirAll(storageDir, 0o700))

	st, err := filesystem.New(ctx, &filesystem.Options{Path: storageDir}, true)
	require.NoError(t, err)

	defer st.Close(ctx)

	require.NoError(t, repo.Initialize(ctx, st, &repo.NewRepositoryOptions{}, password))

	connOpts := &repo.ConnectOptions{}
	connOpts.Username = "test-user"
	connOpts.Hostname = "test-host"
	connOpts.Description = description
	connOpts.CacheDirectory = filepath.Join(t.TempDir(), "cache")

	require.NoError(t, repo.Connect(ctx, configFile, st, password, connOpts))
}

func newTestManagerServer(
	t *testing.T,
	ctx context.Context,
	primaryConfig string,
	cacheDir string,
	multiRepo bool,
	persist passwordpersist.Strategy,
	openFn server.OpenRepositoryFunc,
) (*server.Manager, *httptest.Server) {
	t.Helper()

	connOpts := &repo.ConnectOptions{}
	connOpts.Username = "test-user"
	connOpts.Hostname = "test-host"
	connOpts.CacheDirectory = cacheDir
	connOpts.ContentCacheSizeBytes = 1e6

	opts := &server.Options{
		ConfigFile:             primaryConfig,
		ConnectOptions:         connOpts,
		RefreshInterval:        time.Hour,
		Authenticator:          auth.AuthenticateSingleUser(testMultiRepoUser, testMultiRepoPass),
		Authorizer:             auth.DefaultAuthorizer(),
		PasswordPersist:        persist,
		UIUser:                 testMultiRepoUser,
		ServerControlUser:      "server-control",
		DisableCSRFTokenChecks: true,
	}

	mgr, err := server.NewManager(ctx, opts, multiRepo, openFn)
	require.NoError(t, err)

	t.Cleanup(func() {
		require.NoError(t, mgr.Close(ctx))
	})

	router := mux.NewRouter()
	mgr.SetupHandlers(router, true, true, nil)

	ts := httptest.NewServer(router)
	t.Cleanup(ts.Close)

	return mgr, ts
}

func doAuthedJSON(t *testing.T, ts *httptest.Server, method, path string, body any) (int, []byte) {
	t.Helper()

	var reader io.Reader

	if body != nil {
		b, err := json.Marshal(body)
		require.NoError(t, err)

		reader = bytes.NewReader(b)
	}

	req, err := http.NewRequestWithContext(context.Background(), method, ts.URL+path, reader)
	require.NoError(t, err)

	req.SetBasicAuth(testMultiRepoUser, testMultiRepoPass)

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)

	defer resp.Body.Close()

	respBytes, err := io.ReadAll(resp.Body)
	require.NoError(t, err)

	return resp.StatusCode, respBytes
}

func fetchReposByID(t *testing.T, ts *httptest.Server) map[string]*serverapi.RepositoryInfo {
	t.Helper()

	statusCode, body := doAuthedJSON(t, ts, http.MethodGet, "/api/v1/repos", nil)
	if statusCode != http.StatusOK {
		return nil
	}

	var lr serverapi.RepositoriesResponse
	if err := json.Unmarshal(body, &lr); err != nil {
		return nil
	}

	byID := make(map[string]*serverapi.RepositoryInfo, len(lr.Repositories))
	for _, r := range lr.Repositories {
		byID[r.ID] = r
	}

	return byID
}

func Test_Manager_singleRepoMode(t *testing.T) {
	ctx := testlogging.Context(t)
	configDir := t.TempDir()
	primaryCfg := filepath.Join(configDir, "repository.config")
	secondaryCfg := filepath.Join(configDir, "secondary.config")

	createFilesystemRepoConfig(t, ctx, primaryCfg, filepath.Join(t.TempDir(), "s1"), "pass1", "Primary Repo")
	createFilesystemRepoConfig(t, ctx, secondaryCfg, filepath.Join(t.TempDir(), "s2"), "pass2", "Secondary Repo")

	mgr, ts := newTestManagerServer(t, ctx, primaryCfg, filepath.Join(t.TempDir(), "cache"), false, passwordpersist.File(), func(ctx context.Context, cfg string) (repo.Repository, error) {
		return repo.Open(ctx, cfg, "pass1", nil)
	})

	require.NoError(t, mgr.InitRepositories(ctx, false))

	statusCode, body := doAuthedJSON(t, ts, http.MethodGet, "/api/v1/repos", nil)
	require.Equal(t, http.StatusOK, statusCode)

	var listResp serverapi.RepositoriesResponse
	require.NoError(t, json.Unmarshal(body, &listResp))
	require.False(t, listResp.MultiRepoEnabled)
	require.Equal(t, "repository", listResp.DefaultRepoID)
	require.Len(t, listResp.Repositories, 1)
	require.True(t, listResp.Repositories[0].Connected)
	require.Equal(t, "Primary Repo", listResp.Repositories[0].Description)

	// Creating a slot must not be available in single-repo mode.
	statusCode, _ = doAuthedJSON(t, ts, http.MethodPost, "/api/v1/repos", map[string]string{"id": "extra"})
	require.Equal(t, http.StatusMethodNotAllowed, statusCode)
}

func Test_Manager_concurrentMultiRepoLifecycle(t *testing.T) {
	ctx := testlogging.Context(t)
	configDir := t.TempDir()
	cacheDir := filepath.Join(t.TempDir(), "cache")

	primaryCfg := filepath.Join(configDir, "repository.config")
	secondaryCfg := filepath.Join(configDir, "cloud.config")

	createFilesystemRepoConfig(t, ctx, primaryCfg, filepath.Join(t.TempDir(), "s1"), "pass1", "Local NAS")
	createFilesystemRepoConfig(t, ctx, secondaryCfg, filepath.Join(t.TempDir(), "s2"), "pass2", "Cloud Backup")

	passwords := map[string]string{
		primaryCfg:   "pass1",
		secondaryCfg: "pass2",
	}

	mgr, ts := newTestManagerServer(t, ctx, primaryCfg, cacheDir, true, passwordpersist.File(), func(ctx context.Context, cfg string) (repo.Repository, error) {
		return repo.Open(ctx, cfg, passwords[cfg], nil)
	})

	require.NoError(t, mgr.InitRepositories(ctx, false))

	require.Eventually(t, func() bool {
		byID := fetchReposByID(t, ts)
		return len(byID) == 2 && byID["repository"].Connected && byID["cloud"].Connected
	}, 10*time.Second, 50*time.Millisecond)

	// Update description on secondary repo only and verify primary is unaffected.
	statusCode, body := doAuthedJSON(t, ts, http.MethodPost, "/api/v1/repos/cloud/repo/description", repo.ClientOptions{
		Description: "Cloud Updated",
	})
	require.Equal(t, http.StatusOK, statusCode, string(body))

	var cloudStatus serverapi.StatusResponse
	require.NoError(t, json.Unmarshal(body, &cloudStatus))
	require.Equal(t, "Cloud Updated", cloudStatus.Description)

	// Legacy /api/v1/repo/status must still target the default repository.
	statusCode, body = doAuthedJSON(t, ts, http.MethodGet, "/api/v1/repo/status", nil)
	require.Equal(t, http.StatusOK, statusCode)

	var legacyStatus serverapi.StatusResponse
	require.NoError(t, json.Unmarshal(body, &legacyStatus))
	require.Equal(t, "Local NAS", legacyStatus.Description)

	// Create a third repository slot, create a repo inside it, and verify isolated cache directory.
	statusCode, body = doAuthedJSON(t, ts, http.MethodPost, "/api/v1/repos", serverapi.CreateRepositorySlotRequest{ID: "offsite"})
	require.Equal(t, http.StatusOK, statusCode, string(body))

	var slotResp serverapi.CreateRepositorySlotResponse
	require.NoError(t, json.Unmarshal(body, &slotResp))
	require.Equal(t, "offsite", slotResp.ID)

	thirdStorage := filepath.Join(t.TempDir(), "s3")
	require.NoError(t, os.MkdirAll(thirdStorage, 0o700))

	st3, err := filesystem.New(ctx, &filesystem.Options{Path: thirdStorage}, true)
	require.NoError(t, err)

	ci3 := st3.ConnectionInfo()
	require.NoError(t, st3.Close(ctx))

	createReq := serverapi.CreateRepositoryRequest{
		Storage:  ci3,
		Password: "pass3",
		ClientOptions: repo.ClientOptions{
			Description: "Offsite Disk",
		},
	}

	statusCode, body = doAuthedJSON(t, ts, http.MethodPost, "/api/v1/repos/offsite/repo/create", createReq)
	require.Equal(t, http.StatusOK, statusCode, string(body))

	lc3, err := repo.LoadConfigFromFile(slotResp.ConfigFile)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(cacheDir, "offsite"), lc3.Caching.CacheDirectory)

	// Remove the third slot and confirm other two remain connected.
	statusCode, body = doAuthedJSON(t, ts, http.MethodDelete, "/api/v1/repos/offsite", nil)
	require.Equal(t, http.StatusOK, statusCode, string(body))

	byID := fetchReposByID(t, ts)
	require.Len(t, byID, 2)
	require.True(t, byID["repository"].Connected)
	require.True(t, byID["cloud"].Connected)
}

func Test_Manager_offlineAndLockedResilience(t *testing.T) {
	ctx := testlogging.Context(t)
	configDir := t.TempDir()

	healthyCfg := filepath.Join(configDir, "repository.config")
	lockedCfg := filepath.Join(configDir, "locked.config")
	offlineCfg := filepath.Join(configDir, "offline-hdd.config")

	createFilesystemRepoConfig(t, ctx, healthyCfg, filepath.Join(t.TempDir(), "s-healthy"), "pass-healthy", "Healthy Repo")
	createFilesystemRepoConfig(t, ctx, lockedCfg, filepath.Join(t.TempDir(), "s-locked"), "pass-locked", "Locked Repo")
	createFilesystemRepoConfig(t, ctx, offlineCfg, filepath.Join(t.TempDir(), "s-offline"), "pass-offline", "Offline HDD")

	var hddOnline atomic.Bool

	mgr, ts := newTestManagerServer(t, ctx, healthyCfg, filepath.Join(t.TempDir(), "cache"), true, passwordpersist.None(), func(ctx context.Context, cfg string) (repo.Repository, error) {
		switch cfg {
		case healthyCfg:
			return repo.Open(ctx, cfg, "pass-healthy", nil)
		case lockedCfg:
			return nil, passwordpersist.ErrPasswordNotFound
		case offlineCfg:
			if !hddOnline.Load() {
				return nil, errors.New("storage path offline")
			}

			return repo.Open(ctx, cfg, "pass-offline", nil)
		default:
			return nil, nil
		}
	})

	require.NoError(t, mgr.InitRepositories(ctx, false))

	require.Eventually(t, func() bool {
		byID := fetchReposByID(t, ts)
		if len(byID) != 3 {
			return false
		}

		return byID["repository"].Connected &&
			!byID["locked"].Connected && byID["locked"].NeedsPassword && byID["locked"].Description == "Locked Repo" &&
			!byID["offline-hdd"].Connected && byID["offline-hdd"].Error != "" && byID["offline-hdd"].Description == "Offline HDD"
	}, 10*time.Second, 50*time.Millisecond)

	// Unlock locked repo with wrong password -> error.
	statusCode, body := doAuthedJSON(t, ts, http.MethodPost, "/api/v1/repos/locked/unlock", serverapi.UnlockRepositoryRequest{
		Password: "wrong-password",
	})
	require.Equal(t, http.StatusBadRequest, statusCode, string(body))

	// Unlock locked repo with correct password -> connected.
	statusCode, body = doAuthedJSON(t, ts, http.MethodPost, "/api/v1/repos/locked/unlock", serverapi.UnlockRepositoryRequest{
		Password: "pass-locked",
	})
	require.Equal(t, http.StatusOK, statusCode, string(body))

	var unlockStatus serverapi.StatusResponse
	require.NoError(t, json.Unmarshal(body, &unlockStatus))
	require.True(t, unlockStatus.Connected)

	// Bring offline HDD back online and trigger reconnect.
	hddOnline.Store(true)

	statusCode, body = doAuthedJSON(t, ts, http.MethodPost, "/api/v1/repos/offline-hdd/reconnect", nil)
	require.Equal(t, http.StatusOK, statusCode, string(body))

	require.Eventually(t, func() bool {
		sc, respBody := doAuthedJSON(t, ts, http.MethodGet, "/api/v1/repos/offline-hdd/repo/status", nil)
		if sc != http.StatusOK {
			return false
		}

		var st serverapi.StatusResponse

		return json.Unmarshal(respBody, &st) == nil && st.Connected
	}, 10*time.Second, 50*time.Millisecond)
}

func Test_Manager_unauthenticatedProxyDoesNotLeakRepoIDs(t *testing.T) {
	ctx := testlogging.Context(t)
	primaryCfg := filepath.Join(t.TempDir(), "repository.config")

	_, ts := newTestManagerServer(t, ctx, primaryCfg, filepath.Join(t.TempDir(), "cache"), true, passwordpersist.None(), func(_ context.Context, _ string) (repo.Repository, error) {
		return nil, nil
	})

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/v1/repos/does-not-exist/repo/status", http.NoBody)
	require.NoError(t, err)

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)

	defer resp.Body.Close()

	require.Equal(t, http.StatusUnauthorized, resp.StatusCode)
}
