package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gorilla/mux"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/canonical/microceph/microceph/api/types"
)

// TestRemoteImportNameMismatch verifies the HTTP error returned to a client
// when the remote named in the URL differs from the import payload.
func TestRemoteImportNameMismatch(t *testing.T) {
	// Keep any unexpected config writes inside the test directory.
	t.Setenv("SNAP_DATA", filepath.Join(t.TempDir(), "current"))
	router := mux.NewRouter()
	router.HandleFunc("/1.0/"+remoteNameCmd.Path, func(w http.ResponseWriter, r *http.Request) {
		resp := remoteNameCmd.Put.Handler(nil, r)
		require.NoError(t, resp.Render(w, r))
	}).Methods(http.MethodPut)

	body := `{"name":"siteb","local_name":"sitea","config":{"keyring.client.sitea":"private-value"}}`
	req := httptest.NewRequest(http.MethodPut, "/1.0/client/remotes/sitec", strings.NewReader(body))
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	require.Equal(t, http.StatusBadRequest, rec.Code)
	var response struct {
		Error string `json:"error"`
	}
	err := json.Unmarshal(rec.Body.Bytes(), &response)
	require.NoError(t, err)
	assert.Contains(t, response.Error, "does not match")
	assert.Contains(t, response.Error, "sitec")
	assert.Contains(t, response.Error, "siteb")
	assert.NotContains(t, rec.Body.String(), "private-value")
}

func TestValidateRemoteNameRejectsTraversalAndReservedNames(t *testing.T) {
	tests := []struct {
		name string
	}{
		{name: "../state"},
		{name: ".."},
		{name: "remote/name"},
		{name: "remote-name"},
		{name: ""},
		{name: "ceph"},
		{name: "ganesha"},
		{name: "radosgw"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := validateRemoteName(tt.name)
			assert.Error(t, err)
		})
	}
}

func TestValidateRemoteNameAcceptsClusterNames(t *testing.T) {
	validNames := []string{
		"remote1",
		"a",
		"abc123",
		"123",
		"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", // 64 chars - should fail via regex
	}
	valid := validNames[:4]
	tooLong := validNames[4]

	for _, name := range valid {
		err := validateRemoteName(name)
		assert.NoError(t, err, "expected %q to be valid", name)
	}

	err := validateRemoteName(tooLong)
	assert.Error(t, err, "expected 64-char name to be rejected")
}

func TestValidateRemoteImportRequest(t *testing.T) {
	req := types.RemoteImportRequest{
		Name:      "remote1",
		LocalName: "local1",
	}

	err := validateRemoteImportRequest("remote1", req)
	assert.NoError(t, err)

	err = validateRemoteImportRequest("other", req)
	assert.Error(t, err)

	req.LocalName = "../local"
	err = validateRemoteImportRequest("remote1", req)
	assert.Error(t, err)
}
