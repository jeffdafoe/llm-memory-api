package server

import (
	"net/http"
	"time"

	"github.com/jeffdafoe/llm-memory-api/go/server/internal/httpapi"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/jsutil"
	"github.com/jeffdafoe/llm-memory-api/go/server/internal/permissions"
)

// Build says which build runs and since when. main fills it in: the version
// is stamped into package main at build time, where no other package can
// read it.
type Build struct {
	// Version is main.version: a commit, a release version or "dev".
	Version string
	// StartedAt is when the process started. It changes on every restart,
	// also when the same version is deployed again.
	StartedAt time.Time
}

// versionResponse is the body of POST /v1/system/version. The names in
// backquotes are the JSON keys.
type versionResponse struct {
	Version   string `json:"version"`
	StartedAt string `json:"started_at"`
}

// registerVersion adds POST /v1/system/version, for superadmins (the grant
// '*:*') only. The repo is public, so the version tells its reader which
// security fixes this server does not have yet. A login alone is no
// protection: with open registration anybody can make an account.
func registerVersion(v1 *httpapi.RawMux, router *httpapi.Router, admin *permissions.Admin, build Build) {
	version := router.Route("system", "version", func(w http.ResponseWriter, r *http.Request) error {
		return httpapi.WriteJSON(w, http.StatusOK, versionResponse{
			Version:   build.Version,
			StartedAt: jsutil.DateISO(build.StartedAt), // always UTC
		})
	})
	// RequirePerm checks the account that the session middleware in front of
	// /v1 found, and calls version only when it holds the grant.
	v1.Handle(http.MethodPost, "/system/version", admin.RequirePerm("*", "*", version))
}
