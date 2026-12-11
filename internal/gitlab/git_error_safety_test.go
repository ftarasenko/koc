package gitlab

import (
	"errors"
	"strings"
	"testing"
)

func TestGitErrorDoesNotPrintRemoteStderr(t *testing.T) {
	cause := errors.New("exit status 1")
	err := &GitError{Args: []string{"push"}, Err: cause, Stderr: "remote: https://user:password@example.com/repo?signature=secret"}
	if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "password") {
		t.Fatal("remote-controlled stderr exposed")
	}
	if !errors.Is(err, cause) {
		t.Fatal("git error cause lost")
	}
}
