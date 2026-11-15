package syncthing

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/arkeep-io/arkeep/shared/filesync"
)

const (
	selfID  = "SELF000-SELF000-SELF000-SELF000-SELF000-SELF000-SELF000-SELF000"
	hubID   = "HUB0000-HUB0000-HUB0000-HUB0000-HUB0000-HUB0000-HUB0000-HUB0000"
	spokeID = "SPOKE00-SPOKE00-SPOKE00-SPOKE00-SPOKE00-SPOKE00-SPOKE00-SPOKE00"
	hubAddr = "tcp://hub.example.com:22000"
	folder  = "arkeep-test"
)

// fakeSyncthing is an in-memory stand-in for the parts of Syncthing's REST
// API the reconciler uses. It records every call that changes something.
type fakeSyncthing struct {
	mu      sync.Mutex
	devices map[string]object
	folders map[string]object
	ignores map[string][]string
	// status, remoteValid and remoteIndexed answer /rest/db/status and
	// /rest/db/completion.
	status        DBStatus
	remoteValid   bool
	remoteIndexed bool
	calls         []string
}

func newFakeSyncthing(t *testing.T) (*fakeSyncthing, *Client) {
	t.Helper()
	f := &fakeSyncthing{
		devices: map[string]object{selfID: {"deviceID": selfID, "name": "self"}},
		folders: map[string]object{},
		ignores: map[string][]string{},
		status:  DBStatus{State: "idle"},
	}
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	return f, NewClient(strings.TrimPrefix(srv.URL, "http://"), "test-key")
}

func (f *fakeSyncthing) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if r.Header.Get("X-API-Key") != "test-key" {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	var body object
	if r.Body != nil {
		_ = json.NewDecoder(r.Body).Decode(&body)
	}
	if r.Method != http.MethodGet {
		call := r.Method + " " + r.URL.Path
		if q := r.URL.Query().Get("folder"); q != "" {
			call += "?folder=" + q
		}
		f.calls = append(f.calls, call)
	}
	reply := func(v any) { _ = json.NewEncoder(w).Encode(v) }
	list := func(m map[string]object) []object {
		out := []object{}
		for _, v := range m {
			out = append(out, v)
		}
		return out
	}
	// item serves /rest/config/<kind>/<id> the way Syncthing does: PUT
	// replaces, PATCH merges, DELETE removes.
	item := func(m map[string]object, id string) {
		switch r.Method {
		case http.MethodPut:
			m[id] = body
		case http.MethodPatch:
			for k, v := range body {
				m[id][k] = v
			}
		case http.MethodDelete:
			delete(m, id)
		}
	}

	path := r.URL.Path
	switch {
	case path == "/rest/config/devices":
		reply(list(f.devices))
	case path == "/rest/config/defaults/device":
		reply(object{"compression": "metadata"})
	case strings.HasPrefix(path, "/rest/config/devices/"):
		item(f.devices, strings.TrimPrefix(path, "/rest/config/devices/"))
	case path == "/rest/config/folders":
		reply(list(f.folders))
	case path == "/rest/config/defaults/folder":
		reply(object{"rescanIntervalS": 3600, "fsWatcherEnabled": true})
	case strings.HasPrefix(path, "/rest/config/folders/"):
		item(f.folders, strings.TrimPrefix(path, "/rest/config/folders/"))
	case path == "/rest/db/ignores" && r.Method == http.MethodGet:
		reply(object{"ignore": f.ignores[r.URL.Query().Get("folder")]})
	case path == "/rest/db/ignores":
		var patterns []string
		_ = convert(body["ignore"], &patterns)
		f.ignores[r.URL.Query().Get("folder")] = patterns
	case path == "/rest/db/status":
		reply(f.status)
	case path == "/rest/db/completion":
		state, sequence := "unknown", 0
		if f.remoteValid {
			state = "valid"
		}
		if f.remoteIndexed {
			sequence = 42
		}
		reply(object{"remoteState": state, "sequence": sequence})
	default:
		http.NotFound(w, r)
	}
}

// folderType returns the type Syncthing holds for the test folder.
func (f *fakeSyncthing) folderType() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	t, _ := f.folders[folder]["type"].(string)
	return t
}

// existing puts a folder and its hub device in the fake, as an earlier
// reconciliation would have left them.
func (f *fakeSyncthing) existing(t *testing.T, cfg folderConfig, ignores []string) {
	t.Helper()
	var obj object
	if err := convert(cfg, &obj); err != nil {
		t.Fatal(err)
	}
	f.folders[cfg.ID] = obj
	f.ignores[cfg.ID] = ignores
	var dev object
	if err := convert(deviceConfig{DeviceID: hubID, Name: "hub", Addresses: []string{hubAddr}, Untrusted: true}, &dev); err != nil {
		t.Fatal(err)
	}
	f.devices[hubID] = dev
}

func spoke(path string, change func(*filesync.Folder)) filesync.Folder {
	f := filesync.Folder{
		FolderID: folder,
		Label:    "Test",
		Role:     filesync.RoleSpoke,
		Path:     path,
		Mode:     filesync.ModeSendReceive,
		Password: "secret",
		Devices:  []filesync.Device{{DeviceID: hubID, Name: "hub", Addresses: []string{hubAddr}}},
	}
	if change != nil {
		change(&f)
	}
	return f
}

// placed is the Syncthing folder of a spoke already syncing path.
func placed(path, folderType string) folderConfig {
	return folderConfig{
		ID:         folder,
		Label:      "Test",
		Path:       path,
		Type:       folderType,
		Devices:    []folderDevice{{DeviceID: selfID}, {DeviceID: hubID, EncryptionPassword: "secret"}},
		Versioning: trashCan(0),
	}
}

func TestReconcile(t *testing.T) {
	type fixture struct {
		fake     *fakeSyncthing
		stateDir string
		// dir is the spoke's directory; it does not exist yet.
		dir string
		// seeded lists the directories keep put a user file in.
		seeded *[]string
	}
	keep := func(t *testing.T, fx fixture, dir string) {
		t.Helper()
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "keep.txt"), []byte("user data"), 0o644); err != nil {
			t.Fatal(err)
		}
		*fx.seeded = append(*fx.seeded, dir)
	}

	cases := []struct {
		name string
		// setup prepares Syncthing and the disk, and returns the desired state.
		setup func(t *testing.T, fx fixture) filesync.Config
		// wantCalls are the calls that change Syncthing, in order. Device
		// calls are listed without order guarantees between devices.
		wantCalls []string
		wantType  string
		check     func(t *testing.T, fx fixture, res folderResult)
	}{
		{
			name: "hub adds an encrypted folder shared with its spokes",
			setup: func(t *testing.T, fx fixture) filesync.Config {
				return filesync.Config{Folders: []filesync.Folder{{
					FolderID: folder, Label: "Test", Role: filesync.RoleHub, Bootstrapped: true,
					Devices: []filesync.Device{{DeviceID: spokeID, Name: "laptop"}},
				}}}
			},
			wantCalls: []string{"PUT /rest/config/devices/" + spokeID, "PUT /rest/config/folders/" + folder},
			wantType:  typeReceiveEncrypted,
			check: func(t *testing.T, fx fixture, res folderResult) {
				f := fx.fake.folders[folder]
				if want := filepath.Join(fx.stateDir, "syncthing", "hub", folder); f["path"] != want {
					t.Errorf("hub folder path = %v, want %v", f["path"], want)
				}
				if strings.Contains(mustJSON(t, f), "secret") {
					t.Error("the hub folder carries a password")
				}
				if dev := fx.fake.devices[spokeID]; dev["untrusted"] != false || mustJSON(t, dev["addresses"]) != `["dynamic"]` {
					t.Errorf("spoke device on the hub = %v, want trusted and never dialed", dev)
				}
				if !res.bootstrapped {
					t.Error("a hub folder is always bootstrapped")
				}
			},
		},
		{
			name: "new member with an empty directory joins receive-only",
			setup: func(t *testing.T, fx fixture) filesync.Config {
				return filesync.Config{Folders: []filesync.Folder{spoke(fx.dir, func(f *filesync.Folder) {
					f.IgnorePatterns = []string{"node_modules"}
				})}}
			},
			wantCalls: []string{
				"PUT /rest/config/devices/" + hubID,
				"PUT /rest/config/folders/" + folder,
				"POST /rest/db/ignores?folder=" + folder,
				"PATCH /rest/config/folders/" + folder,
			},
			wantType: filesync.ModeReceiveOnly,
			check: func(t *testing.T, fx fixture, res folderResult) {
				if res.bootstrapped {
					t.Error("reported bootstrapped before the initial sync")
				}
				dev := fx.fake.devices[hubID]
				if dev["untrusted"] != true || mustJSON(t, dev["addresses"]) != `["`+hubAddr+`"]` {
					t.Errorf("hub device on the spoke = %v, want untrusted and dialed at its address", dev)
				}
				f := fx.fake.folders[folder]
				if f["paused"] != false || f["rescanIntervalS"] == nil {
					t.Errorf("folder = %v, want resumed and built on Syncthing's template", f)
				}
				if !strings.Contains(mustJSON(t, f["devices"]), `"encryptionPassword":"secret"`) {
					t.Errorf("folder is not encrypted towards the hub: %v", f["devices"])
				}
				if got := fx.fake.ignores[folder]; !slices.Equal(got, []string{"node_modules"}) {
					t.Errorf("ignores = %v", got)
				}
			},
		},
		{
			name: "a directory that already holds files is not touched without confirmation",
			setup: func(t *testing.T, fx fixture) filesync.Config {
				keep(t, fx, fx.dir)
				return filesync.Config{Folders: []filesync.Folder{spoke(fx.dir, nil)}}
			},
			// The hub device is known, the folder is not created.
			wantCalls: []string{"PUT /rest/config/devices/" + hubID},
			check: func(t *testing.T, fx fixture, res folderResult) {
				if res.state != filesync.StateNeedsConfirmation {
					t.Errorf("state = %q, want %q", res.state, filesync.StateNeedsConfirmation)
				}
			},
		},
		{
			name: "confirmed existing files join in the final mode",
			setup: func(t *testing.T, fx fixture) filesync.Config {
				keep(t, fx, fx.dir)
				return filesync.Config{Folders: []filesync.Folder{spoke(fx.dir, func(f *filesync.Folder) { f.AllowExisting = true })}}
			},
			wantCalls: []string{
				"PUT /rest/config/devices/" + hubID,
				"PUT /rest/config/folders/" + folder,
				"POST /rest/db/ignores?folder=" + folder,
				"PATCH /rest/config/folders/" + folder,
			},
			wantType: filesync.ModeSendReceive,
			check: func(t *testing.T, fx fixture, res folderResult) {
				if !res.bootstrapped {
					t.Error("a confirmed merge is not a bootstrap")
				}
			},
		},
		{
			name: "receive-only member switches to its mode once the initial sync is done",
			setup: func(t *testing.T, fx fixture) filesync.Config {
				fx.fake.existing(t, placed(fx.dir, filesync.ModeReceiveOnly), nil)
				fx.fake.remoteValid, fx.fake.remoteIndexed = true, true
				return filesync.Config{Folders: []filesync.Folder{spoke(fx.dir, nil)}}
			},
			wantCalls: []string{"PATCH /rest/config/folders/" + folder},
			wantType:  filesync.ModeSendReceive,
			check: func(t *testing.T, fx fixture, res folderResult) {
				if !res.bootstrapped {
					t.Error("not reported bootstrapped after the switch")
				}
			},
		},
		{
			name: "receive-only member stays receive-only while it still needs files",
			setup: func(t *testing.T, fx fixture) filesync.Config {
				fx.fake.existing(t, placed(fx.dir, filesync.ModeReceiveOnly), nil)
				fx.fake.remoteValid, fx.fake.remoteIndexed = true, true
				fx.fake.status = DBStatus{State: "syncing", NeedTotalItems: 3}
				return filesync.Config{Folders: []filesync.Folder{spoke(fx.dir, nil)}}
			},
			wantType: filesync.ModeReceiveOnly,
			check: func(t *testing.T, fx fixture, res folderResult) {
				if res.bootstrapped {
					t.Error("reported bootstrapped while files are missing")
				}
			},
		},
		{
			// Idle with nothing to download, but the hub's index may simply
			// not have arrived yet.
			name: "receive-only member stays receive-only until the hub's index has arrived",
			setup: func(t *testing.T, fx fixture) filesync.Config {
				fx.fake.existing(t, placed(fx.dir, filesync.ModeReceiveOnly), nil)
				fx.fake.remoteValid = true
				return filesync.Config{Folders: []filesync.Folder{spoke(fx.dir, nil)}}
			},
			wantType: filesync.ModeReceiveOnly,
			check: func(t *testing.T, fx fixture, res folderResult) {
				if res.bootstrapped {
					t.Error("reported bootstrapped before the hub's index arrived")
				}
			},
		},
		{
			name: "receive-only member stays receive-only while the hub is unreachable",
			setup: func(t *testing.T, fx fixture) filesync.Config {
				fx.fake.existing(t, placed(fx.dir, filesync.ModeReceiveOnly), nil)
				return filesync.Config{Folders: []filesync.Folder{spoke(fx.dir, nil)}}
			},
			wantType: filesync.ModeReceiveOnly,
		},
		{
			name: "a folder already as desired is left alone",
			setup: func(t *testing.T, fx fixture) filesync.Config {
				fx.fake.existing(t, placed(fx.dir, filesync.ModeSendReceive), []string{"*.tmp"})
				return filesync.Config{Folders: []filesync.Folder{spoke(fx.dir, func(f *filesync.Folder) {
					f.Bootstrapped = true
					f.IgnorePatterns = []string{"*.tmp"}
				})}}
			},
			wantType: filesync.ModeSendReceive,
		},
		{
			name: "pause, versioning and ignore changes are patched",
			setup: func(t *testing.T, fx fixture) filesync.Config {
				fx.fake.existing(t, placed(fx.dir, filesync.ModeSendReceive), nil)
				return filesync.Config{Folders: []filesync.Folder{spoke(fx.dir, func(f *filesync.Folder) {
					f.Bootstrapped = true
					f.Paused = true
					f.VersioningDays = 30
					f.IgnorePatterns = []string{"*.tmp"}
				})}}
			},
			wantCalls: []string{"POST /rest/db/ignores?folder=" + folder, "PATCH /rest/config/folders/" + folder},
			wantType:  filesync.ModeSendReceive,
			check: func(t *testing.T, fx fixture, res folderResult) {
				f := fx.fake.folders[folder]
				if f["paused"] != true || !strings.Contains(mustJSON(t, f["versioning"]), `"cleanoutDays":"30"`) {
					t.Errorf("folder = %v, want paused with 30 days of versioning", f)
				}
			},
		},
		{
			name: "a paused folder gets its new ignore patterns before it is resumed",
			setup: func(t *testing.T, fx fixture) filesync.Config {
				paused := placed(fx.dir, filesync.ModeSendReceive)
				paused.Paused = true
				fx.fake.existing(t, paused, nil)
				return filesync.Config{Folders: []filesync.Folder{spoke(fx.dir, func(f *filesync.Folder) {
					f.Bootstrapped = true
					f.IgnorePatterns = []string{".env"}
				})}}
			},
			wantCalls: []string{"POST /rest/db/ignores?folder=" + folder, "PATCH /rest/config/folders/" + folder},
			wantType:  filesync.ModeSendReceive,
		},
		{
			name: "a folder the server no longer lists leaves the configuration, its files stay",
			setup: func(t *testing.T, fx fixture) filesync.Config {
				keep(t, fx, fx.dir)
				fx.fake.existing(t, placed(fx.dir, filesync.ModeSendReceive), nil)
				return filesync.Config{}
			},
			wantCalls: []string{"DELETE /rest/config/folders/" + folder, "DELETE /rest/config/devices/" + hubID},
		},
		{
			name: "a path change forgets the old location before adding the new one",
			setup: func(t *testing.T, fx fixture) filesync.Config {
				keep(t, fx, fx.dir)
				fx.fake.existing(t, placed(fx.dir, filesync.ModeSendReceive), nil)
				return filesync.Config{Folders: []filesync.Folder{spoke(fx.dir+"-moved", nil)}}
			},
			wantCalls: []string{
				"DELETE /rest/config/folders/" + folder,
				"PUT /rest/config/folders/" + folder,
				"POST /rest/db/ignores?folder=" + folder,
				"PATCH /rest/config/folders/" + folder,
			},
			// The new directory starts over: receive-only until in sync.
			wantType: filesync.ModeReceiveOnly,
			check: func(t *testing.T, fx fixture, res folderResult) {
				if got := fx.fake.folders[folder]["path"]; got != fx.dir+"-moved" {
					t.Errorf("folder path = %v, want the new directory", got)
				}
			},
		},
		{
			name: "a path change to a directory with files stops the old location and waits",
			setup: func(t *testing.T, fx fixture) filesync.Config {
				keep(t, fx, fx.dir)
				keep(t, fx, fx.dir+"-moved")
				fx.fake.existing(t, placed(fx.dir, filesync.ModeSendReceive), nil)
				return filesync.Config{Folders: []filesync.Folder{spoke(fx.dir+"-moved", nil)}}
			},
			wantCalls: []string{"DELETE /rest/config/folders/" + folder},
			check: func(t *testing.T, fx fixture, res folderResult) {
				if res.state != filesync.StateNeedsConfirmation {
					t.Errorf("state = %q, want %q", res.state, filesync.StateNeedsConfirmation)
				}
			},
		},
		{
			name: "a path inside the agent's state directory is refused",
			setup: func(t *testing.T, fx fixture) filesync.Config {
				return filesync.Config{Folders: []filesync.Folder{spoke(filepath.Join(fx.stateDir, "syncthing"), nil)}}
			},
			wantCalls: []string{"PUT /rest/config/devices/" + hubID},
			check: func(t *testing.T, fx fixture, res folderResult) {
				if res.state != filesync.StateError {
					t.Errorf("state = %q, want %q", res.state, filesync.StateError)
				}
			},
		},
		{
			name: "a folder ID that is not a plain name is refused",
			setup: func(t *testing.T, fx fixture) filesync.Config {
				return filesync.Config{Folders: []filesync.Folder{{FolderID: "../escape", Role: filesync.RoleHub}}}
			},
			check: func(t *testing.T, fx fixture, res folderResult) {
				if _, err := os.Stat(filepath.Join(fx.stateDir, "syncthing", "escape")); err == nil {
					t.Error("a directory was created outside the hub directory")
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake, client := newFakeSyncthing(t)
			stateDir := t.TempDir()
			fx := fixture{fake: fake, stateDir: stateDir, dir: filepath.Join(t.TempDir(), "data"), seeded: new([]string)}
			want := tc.setup(t, fx)

			r := reconciler{
				selfID:   selfID,
				stateDir: stateDir,
				hubDir:   filepath.Join(stateDir, "syncthing", "hub"),
				logger:   zap.NewNop(),
			}
			results, err := r.apply(context.Background(), client, want)
			if err != nil {
				t.Fatalf("apply: %v", err)
			}

			if !slices.Equal(fake.calls, tc.wantCalls) {
				t.Errorf("calls:\n got %q\nwant %q", fake.calls, tc.wantCalls)
			}
			if got := fake.folderType(); got != tc.wantType {
				t.Errorf("folder type = %q, want %q", got, tc.wantType)
			}
			if tc.check != nil {
				var res folderResult
				if len(want.Folders) > 0 {
					res = results[want.Folders[0].FolderID]
				}
				tc.check(t, fx, res)
			}

			// Whatever was decided, the user's files are where they were.
			for _, dir := range *fx.seeded {
				if data, err := os.ReadFile(filepath.Join(dir, "keep.txt")); err != nil || string(data) != "user data" {
					t.Errorf("user file in %s changed or disappeared: %v", dir, err)
				}
			}

			// A second run changes nothing more.
			before := len(fake.calls)
			if _, err := r.apply(context.Background(), client, want); err != nil {
				t.Fatalf("second apply: %v", err)
			}
			if extra := fake.calls[before:]; len(extra) > 0 {
				t.Errorf("second run is not a no-op: %q", extra)
			}
		})
	}
}

// Two sync groups on the same files would carry each other's changes and
// deletions into both groups: the second one is refused, however its path is
// spelled.
func TestReconcile_OverlappingFolders(t *testing.T) {
	for _, second := range []string{".", "sub", ".." + string(filepath.Separator) + "data"} {
		t.Run(second, func(t *testing.T) {
			fake, client := newFakeSyncthing(t)
			stateDir := t.TempDir()
			dir := filepath.Join(t.TempDir(), "data")
			other := spoke(filepath.Join(dir, second), func(f *filesync.Folder) { f.FolderID = folder + "-2" })
			// Join cleaned the path; hand it over the way a server would not.
			other.Path = dir + string(filepath.Separator) + second
			want := filesync.Config{Folders: []filesync.Folder{spoke(dir, nil), other}}

			r := reconciler{selfID: selfID, stateDir: stateDir, hubDir: filepath.Join(stateDir, "syncthing", "hub"), logger: zap.NewNop()}
			results, err := r.apply(context.Background(), client, want)
			if err != nil {
				t.Fatal(err)
			}
			if res := results[folder]; res.state != "" {
				t.Errorf("first folder = %+v, want configured", res)
			}
			if res := results[folder+"-2"]; res.state != filesync.StateError {
				t.Errorf("overlapping folder = %+v, want an error", res)
			}
			if _, configured := fake.folders[folder+"-2"]; configured {
				t.Error("the overlapping folder was configured in Syncthing")
			}
		})
	}
}

// A symbolic link must not pass the agent's state directory off as a
// directory to sync.
func TestReconcile_LinkIntoStateDir(t *testing.T) {
	_, client := newFakeSyncthing(t)
	stateDir := t.TempDir()
	link := filepath.Join(t.TempDir(), "innocent")
	if err := os.Symlink(stateDir, link); err != nil {
		t.Skipf("cannot create a symbolic link here: %v", err)
	}

	r := reconciler{selfID: selfID, stateDir: stateDir, hubDir: filepath.Join(stateDir, "syncthing", "hub"), logger: zap.NewNop()}
	for _, path := range []string{link, filepath.Join(link, "syncthing"), filepath.Join(link, "not-yet-there")} {
		want := filesync.Config{Folders: []filesync.Folder{spoke(path, func(f *filesync.Folder) { f.AllowExisting = true })}}
		results, err := r.apply(context.Background(), client, want)
		if err != nil {
			t.Fatal(err)
		}
		if res := results[folder]; res.state != filesync.StateError {
			t.Errorf("%s: result = %+v, want an error", path, res)
		}
	}
}

// A new, empty group never sends an index entry: the spoke is promoted once
// it has had nothing to download for a while.
func TestInitialSyncDone_EmptyGroup(t *testing.T) {
	fake, client := newFakeSyncthing(t)
	fake.remoteValid = true
	r := reconciler{selfID: selfID, logger: zap.NewNop(), emptyGroupGrace: 20 * time.Millisecond}
	f := spoke(t.TempDir(), nil)

	if r.initialSyncDone(context.Background(), client, f) {
		t.Fatal("promoted on the first look")
	}
	time.Sleep(30 * time.Millisecond)
	if !r.initialSyncDone(context.Background(), client, f) {
		t.Error("not promoted after the grace period")
	}

	// Work to do restarts the wait.
	fake.mu.Lock()
	fake.status = DBStatus{State: "syncing", NeedTotalItems: 1}
	fake.mu.Unlock()
	if r.initialSyncDone(context.Background(), client, f) {
		t.Error("promoted while files are missing")
	}
	fake.mu.Lock()
	fake.status = DBStatus{State: "idle"}
	fake.mu.Unlock()
	if r.initialSyncDone(context.Background(), client, f) {
		t.Error("the wait did not start over")
	}
}

// When Syncthing stays down, the server must stop showing the last good
// state: after a while every folder is reported in error.
func TestService_ReportsFailure(t *testing.T) {
	svc := &Service{sup: &supervisor{}, logger: zap.NewNop()}
	svc.ApplyConfig(filesync.Config{Folders: []filesync.Folder{
		{FolderID: folder, Generation: "gen-1", Role: filesync.RoleSpoke, Bootstrapped: true},
	}})
	reporter := &recordingReporter{}

	svc.reconcile(context.Background(), reporter)
	if len(reporter.reports) != 0 {
		t.Fatalf("a failure that just started was reported: %+v", reporter.reports)
	}

	svc.failingSince = time.Now().Add(-failureReportAfter - time.Second)
	svc.reconcile(context.Background(), reporter)
	svc.reconcile(context.Background(), reporter) // unchanged: not sent again
	if len(reporter.reports) != 1 {
		t.Fatalf("reports = %d, want 1", len(reporter.reports))
	}
	st := reporter.reports[0][0]
	if st.State != filesync.StateError || st.Generation != "gen-1" || !strings.Contains(st.Error, "syncthing is not running") {
		t.Errorf("status = %+v", st)
	}
}

type recordingReporter struct{ reports [][]filesync.FolderStatus }

func (r *recordingReporter) ReportSyncStatus(_ context.Context, folders []filesync.FolderStatus) error {
	r.reports = append(r.reports, folders)
	return nil
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestFolderState(t *testing.T) {
	cases := []struct {
		name   string
		paused bool
		db     DBStatus
		state  string
		errMsg string
	}{
		{"in sync", false, DBStatus{State: "idle"}, filesync.StateIdle, ""},
		{"paused wins", true, DBStatus{State: "error", Error: "x"}, filesync.StatePaused, ""},
		{"scanning", false, DBStatus{State: "scan-waiting"}, filesync.StateScanning, ""},
		{"syncing", false, DBStatus{State: "sync-preparing"}, filesync.StateSyncing, ""},
		{"idle but behind", false, DBStatus{State: "idle", NeedTotalItems: 2}, filesync.StateSyncing, ""},
		{"folder error", false, DBStatus{State: "error", Error: "folder marker missing"}, filesync.StateError, "folder marker missing"},
		{"failed items", false, DBStatus{State: "idle", PullErrors: 2}, filesync.StateError, "2 items could not be synced"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			state, errMsg := folderState(c.paused, c.db)
			if state != c.state || errMsg != c.errMsg {
				t.Errorf("folderState = %q, %q; want %q, %q", state, errMsg, c.state, c.errMsg)
			}
		})
	}
}

func TestConflictsIn(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{
		"notes.txt",
		"notes.sync-conflict-20261115-101500-ABCDEFG.txt",
		"sub/photo.sync-conflict-20261115-101501-ABCDEFG.jpg",
		".stversions/old.sync-conflict-20260101-000000-ABCDEFG.txt",
	} {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	f := filesync.Folder{FolderID: folder, Path: dir}
	var c collector

	count, paths := c.conflictsIn(f, filesync.StateIdle, 7)
	slices.Sort(paths)
	want := []string{"notes.sync-conflict-20261115-101500-ABCDEFG.txt", "sub/photo.sync-conflict-20261115-101501-ABCDEFG.jpg"}
	if count != 2 || !slices.Equal(paths, want) {
		t.Errorf("conflicts = %d %v, want 2 %v", count, paths, want)
	}

	// The directory is walked again only when the index moved on.
	if err := os.Remove(filepath.Join(dir, want[0])); err != nil {
		t.Fatal(err)
	}
	if count, _ := c.conflictsIn(f, filesync.StateIdle, 7); count != 2 {
		t.Errorf("rescanned at the same sequence: count = %d", count)
	}
	if count, _ := c.conflictsIn(f, filesync.StateSyncing, 8); count != 2 {
		t.Errorf("rescanned while syncing: count = %d", count)
	}
	if count, _ := c.conflictsIn(f, filesync.StateIdle, 8); count != 1 {
		t.Errorf("count after resolving one conflict = %d, want 1", count)
	}
}
