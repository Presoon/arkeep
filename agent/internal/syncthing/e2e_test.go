package syncthing

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/arkeep-io/arkeep/agent/internal/restic"
	"github.com/arkeep-io/arkeep/shared/filesync"
)

// These tests drive the real embedded Syncthing binary: a hub and spokes on
// loopback, configured only through Service, the way the server drives an
// agent. They prove the hub-and-spoke model of ADR 0018 and the invariants
// that protect the user's files.

const (
	e2eFolder   = "arkeep-e2e"
	e2ePassword = "e2e-folder-password"
	// e2eTimeout bounds each wait. Spokes redial the hub every 20 seconds.
	e2eTimeout = 90 * time.Second
)

var (
	binOnce sync.Once
	binDir  string
	binPath string
	binErr  error
)

func TestMain(m *testing.M) {
	code := m.Run()
	if binDir != "" {
		_ = os.RemoveAll(binDir)
	}
	os.Exit(code)
}

// syncthingBinary extracts the embedded binary once per test process.
func syncthingBinary(t *testing.T) string {
	t.Helper()
	binOnce.Do(func() {
		if binDir, binErr = os.MkdirTemp("", "arkeep-syncthingtest-*"); binErr == nil {
			binPath, binErr = restic.NewExtractor(binDir).SyncthingPath()
		}
	})
	if binErr != nil {
		t.Fatalf("prepare syncthing binary: %v", binErr)
	}
	return binPath
}

// node is the file-sync service of one agent, with the statuses it reported.
type node struct {
	t        *testing.T
	name     string
	stateDir string
	hubAddr  string // set on the hub only

	svc    *Service
	cancel context.CancelFunc
	done   chan struct{}

	mu       sync.Mutex
	statuses []filesync.FolderStatus
}

func newNode(t *testing.T, name string, hub bool) *node {
	n := &node{t: t, name: name, stateDir: filepath.Join(t.TempDir(), name)}
	if hub {
		l, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		n.hubAddr = "tcp://" + l.Addr().String()
		_ = l.Close()
	}
	n.start()
	return n
}

func (n *node) start() {
	n.t.Helper()
	cfg := Config{Binary: syncthingBinary(n.t), StateDir: n.stateDir}
	if n.hubAddr != "" {
		cfg.HubAddresses, cfg.ListenAddr = []string{n.hubAddr}, n.hubAddr
	}
	svc, err := New(cfg, zap.NewNop())
	if err != nil {
		n.t.Fatalf("%s: %v", n.name, err)
	}
	svc.minInterval = 200 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	n.svc, n.cancel, n.done = svc, cancel, make(chan struct{})
	go func() {
		svc.Run(ctx, n)
		close(n.done)
	}()
}

func (n *node) stop() {
	n.cancel()
	<-n.done
}

func (n *node) ReportSyncStatus(_ context.Context, folders []filesync.FolderStatus) error {
	n.mu.Lock()
	n.statuses = folders
	n.mu.Unlock()
	return nil
}

// status returns the last reported status of the test folder.
func (n *node) status() (filesync.FolderStatus, bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, st := range n.statuses {
		if st.FolderID == e2eFolder {
			return st, true
		}
	}
	return filesync.FolderStatus{}, false
}

// client waits for Syncthing to answer and returns its API client.
func (n *node) client() *Client {
	n.t.Helper()
	var c *Client
	eventually(n.t, n.name+" syncthing API", func() bool {
		c = n.svc.sup.api()
		return c != nil
	})
	return c
}

func (n *node) device() filesync.Device {
	d := filesync.Device{DeviceID: n.svc.DeviceID(), Name: n.name}
	if n.hubAddr != "" {
		d.Addresses = []string{n.hubAddr}
	}
	return d
}

func (n *node) rescan() {
	n.t.Helper()
	if err := n.svc.Action(context.Background(), filesync.Action{FolderID: e2eFolder, Action: filesync.ActionRescan}); err != nil {
		n.t.Fatalf("%s: rescan: %v", n.name, err)
	}
}

// hubConfig is what the server sends the hub for the given spokes.
func hubConfig(spokes ...*node) filesync.Config {
	f := filesync.Folder{FolderID: e2eFolder, Label: "e2e", Role: filesync.RoleHub, Bootstrapped: true}
	for _, s := range spokes {
		f.Devices = append(f.Devices, s.device())
	}
	return filesync.Config{Folders: []filesync.Folder{f}}
}

// spokeConfig is what the server sends a spoke syncing path.
func spokeConfig(hub *node, path string, change func(*filesync.Folder)) filesync.Config {
	f := filesync.Folder{
		FolderID:       e2eFolder,
		Label:          "e2e",
		Role:           filesync.RoleSpoke,
		Path:           path,
		Mode:           filesync.ModeSendReceive,
		Password:       e2ePassword,
		IgnorePatterns: []string{"node_modules"},
		Devices:        []filesync.Device{hub.device()},
	}
	if change != nil {
		change(&f)
	}
	return filesync.Config{Folders: []filesync.Folder{f}}
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(e2eTimeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(200 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func hasContent(path, content string) bool {
	data, err := os.ReadFile(path)
	return err == nil && string(data) == content
}

// userFiles lists the files of dir that belong to the user, relative to it.
func userFiles(t *testing.T, dir string) []string {
	t.Helper()
	var files []string
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == ".stfolder" || d.Name() == ".stversions" {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() != ".stignore" {
			rel, _ := filepath.Rel(dir, path)
			files = append(files, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(files)
	return files
}

func TestHubAndSpoke(t *testing.T) {
	if testing.Short() {
		t.Skip("starts several Syncthing instances")
	}

	hub := newNode(t, "hub", true)
	a := newNode(t, "spoke-a", false)
	b := newNode(t, "spoke-b", false)
	c := newNode(t, "spoke-c", false)
	nodes := []*node{hub, a, b, c}
	t.Cleanup(func() {
		var wg sync.WaitGroup
		for _, n := range nodes {
			wg.Go(n.stop)
		}
		wg.Wait()
	})

	dirA := filepath.Join(t.TempDir(), "a")
	dirB := filepath.Join(t.TempDir(), "b")
	dirC := filepath.Join(t.TempDir(), "c")
	dirBMoved := filepath.Join(t.TempDir(), "b-moved")
	write(t, filepath.Join(dirA, "docs", "report.txt"), "quarterly numbers")
	write(t, filepath.Join(dirA, "node_modules", "pkg", "index.js"), "ignored")

	allowExisting := func(f *filesync.Folder) { f.AllowExisting = true }
	bootstrapped := func(f *filesync.Folder) { f.Bootstrapped = true }

	// A seeds the group with the files it already has (confirmed by the
	// admin); B joins with an empty directory.
	hub.svc.ApplyConfig(hubConfig(a, b))
	a.svc.ApplyConfig(spokeConfig(hub, dirA, allowExisting))
	b.svc.ApplyConfig(spokeConfig(hub, dirB, nil))

	t.Run("a new member receives the group's files through the hub", func(t *testing.T) {
		eventually(t, "report.txt on B", func() bool {
			return hasContent(filepath.Join(dirB, "docs", "report.txt"), "quarterly numbers")
		})
		if exists(filepath.Join(dirB, "node_modules")) {
			t.Error("an ignored directory was synced")
		}
	})

	t.Run("a new member is receive-only until its first sync is complete", func(t *testing.T) {
		eventually(t, "B bootstrapped and in sync", func() bool {
			st, ok := b.status()
			return ok && st.Bootstrapped && st.HubConnected && st.State == filesync.StateIdle
		})
		folders, err := b.svc.rec.currentFolders(context.Background(), b.client())
		if err != nil {
			t.Fatal(err)
		}
		if got := folders[e2eFolder].Type; got != filesync.ModeSendReceive {
			t.Errorf("folder type after the initial sync = %q, want %q", got, filesync.ModeSendReceive)
		}
		// The promotion relied on the hub's index having arrived, not on the
		// grace period for empty groups.
		if _, indexed, err := b.client().Remote(context.Background(), e2eFolder, hub.svc.DeviceID()); err != nil || !indexed {
			t.Errorf("hub index received = %v, %v; want true", indexed, err)
		}
		// The server records the bootstrap and says so from now on.
		b.svc.ApplyConfig(spokeConfig(hub, dirB, bootstrapped))

		write(t, filepath.Join(dirB, "from-b.txt"), "written on B")
		b.rescan()
		eventually(t, "from-b.txt on A", func() bool { return hasContent(filepath.Join(dirA, "from-b.txt"), "written on B") })
	})

	t.Run("the hub stores no plain text", func(t *testing.T) {
		stored := 0
		err := filepath.WalkDir(hub.svc.rec.hubDir, func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			stored++
			if strings.Contains(path, "report") || strings.Contains(path, "from-b") {
				t.Errorf("file name in plain text on the hub: %s", path)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if strings.Contains(string(data), "quarterly numbers") {
				t.Errorf("file content in plain text on the hub: %s", path)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if stored == 0 {
			t.Error("the hub stores nothing")
		}
	})

	t.Run("a spoke only listens on loopback and looks for no peer", func(t *testing.T) {
		opts, err := a.client().Options(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		// The API holds the folder passwords: it answers the agent only.
		if _, err := NewClient(strings.TrimPrefix(a.client().base, "http://"), "").Folders(context.Background()); err == nil {
			t.Error("Syncthing's API answered a request without the API key")
		}
		for key, want := range hardenedOptions(spokeListenAddr) {
			got, _ := json.Marshal(opts[key])
			wanted, _ := json.Marshal(want)
			if string(got) != string(wanted) {
				t.Errorf("option %s = %s, want %s", key, got, wanted)
			}
		}
	})

	t.Run("a spoke that was offline catches up from the hub alone", func(t *testing.T) {
		b.stop()
		before, err := hub.client().DBStatus(context.Background(), e2eFolder)
		if err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(dirA, "while-b-was-away.txt"), "offline relay")
		a.rescan()
		eventually(t, "the hub to hold the new file", func() bool {
			st, err := hub.client().DBStatus(context.Background(), e2eFolder)
			return err == nil && st.GlobalBytes > before.GlobalBytes && st.NeedTotalItems == 0 && st.State == "idle"
		})
		a.stop()

		b.start()
		b.svc.ApplyConfig(spokeConfig(hub, dirB, bootstrapped))
		eventually(t, "the file on B while A is down", func() bool {
			return hasContent(filepath.Join(dirB, "while-b-was-away.txt"), "offline relay")
		})

		a.start()
		a.svc.ApplyConfig(spokeConfig(hub, dirA, bootstrapped))
	})

	t.Run("a directory that already holds files joins only after confirmation", func(t *testing.T) {
		write(t, filepath.Join(dirC, "old-copy.txt"), "stale file on C")
		hub.svc.ApplyConfig(hubConfig(a, b, c))
		c.svc.ApplyConfig(spokeConfig(hub, dirC, nil))

		eventually(t, "C to ask for confirmation", func() bool {
			st, ok := c.status()
			return ok && st.State == filesync.StateNeedsConfirmation
		})
		folders, err := c.client().Folders(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(folders) != 0 {
			t.Errorf("an unconfirmed directory was configured in Syncthing: %v", folders)
		}
		if got := userFiles(t, dirC); !slices.Equal(got, []string{"old-copy.txt"}) {
			t.Errorf("unconfirmed directory changed: %v", got)
		}

		// The admin confirms: the files of C are merged into the group.
		c.svc.ApplyConfig(spokeConfig(hub, dirC, allowExisting))
		eventually(t, "old-copy.txt on A", func() bool { return exists(filepath.Join(dirA, "old-copy.txt")) })
		eventually(t, "report.txt on C", func() bool { return exists(filepath.Join(dirC, "docs", "report.txt")) })
	})

	t.Run("changing a member's path leaves the old directory and the group intact", func(t *testing.T) {
		groupFiles := userFiles(t, dirA)
		oldFiles := userFiles(t, dirB)
		b.svc.ApplyConfig(spokeConfig(hub, dirBMoved, nil))
		eventually(t, "the new directory to be in sync", func() bool {
			st, ok := b.status()
			return ok && st.Bootstrapped && st.State == filesync.StateIdle && exists(filepath.Join(dirBMoved, "docs", "report.txt"))
		})
		if got := userFiles(t, dirB); !slices.Equal(got, oldFiles) {
			t.Errorf("old directory changed:\n got %v\nwant %v", got, oldFiles)
		}
		// Nothing was deleted from the group because the new directory
		// started empty. node_modules is ignored and only exists on A.
		a.rescan()
		time.Sleep(3 * time.Second)
		if got := userFiles(t, dirA); !slices.Equal(got, groupFiles) {
			t.Errorf("group files changed after a path change:\n got %v\nwant %v", got, groupFiles)
		}
	})

	t.Run("concurrent edits are kept as a conflict copy and reported", func(t *testing.T) {
		write(t, filepath.Join(dirA, "notes.txt"), "base")
		a.rescan()
		eventually(t, "notes.txt on C", func() bool { return hasContent(filepath.Join(dirC, "notes.txt"), "base") })

		hub.stop()
		write(t, filepath.Join(dirA, "notes.txt"), "edited on A")
		a.rescan()
		time.Sleep(2 * time.Second) // different modification times
		write(t, filepath.Join(dirC, "notes.txt"), "edited on C")
		c.rescan()
		hub.start()
		hub.svc.ApplyConfig(hubConfig(a, b, c))

		eventually(t, "a conflict to be reported", func() bool {
			for _, n := range []*node{a, c} {
				if st, ok := n.status(); ok && st.Conflicts > 0 && len(st.ConflictPaths) > 0 &&
					strings.Contains(st.ConflictPaths[0], "notes.sync-conflict-") {
					return true
				}
			}
			return false
		})
	})

	t.Run("leaving the group removes the folder from Syncthing and keeps the files", func(t *testing.T) {
		before := userFiles(t, dirC)
		if len(before) == 0 {
			t.Fatal("C has no files to keep")
		}
		c.svc.ApplyConfig(filesync.Config{})
		eventually(t, "Syncthing on C to have no folder and no device", func() bool {
			folders, err := c.client().Folders(context.Background())
			if err != nil || len(folders) != 0 {
				return false
			}
			devices, err := c.svc.rec.currentDevices(context.Background(), c.client())
			return err == nil && len(devices) == 0
		})
		if got := userFiles(t, dirC); !slices.Equal(got, before) {
			t.Errorf("files changed when leaving the group:\n got %v\nwant %v", got, before)
		}
	})
}
