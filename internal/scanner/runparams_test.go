package scanner

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"

	"github.com/infracost/lsp/internal/api"
)

const (
	firstRepoRunParams  = `{"data": {"runParameters": {"organizationId": "org-1", "repositoryId": "repo-1"}}}`
	secondRepoRunParams = `{"data": {"runParameters": {"organizationId": "org-2", "repositoryId": "repo-2"}}}`
)

func TestResetRunParamsRefetchesWithinTheTTL(t *testing.T) {
	response := firstRepoRunParams
	s := newRunParamsScanner(t, func(w http.ResponseWriter) { _, _ = w.Write([]byte(response)) })
	require.Equal(t, "org-1", s.FetchRunParams(context.Background(), t.TempDir()))
	response = secondRepoRunParams

	s.ResetRunParams()
	s.FetchRunParams(context.Background(), t.TempDir())

	assert.Equal(t, OrgAndRepoIDs{OrganizationID: "org-2", RepositoryID: "repo-2"}, s.OrgAndRepoIDs())
}

func TestResetRunParamsLeavesIDsEmptyWhenTheRefetchFails(t *testing.T) {
	failing := false
	s := newRunParamsScanner(t, func(w http.ResponseWriter) {
		if failing {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = w.Write([]byte(firstRepoRunParams))
	})
	require.Equal(t, "org-1", s.FetchRunParams(context.Background(), t.TempDir()))
	failing = true

	s.ResetRunParams()
	s.FetchRunParams(context.Background(), t.TempDir())

	assert.Empty(t, s.OrgAndRepoIDs())
}

func TestResetRunParamsDiscardsAFetchAlreadyInFlight(t *testing.T) {
	var s *Scanner
	s = newRunParamsScanner(t, func(w http.ResponseWriter) {
		s.ResetRunParams()
		_, _ = w.Write([]byte(firstRepoRunParams))
	})

	s.FetchRunParams(context.Background(), t.TempDir())

	assert.Empty(t, s.OrgAndRepoIDs())
}

func newRunParamsScanner(t *testing.T, respond func(w http.ResponseWriter)) *Scanner {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		respond(w)
	}))
	t.Cleanup(server.Close)
	s := &Scanner{
		DashboardEndpoint: server.URL,
		HTTPClient:        server.Client(),
		TokenSource:       api.NewTokenSource(oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "token"})),
	}
	s.SetRunParamsTTL(time.Hour)
	return s
}
