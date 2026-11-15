package restic_test

import (
	"os"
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
