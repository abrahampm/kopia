package serverapi

// RepositoryInfo describes a single repository managed by the server.
type RepositoryInfo struct {
	ID               string `json:"id"`
	Description      string `json:"description"`
	Connected        bool   `json:"connected"`
	ConfigFile       string `json:"configFile,omitempty"`
	ConfigExists     bool   `json:"configExists"`
	Storage          string `json:"storage,omitempty"`
	APIServerURL     string `json:"apiServerURL,omitempty"`
	ReadOnly         bool   `json:"readonly,omitempty"`
	InitRepoTaskID   string `json:"initTaskID,omitempty"`
	NeedsPassword    bool   `json:"needsPassword,omitempty"`
	Error            string `json:"error,omitempty"`
	RunningTaskCount int    `json:"runningTaskCount"`
}

// RepositoriesResponse is the response of GET /api/v1/repos.
type RepositoriesResponse struct {
	MultiRepoEnabled bool              `json:"multiRepoEnabled"`
	DefaultRepoID    string            `json:"defaultRepoID"`
	Repositories     []*RepositoryInfo `json:"repositories"`
}

// CreateRepositorySlotRequest requests creation of a new repository configuration slot.
type CreateRepositorySlotRequest struct {
	ID string `json:"id,omitempty"`
}

// CreateRepositorySlotResponse returns metadata for a newly created repository slot.
type CreateRepositorySlotResponse struct {
	ID         string `json:"id"`
	ConfigFile string `json:"configFile"`
}

// UnlockRepositoryRequest unlocks an existing disconnected repository config with a password.
type UnlockRepositoryRequest struct {
	Password            string `json:"password"`
	SyncWaitTimeSeconds int    `json:"syncWaitTime,omitempty"`
}
