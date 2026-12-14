package app

import (
	"context"
	"net/http"
	"testing"

	"github.com/Mag1cFall/AIStudio2API/internal/aistudio"
)

func TestRetryableGenerateAccountErrorSkipsServiceUnavailable(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{name: "503 high demand does not switch account", err: &aistudio.RPCError{Method: "GenerateContent", StatusCode: http.StatusServiceUnavailable, Code: 14, Message: "This model is currently experiencing high demand."}, want: false},
		{name: "429 quota switches account", err: &aistudio.RPCError{Method: "GenerateContent", StatusCode: http.StatusTooManyRequests, Code: 8}, want: true},
		{name: "500 internal error switches account", err: &aistudio.RPCError{Method: "GenerateContent", StatusCode: http.StatusInternalServerError, Code: 13}, want: true},
		{name: "401 unauthorized switches account", err: &aistudio.RPCError{Method: "GenerateContent", StatusCode: http.StatusUnauthorized, Code: 16}, want: true},
	}
	for _, tc := range cases {
		if got := retryableGenerateAccountError(ctx, tc.err); got != tc.want {
			t.Fatalf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}
