package filesync

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/arkeep-io/arkeep/server/internal/db"
	"github.com/arkeep-io/arkeep/server/internal/db/dbtest"
	"github.com/arkeep-io/arkeep/server/internal/notification"
	"github.com/arkeep-io/arkeep/server/internal/repositories"
	syncapi "github.com/arkeep-io/arkeep/shared/filesync"
	proto "github.com/arkeep-io/arkeep/shared/proto"
)

const (
	hubDevice    = "HUBAAAA-HUBAAAA-HUBAAAA-HUBAAAA-HUBAAAA-HUBAAAA-HUBAAAA-HUBAAAA"
	laptopDevice = "LAPTOPA-LAPTOPA-LAPTOPA-LAPTOPA-LAPTOPA-LAPTOPA-LAPTOPA-LAPTOPA"
	pcDevice     = "PCAAAAA-PCAAAAA-PCAAAAA-PCAAAAA-PCAAAAA-PCAAAAA-PCAAAAA-PCAAAAA"
	hubAddress   = "tcp://hub.example.com:22000"
)

// fakeDispatcher records what is sent to agents. Every agent is connected
// unless listed in offline.
type fakeDispatcher struct {
	offline map[string]bool
	// onDispatch, when set, runs before an assignment is recorded.
	onDispatch func()

	mu   sync.Mutex
	sent map[string][]*proto.JobAssignment
}

func (d *fakeDispatcher) IsConnected(agentID string) bool { return !d.offline[agentID] }

func (d *fakeDispatcher) Dispatch(agentID string, job *proto.JobAssignment) error {
	if d.onDispatch != nil {
		d.onDispatch()
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.sent == nil {
		d.sent = map[string][]*proto.JobAssignment{}
	}
	d.sent[agentID] = append(d.sent[agentID], job)
	return nil
}

// config returns the last sync configuration sent to an agent.
func (d *fakeDispatcher) config(t *testing.T, agentID uuid.UUID) syncapi.Config {
	t.Helper()
	jobs := d.sent[agentID.String()]
	if len(jobs) == 0 {
		t.Fatalf("no sync configuration was sent to agent %s", agentID)
	}
	last := jobs[len(jobs)-1]
	if last.Type != proto.JobType_JOB_TYPE_SYNC_CONFIG {
		t.Fatalf("last assignment is %v, want a sync configuration", last.Type)
	}
	var cfg syncapi.Config
	if err := json.Unmarshal(last.Payload, &cfg); err != nil {
		t.Fatal(err)
	}
	return cfg
}

type fakeNotifier struct{ issues []notification.SyncIssue }

func (n *fakeNotifier) NotifySyncIssue(_ context.Context, issue notification.SyncIssue) error {
	n.issues = append(n.issues, issue)
	return nil
}

func (n *fakeNotifier) kinds() []string {
	kinds := make([]string, len(n.issues))
	for i, issue := range n.issues {
		kinds[i] = issue.Kind
	}
	return kinds
}

// fixture is a sync group "Docs" with a hub and two spokes (laptop, pc).
type fixture struct {
	svc      *Service
	repo     repositories.SyncRepository
	agents   repositories.AgentRepository
	dispatch *fakeDispatcher
	notif    *fakeNotifier

	group           *db.SyncGroup
	hub, laptop, pc *db.Agent
	laptopMember    *db.SyncGroupMember
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	if err := db.InitEncryption(bytes.Repeat([]byte("k"), 32)); err != nil {
		t.Fatalf("db.InitEncryption: %v", err)
	}
	gdb := dbtest.New(t)
	ctx := context.Background()
	fx := &fixture{
		repo:     repositories.NewSyncRepository(gdb),
		agents:   repositories.NewAgentRepository(gdb),
		dispatch: &fakeDispatcher{offline: map[string]bool{}},
		notif:    &fakeNotifier{},
	}
	fx.svc = NewService(fx.repo, fx.agents, fx.dispatch, fx.notif, zap.NewNop())

	agent := func(name, device, hubAddrs string) *db.Agent {
		a := &db.Agent{Name: name, Hostname: name, Status: "online", SyncDeviceID: device, SyncHubAddresses: hubAddrs}
		if err := fx.agents.Create(ctx, a); err != nil {
			t.Fatalf("create agent: %v", err)
		}
		return a
	}
	fx.hub = agent("nas", hubDevice, hubAddress)
	fx.laptop = agent("laptop", laptopDevice, "")
	fx.pc = agent("pc", pcDevice, "")

	fx.group = &db.SyncGroup{
		Name:           "Docs",
		FolderID:       "arkeep-docs",
		Password:       db.EncryptedString("folder-secret"),
		IgnorePatterns: `["node_modules"]`,
		VersioningDays: 30,
	}
	hub := &db.SyncGroupMember{AgentID: fx.hub.ID, Role: syncapi.RoleHub, Mode: syncapi.ModeSendReceive, Bootstrapped: true, ConflictPaths: "[]"}
	if err := fx.repo.CreateGroup(ctx, fx.group, hub); err != nil {
		t.Fatalf("create group: %v", err)
	}
	spoke := func(a *db.Agent, path string) *db.SyncGroupMember {
		m := &db.SyncGroupMember{GroupID: fx.group.ID, AgentID: a.ID, Role: syncapi.RoleSpoke, Path: path, Mode: syncapi.ModeSendReceive, ConflictPaths: "[]"}
		if err := fx.repo.CreateMember(ctx, m); err != nil {
			t.Fatalf("create member: %v", err)
		}
		return m
	}
	fx.laptopMember = spoke(fx.laptop, "/home/me/docs")
	spoke(fx.pc, `C:\Users\me\docs`)
	return fx
}

func (fx *fixture) member(t *testing.T) *db.SyncGroupMember {
	t.Helper()
	m, err := fx.repo.GetMember(context.Background(), fx.laptopMember.ID)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func (fx *fixture) report(t *testing.T, st *proto.SyncFolderStatus) {
	t.Helper()
	st.FolderId = fx.group.FolderID
	if st.Generation == "" {
		st.Generation = generation(fx.member(t))
	}
	report := &proto.SyncStatusReport{AgentId: fx.laptop.ID.String(), Folders: []*proto.SyncFolderStatus{st}}
	if err := fx.svc.HandleReport(context.Background(), fx.laptop.ID, report); err != nil {
		t.Fatalf("HandleReport: %v", err)
	}
}

// The hub must be able to relay the folder without being able to read it.
func TestDesiredState_HubGetsNoSecret(t *testing.T) {
	fx := newFixture(t)
	fx.svc.PushAgents(context.Background(), fx.hub.ID)

	raw := string(fx.dispatch.sent[fx.hub.ID.String()][0].Payload)
	for _, secret := range []string{"folder-secret", "/home/me/docs", "node_modules"} {
		if strings.Contains(raw, secret) {
			t.Errorf("the hub's configuration contains %q: %s", secret, raw)
		}
	}

	cfg := fx.dispatch.config(t, fx.hub.ID)
	if len(cfg.Folders) != 1 {
		t.Fatalf("folders = %d, want 1", len(cfg.Folders))
	}
	f := cfg.Folders[0]
	if f.Role != syncapi.RoleHub || f.FolderID != "arkeep-docs" || !f.Bootstrapped {
		t.Errorf("hub folder = %+v", f)
	}
	var devices []string
	for _, d := range f.Devices {
		devices = append(devices, d.DeviceID)
		if len(d.Addresses) != 0 {
			t.Errorf("the hub is told to dial spoke %s at %v", d.Name, d.Addresses)
		}
	}
	slices.Sort(devices)
	if !slices.Equal(devices, []string{laptopDevice, pcDevice}) {
		t.Errorf("hub devices = %v, want both spokes", devices)
	}
}

func TestDesiredState_SpokeDialsOnlyTheHub(t *testing.T) {
	fx := newFixture(t)
	fx.svc.PushAgents(context.Background(), fx.laptop.ID)

	cfg := fx.dispatch.config(t, fx.laptop.ID)
	if len(cfg.Folders) != 1 {
		t.Fatalf("folders = %d, want 1", len(cfg.Folders))
	}
	f := cfg.Folders[0]
	want := syncapi.Folder{
		FolderID:       "arkeep-docs",
		Label:          "Docs",
		Role:           syncapi.RoleSpoke,
		Path:           "/home/me/docs",
		Mode:           syncapi.ModeSendReceive,
		Password:       "folder-secret",
		IgnorePatterns: []string{"node_modules"},
		VersioningDays: 30,
		Devices:        []syncapi.Device{{DeviceID: hubDevice, Name: "nas", Addresses: []string{hubAddress}}},
	}
	if f.Generation == "" {
		t.Error("the folder carries no generation")
	}
	want.Generation = f.Generation
	got, _ := json.Marshal(f)
	wanted, _ := json.Marshal(want)
	if string(got) != string(wanted) {
		t.Errorf("spoke folder:\n got %s\nwant %s", got, wanted)
	}
}

func TestPushAgents_SkipsAgentsThatCannotApplyIt(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()

	// Offline: it is sent its configuration when it connects.
	fx.dispatch.offline[fx.pc.ID.String()] = true
	// Runs without file sync: it would not understand the assignment.
	old := &db.Agent{Name: "old", Hostname: "old", Status: "online"}
	if err := fx.agents.Create(ctx, old); err != nil {
		t.Fatal(err)
	}

	fx.svc.PushAgents(ctx, fx.pc.ID, old.ID, fx.laptop.ID, fx.laptop.ID)

	if n := len(fx.dispatch.sent[fx.pc.ID.String()]) + len(fx.dispatch.sent[old.ID.String()]); n != 0 {
		t.Errorf("%d assignments sent to agents that cannot apply them", n)
	}
	if n := len(fx.dispatch.sent[fx.laptop.ID.String()]); n != 1 {
		t.Errorf("laptop was sent %d configurations, want 1", n)
	}
}

// An agent that left every group must be told so: an empty list, not null,
// which is what makes it drop the folders it still syncs.
func TestDesiredState_AgentInNoGroup(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	if err := fx.repo.DeleteMember(ctx, fx.laptopMember.ID); err != nil {
		t.Fatal(err)
	}
	fx.svc.PushAgents(ctx, fx.laptop.ID)
	if got := string(fx.dispatch.sent[fx.laptop.ID.String()][0].Payload); got != `{"folders":[]}` {
		t.Errorf("payload = %s, want an empty folder list", got)
	}
}

// A hub restarted without file sync must not make its spokes drop the folder.
func TestDesiredState_HubWithoutSyncKeepsTheSpokeFolder(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	fx.hub.SyncDeviceID, fx.hub.SyncHubAddresses = "", ""
	if err := fx.agents.Update(ctx, fx.hub); err != nil {
		t.Fatal(err)
	}
	fx.svc.PushAgents(ctx, fx.laptop.ID)
	cfg := fx.dispatch.config(t, fx.laptop.ID)
	if len(cfg.Folders) != 1 || len(cfg.Folders[0].Devices) != 0 {
		t.Errorf("folders = %+v, want the folder kept without a device", cfg.Folders)
	}
}

func TestHandleReport_StoresStatus(t *testing.T) {
	fx := newFixture(t)
	fx.report(t, &proto.SyncFolderStatus{
		State: syncapi.StateSyncing, NeedItems: 3, NeedBytes: 4096, GlobalBytes: 1 << 20, HubConnected: true,
	})
	m := fx.member(t)
	if m.State != syncapi.StateSyncing || m.NeedItems != 3 || m.NeedBytes != 4096 || m.GlobalBytes != 1<<20 || !m.HubConnected {
		t.Errorf("stored status = %+v", m)
	}
	if m.StatusAt == nil || m.LastSyncedAt != nil {
		t.Errorf("status_at = %v, last_synced_at = %v; want set and unset", m.StatusAt, m.LastSyncedAt)
	}

	fx.report(t, &proto.SyncFolderStatus{State: syncapi.StateIdle, HubConnected: true})
	if fx.member(t).LastSyncedAt == nil {
		t.Error("last_synced_at not set when the member is in sync")
	}
	if len(fx.notif.issues) != 0 {
		t.Errorf("unexpected notifications: %v", fx.notif.kinds())
	}
}

func TestHandleReport_RecordsBootstrapOnce(t *testing.T) {
	fx := newFixture(t)
	fx.report(t, &proto.SyncFolderStatus{State: syncapi.StateIdle, HubConnected: true, Bootstrapped: true})
	if !fx.member(t).Bootstrapped {
		t.Fatal("bootstrap not recorded")
	}
	// The spoke is told that its bootstrap is on record.
	if cfg := fx.dispatch.config(t, fx.laptop.ID); !cfg.Folders[0].Bootstrapped {
		t.Error("the spoke was not sent its recorded bootstrap")
	}
	sent := len(fx.dispatch.sent[fx.laptop.ID.String()])

	// A later report cannot take it back, and does not push again.
	fx.report(t, &proto.SyncFolderStatus{State: syncapi.StateSyncing, HubConnected: true, Bootstrapped: false})
	if !fx.member(t).Bootstrapped {
		t.Error("a later report undid the bootstrap")
	}
	if len(fx.dispatch.sent[fx.laptop.ID.String()]) != sent {
		t.Error("a report that changed nothing pushed a configuration")
	}
}

// A report computed before the member was moved says nothing about the new
// directory: it must neither be stored nor mark the new placement
// bootstrapped, and it must leave the admin's change alone.
func TestHandleReport_IgnoresAnEarlierPlacement(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	old := generation(fx.member(t))

	m := fx.member(t)
	m.Path, m.Mode = "/home/me/moved", syncapi.ModeReceiveOnly
	if err := fx.repo.UpdateMember(ctx, m); err != nil {
		t.Fatal(err)
	}

	fx.report(t, &proto.SyncFolderStatus{Generation: old, State: syncapi.StateIdle, HubConnected: true, Bootstrapped: true})

	got := fx.member(t)
	if got.Bootstrapped || got.State != "" {
		t.Errorf("a report about the old path was applied: bootstrapped=%v state=%q", got.Bootstrapped, got.State)
	}
	if got.Path != "/home/me/moved" || got.Mode != syncapi.ModeReceiveOnly {
		t.Errorf("the report undid the admin's change: path=%q mode=%q", got.Path, got.Mode)
	}

	// The same report about the current placement is taken.
	fx.report(t, &proto.SyncFolderStatus{State: syncapi.StateIdle, HubConnected: true, Bootstrapped: true})
	if got := fx.member(t); !got.Bootstrapped || got.Path != "/home/me/moved" || got.Mode != syncapi.ModeReceiveOnly {
		t.Errorf("member = %+v", got)
	}
}

// Two changes saved back to back are pushed by two requests. Whatever their
// interleaving, the configuration an agent receives last must be the newest.
func TestPushAgents_NeverDeliversAnOlderConfigurationLast(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	fx.dispatch.onDispatch = func() { time.Sleep(time.Millisecond) }

	var wg sync.WaitGroup
	for i := range 20 {
		fx.group.Paused = i%2 == 0
		if err := fx.repo.UpdateGroup(ctx, fx.group); err != nil {
			t.Fatal(err)
		}
		wg.Go(func() { fx.svc.PushAgents(ctx, fx.laptop.ID) })
	}
	wg.Wait()

	if cfg := fx.dispatch.config(t, fx.laptop.ID); cfg.Folders[0].Paused != fx.group.Paused {
		t.Errorf("last configuration sent has paused=%v, the group has paused=%v", cfg.Folders[0].Paused, fx.group.Paused)
	}
}

func TestHandleReport_NotifiesTransitionsOnly(t *testing.T) {
	fx := newFixture(t)
	failing := &proto.SyncFolderStatus{State: syncapi.StateError, Error: "folder marker missing", HubConnected: true}
	fx.report(t, failing)
	fx.report(t, failing)
	if got := fx.notif.kinds(); !slices.Equal(got, []string{notification.SyncIssueError}) {
		t.Fatalf("notifications after two error reports = %v, want one error", got)
	}
	if issue := fx.notif.issues[0]; issue.GroupName != "Docs" || issue.AgentName != "laptop" || issue.Detail != "folder marker missing" {
		t.Errorf("issue = %+v", issue)
	}

	conflict := &proto.SyncFolderStatus{
		State: syncapi.StateIdle, HubConnected: true, Conflicts: 1,
		ConflictPaths: []string{"notes.sync-conflict-20261115-101500-ABCDEFG.txt"},
	}
	fx.report(t, conflict)
	fx.report(t, conflict)
	want := []string{notification.SyncIssueError, notification.SyncIssueConflict}
	if got := fx.notif.kinds(); !slices.Equal(got, want) {
		t.Fatalf("notifications = %v, want %v", got, want)
	}
	if m := fx.member(t); m.Conflicts != 1 || !strings.Contains(m.ConflictPaths, "notes.sync-conflict") {
		t.Errorf("stored conflicts = %d %s", m.Conflicts, m.ConflictPaths)
	}
}

func TestNotifyHubUnreachable_OncePerOutage(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	fx.report(t, &proto.SyncFolderStatus{State: syncapi.StateSyncing, HubConnected: false})

	// A fresh outage is not worth a notification.
	if n := fx.svc.NotifyHubUnreachable(ctx); n != 0 {
		t.Fatalf("notified %d spokes of an outage that just started", n)
	}

	m := fx.member(t)
	since := time.Now().UTC().Add(-hubUnreachableAfter - time.Minute)
	m.HubUnreachableSince = &since
	if err := fx.repo.SaveMemberStatus(ctx, m); err != nil {
		t.Fatal(err)
	}
	if n := fx.svc.NotifyHubUnreachable(ctx); n != 1 {
		t.Fatalf("notified %d spokes, want 1", n)
	}
	if n := fx.svc.NotifyHubUnreachable(ctx); n != 0 {
		t.Errorf("the same outage was notified again (%d)", n)
	}
	if got := fx.notif.kinds(); !slices.Equal(got, []string{notification.SyncIssueHubUnreachable}) {
		t.Errorf("notifications = %v", got)
	}

	// Reaching the hub again ends the outage: the next one notifies again.
	fx.report(t, &proto.SyncFolderStatus{State: syncapi.StateIdle, HubConnected: true})
	if m := fx.member(t); m.HubUnreachableSince != nil || m.HubUnreachableNotified {
		t.Errorf("outage not cleared: since=%v notified=%v", m.HubUnreachableSince, m.HubUnreachableNotified)
	}
}

// A laptop that was closed for a week has not been "unable to reach the hub"
// for a week when it wakes up.
func TestAgentConnected_RestartsTheOutageClock(t *testing.T) {
	fx := newFixture(t)
	ctx := context.Background()
	m := fx.member(t)
	since := time.Now().UTC().Add(-7 * 24 * time.Hour)
	m.HubUnreachableSince = &since
	if err := fx.repo.SaveMemberStatus(ctx, m); err != nil {
		t.Fatal(err)
	}

	fx.svc.AgentConnected(ctx, fx.laptop.ID)

	if n := fx.svc.NotifyHubUnreachable(ctx); n != 0 {
		t.Errorf("notified %d spokes right after a reconnection", n)
	}
	if len(fx.dispatch.sent[fx.laptop.ID.String()]) != 1 {
		t.Error("the agent was not sent its configuration on connect")
	}
}

func TestAgentSyncChanged(t *testing.T) {
	t.Run("a new identity restarts the bootstrap and tells the peers", func(t *testing.T) {
		fx := newFixture(t)
		ctx := context.Background()
		m := fx.member(t)
		m.Bootstrapped, m.AllowExisting = true, true
		if err := fx.repo.UpdateMember(ctx, m); err != nil {
			t.Fatal(err)
		}

		fx.svc.AgentSyncChanged(ctx, fx.laptop.ID, true)

		if m := fx.member(t); m.Bootstrapped || m.AllowExisting {
			t.Errorf("bootstrapped=%v allow_existing=%v after a new device ID, want both reset", m.Bootstrapped, m.AllowExisting)
		}
		if len(fx.dispatch.sent[fx.hub.ID.String()]) != 1 {
			t.Error("the hub was not sent the new device ID")
		}
		if len(fx.dispatch.sent[fx.laptop.ID.String()]) != 0 {
			t.Error("the agent itself was pushed: it gets its configuration when it opens its stream")
		}
	})

	t.Run("new hub addresses keep the bootstrap and reach the spokes", func(t *testing.T) {
		fx := newFixture(t)
		ctx := context.Background()
		m := fx.member(t)
		m.Bootstrapped = true
		if err := fx.repo.UpdateMember(ctx, m); err != nil {
			t.Fatal(err)
		}

		fx.svc.AgentSyncChanged(ctx, fx.hub.ID, false)

		if !fx.member(t).Bootstrapped {
			t.Error("a hub address change restarted a spoke's bootstrap")
		}
		for _, spoke := range []*db.Agent{fx.laptop, fx.pc} {
			if len(fx.dispatch.sent[spoke.ID.String()]) != 1 {
				t.Errorf("spoke %s was not sent the new hub addresses", spoke.Name)
			}
		}
	})
}

func TestAction(t *testing.T) {
	fx := newFixture(t)
	if err := fx.svc.Action(context.Background(), fx.laptop.ID, "arkeep-docs", syncapi.ActionRescan); err != nil {
		t.Fatal(err)
	}
	job := fx.dispatch.sent[fx.laptop.ID.String()][0]
	if job.Type != proto.JobType_JOB_TYPE_SYNC_ACTION || string(job.Payload) != `{"folder_id":"arkeep-docs","action":"rescan"}` {
		t.Errorf("assignment = %v %s", job.Type, job.Payload)
	}
}
