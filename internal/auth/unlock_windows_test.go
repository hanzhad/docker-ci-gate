//go:build windows

package auth

import (
	"reflect"
	"testing"
	"time"
)

func TestBuildWSLUnlockArgsNeverContainsToken(t *testing.T) {
	got := buildWSLUnlockArgs("", "octo-user", true, 300*time.Second, "")
	want := []string{"--exec", "ci-runners", "unlock", "--stdin", "--owner", "octo-user", "--wait", "--timeout", "5m0s"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("buildWSLUnlockArgs = %v, want %v", got, want)
	}

	gotURL := buildWSLUnlockArgs("", "", false, 0, "http://127.0.0.1:18080")
	wantURL := []string{"--exec", "ci-runners", "unlock", "--stdin", "--github-url", "http://127.0.0.1:18080"}
	if !reflect.DeepEqual(gotURL, wantURL) {
		t.Fatalf("buildWSLUnlockArgs(url) = %v, want %v", gotURL, wantURL)
	}
}
