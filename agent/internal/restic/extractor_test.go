package restic_test

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/arkeep-io/arkeep/agent/internal/restic"
)

// TestExtractorPaths verifies that each embedded binary is extracted to a
// non-empty executable file in the state directory.
func TestExtractorPaths(t *testing.T) {
	e := restic.NewExtractor(t.TempDir())
	tests := []struct {
		name string
		path func() (string, error)
	}{
		{"restic", e.ResticPath},
		{"rclone", e.RclonePath},
		{"syncthing", e.SyncthingPath},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path, err := tt.path()
			if err != nil {
				t.Fatalf("extract %s: %v", tt.name, err)
			}
			info, err := os.Stat(path)
			if err != nil {
				t.Fatalf("stat %s: %v", path, err)
			}
			if info.Size() == 0 {
				t.Errorf("%s is empty", path)
			}
			if runtime.GOOS != "windows" && info.Mode().Perm()&0o111 == 0 {
				t.Errorf("%s is not executable: mode %v", path, info.Mode())
			}
		})
	}
}

// TestSyncthingBinaryLeavesHomeFree guards against the binary being written
// where Syncthing keeps its home directory (<state>/syncthing): on Linux the
// binary has no .exe suffix, and the two paths used to be the same, so a sync
// agent could not start.
func TestSyncthingBinaryLeavesHomeFree(t *testing.T) {
	stateDir := t.TempDir()
	home := filepath.Join(stateDir, "syncthing")
	// A hub mounts its encrypted folders under the home before the agent starts.
	if err := os.MkdirAll(filepath.Join(home, "hub"), 0o750); err != nil {
		t.Fatal(err)
	}
	path, err := restic.NewExtractor(stateDir).SyncthingPath()
	if err != nil {
		t.Fatalf("extract syncthing with an existing home: %v", err)
	}
	if path == home {
		t.Fatalf("binary written at the home directory path %s", home)
	}
	if info, err := os.Stat(home); err != nil || !info.IsDir() {
		t.Fatalf("home %s is no longer a directory: %v", home, err)
	}
}
