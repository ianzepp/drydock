//go:build !linux && !darwin

package gitstore

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestInitUnsupportedPublicationCleansUp(t *testing.T) {
	g := New(t.TempDir())
	err := g.Init(context.Background(), "owner", "repo", "main")
	if !errors.Is(err, errors.ErrUnsupported) {
		t.Fatalf("expected unsupported publication, got %v", err)
	}
	if _, err := os.Lstat(g.Path("owner", "repo")); !os.IsNotExist(err) {
		t.Fatalf("destination exists: %v", err)
	}
	entries, err := os.ReadDir(filepath.Dir(g.Path("owner", "repo")))
	if err != nil || len(entries) != 0 {
		t.Fatalf("temporary initialization not cleaned up: %v %v", entries, err)
	}
}
