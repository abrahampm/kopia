package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/gorilla/mux"

	"github.com/kopia/kopia/internal/serverapi"
)

func (m *Manager) setupRepoManagementHandlers(router *mux.Router, defaultSrv *Server) {
	router.HandleFunc("/api/v1/repos", defaultSrv.handleUIPossiblyNotConnected(m.handleReposList)).Methods(http.MethodGet)

	if !m.multiRepoEnabled {
		return
	}

	router.HandleFunc("/api/v1/repos", defaultSrv.handleUIPossiblyNotConnected(m.handleReposCreateSlot)).Methods(http.MethodPost)
	router.HandleFunc("/api/v1/repos/{repoID}/unlock", defaultSrv.handleUIPossiblyNotConnected(m.handleRepoUnlock)).Methods(http.MethodPost)
	router.HandleFunc("/api/v1/repos/{repoID}/reconnect", defaultSrv.handleUIPossiblyNotConnected(m.handleRepoReconnect)).Methods(http.MethodPost)
	router.HandleFunc("/api/v1/repos/{repoID}", defaultSrv.handleUIPossiblyNotConnected(m.handleRepoRemove)).Methods(http.MethodDelete)
	router.PathPrefix("/api/v1/repos/{repoID}/").HandlerFunc(m.handleRepoScopedProxy)
}

func (m *Manager) handleReposList(_ context.Context, _ requestContext) (any, *apiError) {
	entries := m.sortedEntries()
	repos := make([]*serverapi.RepositoryInfo, 0, len(entries))

	for _, entry := range entries {
		repos = append(repos, m.buildRepositoryInfo(entry))
	}

	return &serverapi.RepositoriesResponse{
		MultiRepoEnabled: m.multiRepoEnabled,
		DefaultRepoID:    m.defaultID,
		Repositories:     repos,
	}, nil
}

func (m *Manager) handleReposCreateSlot(ctx context.Context, rc requestContext) (any, *apiError) {
	var req serverapi.CreateRepositorySlotRequest

	if len(rc.body) > 0 {
		if err := json.Unmarshal(rc.body, &req); err != nil {
			return nil, unableToDecodeRequest(err)
		}
	}

	id, configFile, err := m.CreateSlot(ctx, req.ID)
	if err != nil {
		return nil, requestError(serverapi.ErrorMalformedRequest, err.Error())
	}

	return &serverapi.CreateRepositorySlotResponse{
		ID:         id,
		ConfigFile: configFile,
	}, nil
}

func (m *Manager) handleRepoUnlock(ctx context.Context, rc requestContext) (any, *apiError) {
	repoID := rc.muxVar("repoID")

	var req serverapi.UnlockRepositoryRequest
	if err := json.Unmarshal(rc.body, &req); err != nil {
		return nil, unableToDecodeRequest(err)
	}

	waitTime := syncConnectWaitTime
	if req.SyncWaitTimeSeconds != 0 {
		waitTime = time.Duration(req.SyncWaitTimeSeconds) * time.Second
	}

	return m.unlockRepository(ctx, repoID, req.Password, waitTime)
}

func (m *Manager) handleRepoReconnect(ctx context.Context, rc requestContext) (any, *apiError) {
	repoID := rc.muxVar("repoID")

	if apiErr := m.reconnectRepository(ctx, repoID); apiErr != nil {
		return nil, apiErr
	}

	entry := m.getEntry(repoID)
	if entry == nil {
		return nil, notFoundError("repository not found")
	}

	return m.buildRepositoryInfo(entry), nil
}

func (m *Manager) handleRepoRemove(ctx context.Context, rc requestContext) (any, *apiError) {
	repoID := rc.muxVar("repoID")

	if m.getEntry(repoID) == nil {
		return nil, notFoundError("repository not found")
	}

	if err := m.RemoveSlot(ctx, repoID); err != nil {
		return nil, internalServerError(err)
	}

	return &serverapi.Empty{}, nil
}

func (m *Manager) handleRepoScopedProxy(w http.ResponseWriter, r *http.Request) {
	repoID := mux.Vars(r)["repoID"]

	entry := m.getEntry(repoID)
	if entry == nil || entry.router == nil {
		defaultSrv := m.DefaultServer()
		rc := defaultSrv.captureRequestContext(w, r)

		// Authenticate before reporting 404 to prevent unauthenticated repository ID enumeration.
		//nolint:contextcheck
		if !defaultSrv.isAuthenticated(rc) {
			return
		}

		http.Error(w, "Repository not found.\n", http.StatusNotFound)

		return
	}

	prefix := "/api/v1/repos/" + repoID
	subpath := strings.TrimPrefix(r.URL.Path, prefix)

	r2 := r.Clone(r.Context())
	r2.URL = new(url.URL)
	*r2.URL = *r.URL
	r2.URL.Path = "/api/v1" + subpath
	r2.URL.RawPath = ""

	entry.router.ServeHTTP(w, r2)
}
