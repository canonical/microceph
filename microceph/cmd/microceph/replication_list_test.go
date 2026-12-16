package main

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestReplicationListDecodeErrors distinguishes an empty list from an invalid response.
func TestReplicationListDecodeErrors(t *testing.T) {
	for _, tc := range []struct {
		name  string
		print func(string) error
		empty string
	}{
		{"rbd", printReplicationList, "[]"},
		{"cephfs", printCephfsReplicationList, "{}"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, tc.print(tc.empty))

			var syntaxErr *json.SyntaxError
			require.ErrorAs(t, tc.print("{"), &syntaxErr)
			var typeErr *json.UnmarshalTypeError
			require.ErrorAs(t, tc.print("42"), &typeErr)
		})
	}
}
