package syncthing

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/arkeep-io/arkeep/shared/filesync"
)

// Syncthing folder types beyond the spoke modes of package filesync.
const typeReceiveEncrypted = "receiveencrypted"

// Syncthing's own files in a folder: they do not make a directory non-empty.
var syncthingFiles = []string{".stfolder", ".stignore"}

// folderConfig is the part of a Syncthing folder Arkeep manages. Every other
// setting keeps the value Syncthing gave it.
type folderConfig struct {
	ID         string         `json:"id"`
	Label      string         `json:"label"`
	Path       string         `json:"path"`
	Type       string         `json:"type"`
	Paused     bool           `json:"paused"`
	Devices    []folderDevice `json:"devices"`
	Versioning versioning     `json:"versioning"`
}

type folderDevice struct {
	DeviceID           string `json:"deviceID"`
	EncryptionPassword string `json:"encryptionPassword"`
}

type versioning struct {
	Type   string            `json:"type"`
	Params map[string]string `json:"params"`
}

// deviceConfig is the part of a Syncthing device Arkeep manages.
type deviceConfig struct {
	DeviceID  string   `json:"deviceID"`
	Name      string   `json:"name"`
	Addresses []string `json:"addresses"`
	// Untrusted makes Syncthing refuse to share a folder with the device
	// unless it is encrypted: set on hubs, which must never see plain text.
	Untrusted         bool `json:"untrusted"`
	Paused            bool `json:"paused"`
	AutoAcceptFolders bool `json:"autoAcceptFolders"`
	Introducer        bool `json:"introducer"`
}

// folderResult is the outcome of reconciling one folder.
type folderResult struct {
	// state and err are set when the folder could not be configured:
	// filesync.StateNeedsConfirmation or filesync.StateError.
	state string
	err   string
	// bootstrapped reports that the folder runs in its final mode.
	bootstrapped bool
}

// reconciler makes the configuration of the supervised Syncthing match the
// desired state sent by the server. It only ever changes the configuration:
// no code path here deletes, moves or overwrites a file of a synced
// directory. Leaving a group, changing a path or pausing stops Syncthing from
// using a directory and nothing more.
type reconciler struct {
	selfID string
	// stateDir is the agent's state directory, which is never synced.
	stateDir string
	// hubDir is where an agent acting as a hub stores the encrypted folders.
	hubDir string
	logger *zap.Logger

	// emptyGroupGrace overrides defaultEmptyGroupGrace (tests).
	emptyGroupGrace time.Duration
	// quietSince records, per folder ID, since when a bootstrapping spoke has
	// had nothing to download from a hub that sent it no index entry.
	quietSince map[string]time.Time
}

// defaultEmptyGroupGrace is how long a bootstrapping spoke must have had
// nothing to download before a hub that sent no index entry is taken to hold
// an empty group, rather than an index still on its way.
const defaultEmptyGroupGrace = 15 * time.Second

// apply reconciles Syncthing with want and returns the outcome per folder ID.
// An error means Syncthing could not be read or changed; the next run retries.
func (r *reconciler) apply(ctx context.Context, c *Client, want filesync.Config) (map[string]folderResult, error) {
	curDevices, err := r.currentDevices(ctx, c)
	if err != nil {
		return nil, err
	}
	curFolders, err := r.currentFolders(ctx, c)
	if err != nil {
		return nil, err
	}

	// Devices first: a folder can only be shared with a device Syncthing knows.
	wantDevices := wantedDevices(want)
	for id, device := range wantDevices {
		cur, known := curDevices[id]
		switch {
		case !known:
			if err := r.addDevice(ctx, c, device); err != nil {
				return nil, err
			}
		case !sameDevice(cur, device):
			if err := c.PatchDevice(ctx, id, device); err != nil {
				return nil, err
			}
		}
	}

	results := make(map[string]folderResult, len(want.Folders))
	wantFolders := make(map[string]bool, len(want.Folders))
	// claimed are the directories of the spoke folders accepted so far, with
	// their symbolic links resolved.
	var claimed []string
	for _, f := range want.Folders {
		wantFolders[f.FolderID] = true
		if f.Role == filesync.RoleSpoke {
			// Two folders on the same files, or one inside the other, would
			// carry each other's changes and deletions into both groups.
			real := realPath(f.Path)
			if slices.ContainsFunc(claimed, func(other string) bool { return overlap(real, other) }) {
				results[f.FolderID] = folderResult{
					state: filesync.StateError,
					err:   "the path overlaps the folder of another sync group on this agent",
				}
				continue
			}
			claimed = append(claimed, real)
		}
		var cur *folderConfig
		if existing, ok := curFolders[f.FolderID]; ok {
			cur = &existing
		}
		res, err := r.applyFolder(ctx, c, f, cur)
		if err != nil {
			return nil, err
		}
		results[f.FolderID] = res
	}

	// Whatever the server no longer lists leaves the configuration. The files
	// stay where they are.
	for id := range curFolders {
		if !wantFolders[id] {
			r.logger.Info("removing sync folder from the configuration; its files are kept", zap.String("folder_id", id))
			if err := c.DeleteFolder(ctx, id); err != nil {
				return nil, err
			}
		}
	}
	for id := range curDevices {
		if _, wanted := wantDevices[id]; !wanted {
			if err := c.DeleteDevice(ctx, id); err != nil {
				return nil, err
			}
		}
	}
	return results, nil
}

// applyFolder brings one folder to its desired configuration. cur is the
// folder as Syncthing has it, nil when it does not.
func (r *reconciler) applyFolder(ctx context.Context, c *Client, f filesync.Folder, cur *folderConfig) (folderResult, error) {
	if err := r.validate(f); err != nil {
		return folderResult{state: filesync.StateError, err: err.Error()}, nil
	}

	want := folderConfig{ID: f.FolderID, Label: f.Label, Paused: f.Paused}
	for _, d := range f.Devices {
		if d.DeviceID == "" {
			continue
		}
		// The hub never receives the password: Password is empty for it.
		want.Devices = append(want.Devices, folderDevice{DeviceID: d.DeviceID, EncryptionPassword: f.Password})
	}

	bootstrapped := true
	if f.Role == filesync.RoleHub {
		want.Path = filepath.Join(r.hubDir, f.FolderID)
		want.Type = typeReceiveEncrypted
	} else {
		want.Path = f.Path
		want.Versioning = trashCan(f.VersioningDays)

		placed := cur != nil && samePath(cur.Path, f.Path)
		if !placed {
			// A directory Syncthing does not sync yet: a new member, or a
			// member whose path changed. Files already there are only merged
			// into the group once an admin confirmed it.
			empty, err := dirEmpty(f.Path)
			if err != nil {
				return folderResult{state: filesync.StateError, err: err.Error()}, nil
			}
			if cur != nil {
				// Forget the previous location and its index before the new
				// one is added: Syncthing would otherwise read the files
				// missing from the new directory as deletions and send them
				// to the group.
				if err := c.DeleteFolder(ctx, f.FolderID); err != nil {
					return folderResult{}, err
				}
				cur = nil
			}
			if !empty && !f.AllowExisting {
				return folderResult{
					state: filesync.StateNeedsConfirmation,
					err:   "the folder already contains files: confirm that they can be merged into the sync group",
				}, nil
			}
			bootstrapped = f.AllowExisting
		} else if !f.Bootstrapped && !f.AllowExisting {
			// Already switched to its final mode on an earlier run, or about to.
			bootstrapped = (cur.Type == f.Mode && f.Mode != filesync.ModeReceiveOnly) || r.initialSyncDone(ctx, c, f)
		}

		// A new member only receives until it holds everything the group
		// has, so that a stale or half-synced copy can never be sent out.
		want.Type = filesync.ModeReceiveOnly
		if bootstrapped {
			want.Type = f.Mode
		}
	}

	if err := os.MkdirAll(want.Path, 0o750); err != nil {
		return folderResult{state: filesync.StateError, err: fmt.Sprintf("cannot create %s: %v", want.Path, err)}, nil
	}

	if cur == nil {
		if err := r.addFolder(ctx, c, want, f); err != nil {
			return folderResult{}, err
		}
		return folderResult{bootstrapped: bootstrapped}, nil
	}

	// Ignore patterns before anything else: a folder that is being resumed
	// must not scan or upload under the patterns it had before.
	if f.Role == filesync.RoleSpoke {
		if err := r.applyIgnores(ctx, c, f); err != nil {
			return folderResult{}, err
		}
	}
	if !sameFolder(*cur, want, r.selfID) {
		if err := c.PatchFolder(ctx, want.ID, want); err != nil {
			return folderResult{}, err
		}
	}
	return folderResult{bootstrapped: bootstrapped}, nil
}

// validate checks a folder sent by the server before anything is done with
// it. The server validates the same rules when a group is saved; the agent
// checks again because the directory is on its own machine.
func (r *reconciler) validate(f filesync.Folder) error {
	if err := filesync.ValidateFolderID(f.FolderID); err != nil {
		return err
	}
	if f.Role == filesync.RoleHub {
		return nil
	}
	if f.Role != filesync.RoleSpoke {
		return fmt.Errorf("unknown role %q", f.Role)
	}
	if err := filesync.ValidatePath(f.Path); err != nil {
		return err
	}
	if err := filesync.ValidateMode(f.Mode); err != nil {
		return err
	}
	// The state directory holds the agent's keys and Syncthing's own database.
	if overlap(realPath(f.Path), realPath(r.stateDir)) {
		return errors.New("the path overlaps the agent's state directory")
	}
	return nil
}

// overlap reports whether two directories are the same or one contains the
// other. Compare paths returned by realPath.
func overlap(a, b string) bool {
	return within(a, b) || within(b, a)
}

// within reports whether path is dir or lies inside it.
func within(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// realPath resolves the symbolic links (and Windows junctions) of path, so
// that a link cannot pass a directory off as another one. The part of the
// path that does not exist yet is kept as written.
func realPath(path string) string {
	path = filepath.Clean(path)
	rest := ""
	for dir := path; ; {
		if resolved, err := filepath.EvalSymlinks(dir); err == nil {
			return filepath.Join(resolved, rest)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return path
		}
		dir, rest = parent, filepath.Join(filepath.Base(dir), rest)
	}
}

// addFolder adds a folder on top of Syncthing's folder template. A spoke is
// added paused and resumed once its ignore patterns are in place, so nothing
// is scanned or downloaded before they apply.
func (r *reconciler) addFolder(ctx context.Context, c *Client, want folderConfig, f filesync.Folder) error {
	folder, err := c.DefaultFolder(ctx)
	if err != nil {
		return err
	}
	paused := want.Paused
	if f.Role == filesync.RoleSpoke {
		want.Paused = true
	}
	if err := overlay(folder, want); err != nil {
		return err
	}
	r.logger.Info("adding sync folder",
		zap.String("folder_id", want.ID), zap.String("path", want.Path), zap.String("type", want.Type))
	if err := c.PutFolder(ctx, want.ID, folder); err != nil {
		return err
	}
	if f.Role != filesync.RoleSpoke {
		return nil
	}
	if err := c.SetIgnores(ctx, want.ID, f.IgnorePatterns); err != nil {
		return err
	}
	if paused {
		return nil
	}
	return c.PatchFolder(ctx, want.ID, object{"paused": false})
}

// applyIgnores replaces the ignore patterns of a folder when they differ.
func (r *reconciler) applyIgnores(ctx context.Context, c *Client, f filesync.Folder) error {
	cur, err := c.Ignores(ctx, f.FolderID)
	if err != nil {
		return err
	}
	if slices.Equal(cur, f.IgnorePatterns) {
		return nil
	}
	return c.SetIgnores(ctx, f.FolderID, f.IgnorePatterns)
}

// addDevice adds a device on top of Syncthing's device template.
func (r *reconciler) addDevice(ctx context.Context, c *Client, want deviceConfig) error {
	device, err := c.DefaultDevice(ctx)
	if err != nil {
		return err
	}
	if err := overlay(device, want); err != nil {
		return err
	}
	return c.PutDevice(ctx, want.DeviceID, device)
}

// initialSyncDone reports whether a spoke that is still receive-only holds
// everything the group has: the hub is connected and shares the folder, its
// index has arrived, and nothing is left to download.
//
// Syncthing does not say when a peer's index has arrived. Having received at
// least one entry of it is proof enough; a hub with nothing to announce (a new
// group) never sends one, so in that case the spoke must have had nothing to
// download for a while.
func (r *reconciler) initialSyncDone(ctx context.Context, c *Client, f filesync.Folder) bool {
	if len(f.Devices) == 0 {
		return false
	}
	valid, indexed, err := c.Remote(ctx, f.FolderID, f.Devices[0].DeviceID)
	if err == nil && valid {
		var st DBStatus
		st, err = c.DBStatus(ctx, f.FolderID)
		valid = st.State == "idle" && st.NeedTotalItems == 0
	}
	if err != nil || !valid {
		delete(r.quietSince, f.FolderID)
		return false
	}
	if indexed {
		return true
	}
	since, waiting := r.quietSince[f.FolderID]
	if !waiting {
		if r.quietSince == nil {
			r.quietSince = map[string]time.Time{}
		}
		r.quietSince[f.FolderID] = time.Now()
		return false
	}
	grace := r.emptyGroupGrace
	if grace == 0 {
		grace = defaultEmptyGroupGrace
	}
	return time.Since(since) >= grace
}

func (r *reconciler) currentFolders(ctx context.Context, c *Client) (map[string]folderConfig, error) {
	raw, err := c.Folders(ctx)
	if err != nil {
		return nil, err
	}
	var folders []folderConfig
	if err := convert(raw, &folders); err != nil {
		return nil, err
	}
	out := make(map[string]folderConfig, len(folders))
	for _, f := range folders {
		out[f.ID] = f
	}
	return out, nil
}

// currentDevices returns the configured devices other than the local one,
// which Syncthing lists among them.
func (r *reconciler) currentDevices(ctx context.Context, c *Client) (map[string]deviceConfig, error) {
	raw, err := c.Devices(ctx)
	if err != nil {
		return nil, err
	}
	var devices []deviceConfig
	if err := convert(raw, &devices); err != nil {
		return nil, err
	}
	out := make(map[string]deviceConfig, len(devices))
	for _, d := range devices {
		if d.DeviceID != r.selfID {
			out[d.DeviceID] = d
		}
	}
	return out, nil
}

// wantedDevices collects the peers of every folder. A hub is dialed at its
// addresses and marked untrusted; a spoke is never dialed: it connects.
func wantedDevices(want filesync.Config) map[string]deviceConfig {
	devices := map[string]deviceConfig{}
	for _, f := range want.Folders {
		for _, d := range f.Devices {
			if d.DeviceID == "" {
				continue
			}
			device, seen := devices[d.DeviceID]
			if !seen {
				device = deviceConfig{DeviceID: d.DeviceID, Name: d.Name, Addresses: []string{"dynamic"}}
			}
			if f.Role == filesync.RoleSpoke {
				device.Untrusted = true
				if len(d.Addresses) > 0 {
					device.Addresses = d.Addresses
				}
			}
			devices[d.DeviceID] = device
		}
	}
	return devices
}

// trashCan returns Syncthing's trash can versioning keeping files for days,
// or no versioning when days is zero.
func trashCan(days int) versioning {
	if days <= 0 {
		return versioning{Params: map[string]string{}}
	}
	return versioning{Type: "trashcan", Params: map[string]string{"cleanoutDays": strconv.Itoa(days)}}
}

func sameDevice(a, b deviceConfig) bool {
	return a.Name == b.Name && slices.Equal(a.Addresses, b.Addresses) && a.Untrusted == b.Untrusted &&
		a.Paused == b.Paused && a.AutoAcceptFolders == b.AutoAcceptFolders && a.Introducer == b.Introducer
}

// sameFolder compares the managed part of two folders. Syncthing adds the
// local device to every folder: it is left out.
func sameFolder(cur, want folderConfig, selfID string) bool {
	if cur.Label != want.Label || !samePath(cur.Path, want.Path) || cur.Type != want.Type || cur.Paused != want.Paused {
		return false
	}
	if cur.Versioning.Type != want.Versioning.Type ||
		cur.Versioning.Params["cleanoutDays"] != want.Versioning.Params["cleanoutDays"] {
		return false
	}
	peers := func(devices []folderDevice) []folderDevice {
		out := slices.DeleteFunc(slices.Clone(devices), func(d folderDevice) bool { return d.DeviceID == selfID })
		slices.SortFunc(out, func(a, b folderDevice) int { return strings.Compare(a.DeviceID, b.DeviceID) })
		return out
	}
	return slices.Equal(peers(cur.Devices), peers(want.Devices))
}

func samePath(a, b string) bool {
	a, b = filepath.Clean(a), filepath.Clean(b)
	if runtime.GOOS == "windows" {
		return strings.EqualFold(a, b)
	}
	return a == b
}

// dirEmpty reports whether path holds no file of the user. A directory that
// does not exist yet is empty.
func dirEmpty(path string) (bool, error) {
	entries, err := os.ReadDir(path)
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, fmt.Errorf("cannot read %s: %v", path, err)
	}
	for _, e := range entries {
		if !slices.Contains(syncthingFiles, e.Name()) {
			return false, nil
		}
	}
	return true, nil
}

// convert decodes generic JSON into the typed, managed part of it.
func convert(from, to any) error {
	data, err := json.Marshal(from)
	if err != nil {
		return fmt.Errorf("syncthing: %w", err)
	}
	if err := json.Unmarshal(data, to); err != nil {
		return fmt.Errorf("syncthing: %w", err)
	}
	return nil
}

// overlay sets the managed fields of a configuration object, keeping every
// other field of the template.
func overlay(target object, managed any) error {
	var fields object
	if err := convert(managed, &fields); err != nil {
		return err
	}
	for k, v := range fields {
		target[k] = v
	}
	return nil
}
