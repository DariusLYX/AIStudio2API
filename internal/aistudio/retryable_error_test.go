package aistudio

import (
	"net/http"
	"testing"
)

func TestRetryableAccountErrorSkipsServiceUnavailable(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{name: "503 high demand does not switch account", err: &RPCError{Method: "GenerateContent", StatusCode: http.StatusServiceUnavailable, Code: 14, Message: "This model is currently experiencing high demand."}, want: false},
		{name: "429 quota switches account", err: &RPCError{Method: "GenerateContent", StatusCode: http.StatusTooManyRequests, Code: 8}, want: true},
		{name: "500 internal error switches account", err: &RPCError{Method: "GenerateContent", StatusCode: http.StatusInternalServerError, Code: 13}, want: true},
		{name: "403 forbidden switches account", err: &RPCError{Method: "GenerateContent", StatusCode: http.StatusForbidden, Code: 7}, want: true},
	}
	for _, tc := range cases {
		if got := retryableAccountError(tc.err); got != tc.want {
			t.Fatalf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}
