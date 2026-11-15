package syncthing

import (
	"context"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"

	"github.com/arkeep-io/arkeep/shared/filesync"
)

// maxConflictPaths is how many conflict files are named in a status report.
const maxConflictPaths = 20

// conflictScan is the result of looking for conflict files in a folder, kept
// with the index sequence it was taken at.
type conflictScan struct {
	sequence int64
	count    int32
	paths    []string
}

// collector turns the state of Syncthing into the status the agent reports.
type collector struct {
	// conflicts caches the last conflict scan per folder ID.
	conflicts map[string]conflictScan
}

// collect returns the status of every desired folder. results are the
// outcomes of the reconciliation that just ran.
func (s *collector) collect(ctx context.Context, c *Client, want filesync.Config, results map[string]folderResult) ([]filesync.FolderStatus, error) {
	connected, err := c.Connected(ctx)
	if err != nil {
		return nil, err
	}

	statuses := make([]filesync.FolderStatus, 0, len(want.Folders))
	for _, f := range want.Folders {
		res := results[f.FolderID]
		st := filesync.FolderStatus{FolderID: f.FolderID, Generation: f.Generation, Bootstrapped: res.bootstrapped, HubConnected: true}
		if f.Role == filesync.RoleSpoke {
			st.HubConnected = len(f.Devices) > 0 && connected[f.Devices[0].DeviceID]
		}

		// Not configured: there is nothing to ask Syncthing about.
		if res.state != "" {
			st.State, st.Error = res.state, res.err
			statuses = append(statuses, st)
			continue
		}

		db, err := c.DBStatus(ctx, f.FolderID)
		if err != nil {
			return nil, err
		}
		st.State, st.Error = folderState(f.Paused, db)
		st.NeedItems, st.NeedBytes, st.GlobalBytes = db.NeedTotalItems, db.NeedBytes, db.GlobalBytes

		if f.Role == filesync.RoleSpoke {
			st.Conflicts, st.ConflictPaths = s.conflictsIn(f, st.State, db.Sequence)
		}
		statuses = append(statuses, st)
	}
	return statuses, nil
}

// folderState maps Syncthing's folder state to the states Arkeep reports.
func folderState(paused bool, db DBStatus) (state, errMsg string) {
	switch {
	case paused:
		return filesync.StatePaused, ""
	case db.State == "error" || db.Error != "":
		return filesync.StateError, db.Error
	case db.PullErrors > 0:
		return filesync.StateError, fmt.Sprintf("%d items could not be synced", db.PullErrors)
	case strings.HasPrefix(db.State, "scan"):
		return filesync.StateScanning, ""
	case db.State != "idle" || db.NeedTotalItems > 0:
		return filesync.StateSyncing, ""
	}
	return filesync.StateIdle, ""
}

// conflictsIn returns the number of conflict files in a spoke's folder and
// the first of them. Syncthing has no API for it, so the directory is walked:
// only when the folder is in sync and its index changed since the last walk.
func (s *collector) conflictsIn(f filesync.Folder, state string, sequence int64) (int32, []string) {
	last, scanned := s.conflicts[f.FolderID]
	if state != filesync.StateIdle || (scanned && last.sequence == sequence) {
		return last.count, last.paths
	}
	scan := conflictScan{sequence: sequence}
	// shortcut: walks the whole tree, ignored directories included; switch to
	// Syncthing's index (/rest/db/browse) if large folders make this slow.
	_ = filepath.WalkDir(f.Path, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // unreadable entries are skipped, not fatal
		}
		if d.IsDir() {
			if d.Name() == ".stversions" || d.Name() == ".stfolder" {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.Contains(d.Name(), ".sync-conflict-") {
			scan.count++
			if len(scan.paths) < maxConflictPaths {
				if rel, err := filepath.Rel(f.Path, path); err == nil {
					scan.paths = append(scan.paths, filepath.ToSlash(rel))
				}
			}
		}
		return nil
	})
	if s.conflicts == nil {
		s.conflicts = map[string]conflictScan{}
	}
	s.conflicts[f.FolderID] = scan
	return scan.count, scan.paths
}
