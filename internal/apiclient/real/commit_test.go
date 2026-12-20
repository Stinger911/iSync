package real

import (
	"encoding/json"
	"testing"
)

func TestCommitStatusFailed(t *testing.T) {
	for _, tc := range []struct {
		raw    string
		failed bool
	}{
		{`{}`, false},
		{`{"status_code": 0}`, false},
		{`{"status_code": 200, "error_message": "OK"}`, false}, // what Drive sends on success
		{`{"error_message": "ok"}`, false},
		{`{"status_code": 0, "error_message": "created"}`, false},
		{`{"status_code": 400, "error_message": "parent not found in zone"}`, true},
		{`{"error_message": "ETAG_CONFLICT"}`, true},
	} {
		var s commitStatus
		if err := json.Unmarshal([]byte(tc.raw), &s); err != nil {
			t.Fatal(err)
		}
		if got := s.failed(); got != tc.failed {
			t.Errorf("%s: failed() = %v, want %v", tc.raw, got, tc.failed)
		}
	}
}
