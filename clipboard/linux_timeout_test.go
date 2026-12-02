//go:build linux

package clipboard

import (
	"strings"
	"testing"
	"time"
)

// A wedged clipboard owner used to block the watcher forever; every helper call
// must be killed once its timeout expires.
func TestRunClipboardCommandTimesOut(t *testing.T) {
	start := time.Now()
	_, err := runClipboardCommand(150*time.Millisecond, "sleep", "30")
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("expected timeout error, got %v", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("timeout was not enforced, took %s", elapsed)
	}
}

// The selection owner must be started in the background and outlive the call:
// it has to keep serving the clipboard for as long as the content is pasted.
func TestStartClipboardOwnerDoesNotBlock(t *testing.T) {
	start := time.Now()
	if err := startClipboardOwner("sleep", []string{"30"}, []byte("x")); err != nil {
		t.Fatalf("start owner: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("starting the owner blocked for %s", elapsed)
	}
}
