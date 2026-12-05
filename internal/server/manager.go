package server

import (
	"context"
	stderrors "errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/gorilla/mux"
	"github.com/pkg/errors"

	"github.com/kopia/kopia/internal/clock"
	"github.com/kopia/kopia/internal/passwordpersist"
	"github.com/kopia/kopia/internal/serverapi"
	"github.com/kopia/kopia/repo"
)

// OpenRepositoryFunc opens an existing repository configuration file.
// Returning (nil, nil) indicates the configuration file does not exist yet.
type OpenRepositoryFunc func(ctx context.Context, configFile string) (repo.Repository, error)

type managedRepo struct {
	id         string
	configFile string
	srv        *Server
	router     *mux.Router

	stateMu sync.RWMutex
	// +checklocks:stateMu
	needsPassword bool
	// +checklocks:stateMu
	lastErr string
}

func (mr *managedRepo) setInitError(err error) {
	mr.stateMu.Lock()
	defer mr.stateMu.Unlock()

	if err == nil {
		mr.needsPassword = false
		mr.lastErr = ""

		return
	}

	mr.needsPassword = isPasswordInitError(err)
	mr.lastErr = err.Error()
}

func (mr *managedRepo) clearInitError() {
	mr.setInitError(nil)
}

func (mr *managedRepo) initErrorState() (needsPassword bool, lastErr string) {
	mr.stateMu.RLock()
	defer mr.stateMu.RUnlock()

	return mr.needsPassword, mr.lastErr
}

func isPasswordInitError(err error) bool {
	return errors.Is(err, passwordpersist.ErrPasswordNotFound) || errors.Is(err, repo.ErrInvalidPassword)
}

// Manager coordinates one or more concurrent Server instances backed by *.config files
// in a shared configuration directory.
type Manager struct {
	//nolint:containedctx
	rootctx context.Context // +checklocksignore

	baseOptions      Options
	defaultID        string
	configDir        string
	multiRepoEnabled bool
	enableControlAPI bool
	enableUI         bool
	openRepo         OpenRepositoryFunc

	mu sync.RWMutex
	// +checklocks:mu
	entries map[string]*managedRepo
}

// NewManager creates a Manager for single-repository or multi-repository operation.
func NewManager(ctx context.Context, baseOpts *Options, multiRepo bool, openRepo OpenRepositoryFunc) (*Manager, error) {
	if baseOpts == nil {
		return nil, errors.New("missing server options")
	}

	opts := *baseOpts
	if opts.AuthCookieSigningKey == "" {
		// Ensure all managed servers share the same signing key for auth and CSRF cookies.
		opts.AuthCookieSigningKey = uuid.New().String()
	}

	defaultID := repoIDFromConfigFile(opts.ConfigFile)

	mgr := &Manager{
		rootctx:          ctx,
		baseOptions:      opts,
		defaultID:        defaultID,
		configDir:        filepath.Dir(opts.ConfigFile),
		multiRepoEnabled: multiRepo,
		openRepo:         openRepo,
		entries:          map[string]*managedRepo{},
	}

	configs := []discoveredRepoConfig{
		{
			id:         defaultID,
			configFile: opts.ConfigFile,
		},
	}

	if multiRepo {
		discovered, err := discoverConfigFiles(opts.ConfigFile)
		if err != nil {
			return nil, errors.Wrap(err, "unable to discover repository configurations")
		}

		configs = discovered
	}

	mgr.mu.Lock()
	defer mgr.mu.Unlock()

	for _, cfg := range configs {
		if err := mgr.registerRepoLocked(ctx, cfg.id, cfg.configFile); err != nil {
			return nil, errors.Wrapf(err, "unable to initialize server for repository %q", cfg.id)
		}
	}

	return mgr, nil
}

// +checklocks:m.mu
func (m *Manager) registerRepoLocked(ctx context.Context, repoID, configFile string) error {
	repoOpts := optionsForRepo(&m.baseOptions, repoID, m.defaultID, configFile)

	srv, err := New(ctx, &repoOpts)
	if err != nil {
		return errors.Wrap(err, "unable to create server")
	}

	mr := &managedRepo{
		id:         repoID,
		configFile: configFile,
		srv:        srv,
	}

	if m.enableUI || m.enableControlAPI {
		mr.router = m.buildRepoRouter(srv)
	}

	m.entries[repoID] = mr

	return nil
}

func (m *Manager) buildRepoRouter(srv *Server) *mux.Router {
	r := mux.NewRouter()

	if m.enableControlAPI {
		srv.SetupControlAPIHandlers(r)
	}

	if m.enableUI {
		srv.SetupHTMLUIAPIHandlers(r)
	}

	return r
}

// DefaultServer returns the primary repository's Server instance.
func (m *Manager) DefaultServer() *Server {
	m.mu.RLock()
	defer m.mu.RUnlock()

	return m.entries[m.defaultID].srv
}

// MultiRepoEnabled reports whether multi-repository mode is active.
func (m *Manager) MultiRepoEnabled() bool {
	return m.multiRepoEnabled
}

// InitRepositories initializes all discovered repositories.
// In single-repository mode, it preserves exact legacy synchronous/async startup semantics.
// In multi-repository mode, initialization never blocks HTTP startup or healthy repositories
// if an individual repository is locked or its storage is offline.
func (m *Manager) InitRepositories(ctx context.Context, asyncConnect bool) error {
	if !m.multiRepoEnabled {
		entry := m.getEntry(m.defaultID)
		if entry == nil {
			return errors.New("default repository not registered")
		}

		return m.initSingleRepo(ctx, entry, asyncConnect)
	}

	entries := m.sortedEntries()

	for _, entry := range entries {
		m.initManagedRepoAsync(ctx, entry, asyncConnect)
	}

	return nil
}

func (m *Manager) initSingleRepo(ctx context.Context, entry *managedRepo, asyncConnect bool) error {
	initialize := func(ctx context.Context) (repo.Repository, error) {
		return m.openRepo(ctx, entry.configFile)
	}

	if asyncConnect {
		initialize = RetryInitRepository(initialize)
	}

	if _, err := entry.srv.InitRepositoryAsync(ctx, "Open", initialize, !asyncConnect); err != nil {
		return errors.Wrap(err, "unable to initialize repository")
	}

	return nil
}

func (m *Manager) initManagedRepoAsync(ctx context.Context, entry *managedRepo, retryOnTransientError bool) {
	if _, err := os.Stat(entry.configFile); os.IsNotExist(err) {
		return
	}

	entry.clearInitError()

	initialize := m.makeResilientInitializer(entry, retryOnTransientError)

	if _, err := entry.srv.InitRepositoryAsync(ctx, "Open", initialize, false); err != nil {
		entry.setInitError(err)
		userLog(ctx).Warnf("unable to start initialization for repository %q: %v", entry.id, err)
	}
}

func (m *Manager) makeResilientInitializer(entry *managedRepo, retryOnTransientError bool) InitRepositoryFunc {
	return func(ctx context.Context) (repo.Repository, error) {
		nextSleepTime := retryInitRepositorySleepOnError

		for {
			if cerr := ctx.Err(); cerr != nil {
				//nolint:wrapcheck
				return nil, cerr
			}

			rep, err := m.openRepo(ctx, entry.configFile)
			if err == nil {
				entry.clearInitError()
				return rep, nil
			}

			entry.setInitError(err)

			if !retryOnTransientError || isPasswordInitError(err) {
				userLog(ctx).Warnf("repository %q could not be opened: %v", entry.id, err)
				return nil, err
			}

			userLog(ctx).Warnf("repository %q unavailable: %v; retrying in %v", entry.id, err, nextSleepTime)

			if !clock.SleepInterruptibly(ctx, nextSleepTime) {
				return nil, ctx.Err()
			}

			nextSleepTime *= 2
			if nextSleepTime > maxRetryInitRepositorySleepOnError {
				nextSleepTime = maxRetryInitRepositorySleepOnError
			}
		}
	}
}

// CreateSlot registers a new disconnected repository slot in the manager.
func (m *Manager) CreateSlot(ctx context.Context, requestedID string) (string, string, error) {
	if !m.multiRepoEnabled {
		return "", "", errors.New("multi-repository mode is not enabled")
	}

	repoID := requestedID
	if repoID == "" {
		repoID = fmt.Sprintf("%s-%d", defaultRepositoryID, clock.Now().UnixMilli())
	}

	if err := validateRepoID(repoID); err != nil {
		return "", "", err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if _, exists := m.entries[repoID]; exists {
		return "", "", errors.Errorf("repository %q already exists", repoID)
	}

	configFile := filepath.Join(m.configDir, repoID+configFileSuffix)

	if err := m.registerRepoLocked(ctx, repoID, configFile); err != nil {
		return "", "", err
	}

	return repoID, configFile, nil
}

// RemoveSlot disconnects a repository and, for non-default repositories, removes its slot.
func (m *Manager) RemoveSlot(ctx context.Context, repoID string) error {
	if !m.multiRepoEnabled {
		return errors.New("multi-repository mode is not enabled")
	}

	entry := m.getEntry(repoID)
	if entry == nil {
		return errors.Errorf("repository %q not found", repoID)
	}

	if err := entry.srv.SetRepository(ctx, nil); err != nil {
		return errors.Wrap(err, "unable to close repository")
	}

	if _, err := os.Stat(entry.configFile); err == nil {
		if err := repo.Disconnect(ctx, entry.configFile); err != nil {
			return errors.Wrap(err, "unable to disconnect repository")
		}
	}

	if err := entry.srv.getOptions().PasswordPersist.DeletePassword(ctx, entry.configFile); err != nil {
		return errors.Wrap(err, "unable to delete persisted password")
	}

	entry.clearInitError()

	if repoID != m.defaultID {
		m.mu.Lock()
		delete(m.entries, repoID)
		m.mu.Unlock()
	}

	return nil
}

// unlockRepository opens an existing disconnected repository config with the provided password.
func (m *Manager) unlockRepository(ctx context.Context, repoID, password string, waitTime time.Duration) (*serverapi.StatusResponse, *apiError) {
	entry := m.getEntry(repoID)
	if entry == nil {
		return nil, notFoundError("repository not found")
	}

	if entry.srv.Repository() != nil {
		return nil, requestError(serverapi.ErrorAlreadyConnected, "already connected")
	}

	if _, err := os.Stat(entry.configFile); os.IsNotExist(err) {
		return nil, notFoundError("repository configuration not found")
	}

	opts := entry.srv.getOptions()

	taskID, err := entry.srv.InitRepositoryAsync(ctx, "Open", func(ctx context.Context) (repo.Repository, error) {
		rep, err := openExistingConfig(ctx, entry.configFile, password, opts)
		if err != nil {
			entry.setInitError(err)
			return nil, err
		}

		entry.clearInitError()

		return rep, nil
	}, false)
	if err != nil {
		return nil, repoErrorToAPIError(err)
	}

	if waitTime == 0 {
		waitTime = syncConnectWaitTime
	}

	if ti, ok := entry.srv.taskManager().WaitForTask(ctx, taskID, waitTime); ok && ti.Error != nil {
		return nil, repoErrorToAPIError(ti.Error)
	}

	status, apiErr := handleRepoStatus(ctx, requestContext{
		rep: entry.srv.Repository(),
		srv: entry.srv,
	})
	if apiErr != nil {
		return nil, apiErr
	}

	res, ok := status.(*serverapi.StatusResponse)
	if !ok {
		return nil, internalServerError(errors.New("unexpected status response type"))
	}

	return res, nil
}

// reconnectRepository retries opening an existing disconnected repository using persisted or default credentials.
func (m *Manager) reconnectRepository(ctx context.Context, repoID string) *apiError {
	entry := m.getEntry(repoID)
	if entry == nil {
		return notFoundError("repository not found")
	}

	if entry.srv.Repository() != nil {
		return nil
	}

	if _, err := os.Stat(entry.configFile); os.IsNotExist(err) {
		return notFoundError("repository configuration not found")
	}

	if entry.srv.getInitRepositoryTaskID() != "" {
		return nil
	}

	m.initManagedRepoAsync(ctx, entry, false)

	return nil
}

// Refresh refreshes all managed repositories.
func (m *Manager) Refresh() {
	for _, entry := range m.sortedEntries() {
		entry.srv.Refresh()
	}
}

// Close cleanly disconnects all managed repositories.
func (m *Manager) Close(ctx context.Context) error {
	var errs []error

	for _, entry := range m.sortedEntries() {
		if err := entry.srv.SetRepository(ctx, nil); err != nil {
			errs = append(errs, errors.Wrapf(err, "error disconnecting repository %q", entry.id))
		}
	}

	return stderrors.Join(errs...)
}

func (m *Manager) getEntry(repoID string) *managedRepo {
	m.mu.RLock()
	defer m.mu.RUnlock()

	return m.entries[repoID]
}

func (m *Manager) sortedEntries() []*managedRepo {
	m.mu.RLock()
	cloned := maps.Clone(m.entries)
	m.mu.RUnlock()

	result := make([]*managedRepo, 0, len(cloned))
	for _, entry := range cloned {
		result = append(result, entry)
	}

	sort.Slice(result, func(i, j int) bool {
		if result[i].id == m.defaultID {
			return true
		}

		if result[j].id == m.defaultID {
			return false
		}

		return result[i].id < result[j].id
	})

	return result
}

func (m *Manager) buildRepositoryInfo(entry *managedRepo) *serverapi.RepositoryInfo {
	rep := entry.srv.Repository()
	info := &serverapi.RepositoryInfo{
		ID:               entry.id,
		ConfigFile:       entry.configFile,
		InitRepoTaskID:   entry.srv.getInitRepositoryTaskID(),
		RunningTaskCount: entry.srv.runningTaskCount(),
	}

	if rep != nil {
		entry.clearInitError()
		populateConnectedRepoInfo(info, rep)

		return info
	}

	populateDisconnectedRepoInfo(info, entry)

	return info
}

func populateConnectedRepoInfo(info *serverapi.RepositoryInfo, rep repo.Repository) {
	cliOpts := rep.ClientOptions()
	info.Connected = true
	info.ConfigExists = true
	info.Description = cliOpts.Description
	info.ReadOnly = cliOpts.ReadOnly

	if dr, ok := rep.(repo.DirectRepository); ok {
		info.Storage = dr.BlobReader().ConnectionInfo().Type
		return
	}

	type remoteRepository interface {
		APIServerURL() string
	}

	if rr, ok := rep.(remoteRepository); ok {
		info.APIServerURL = rr.APIServerURL()
	}
}

func populateDisconnectedRepoInfo(info *serverapi.RepositoryInfo, entry *managedRepo) {
	info.NeedsPassword, info.Error = entry.initErrorState()

	lc, err := repo.LoadConfigFromFile(entry.configFile)
	if err != nil {
		info.Description = entry.id
		return
	}

	info.ConfigExists = true
	info.Description = lc.Description
	info.ReadOnly = lc.ReadOnly

	if info.Description == "" {
		info.Description = entry.id
	}

	if lc.Storage != nil {
		info.Storage = lc.Storage.Type
	}

	if lc.APIServer != nil {
		info.APIServerURL = lc.APIServer.BaseURL
	}
}

// SetupHandlers configures all HTTP routes for both single-repository and multi-repository operation.
func (m *Manager) SetupHandlers(router *mux.Router, enableControlAPI, enableUI bool, staticFS http.FileSystem) {
	m.mu.Lock()
	m.enableControlAPI = enableControlAPI
	m.enableUI = enableUI

	for _, entry := range m.entries {
		entry.router = m.buildRepoRouter(entry.srv)
	}

	defaultSrv := m.entries[m.defaultID].srv
	m.mu.Unlock()

	if enableUI {
		m.setupRepoManagementHandlers(router, defaultSrv)
	}

	if enableControlAPI {
		defaultSrv.SetupControlAPIHandlers(router)
	}

	if enableUI {
		defaultSrv.SetupHTMLUIAPIHandlers(router)

		if staticFS != nil {
			defaultSrv.ServeStaticFiles(router, staticFS)
		}
	}
}
