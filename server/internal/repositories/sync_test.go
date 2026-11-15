package repositories

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/arkeep-io/arkeep/server/internal/db"
	"github.com/arkeep-io/arkeep/shared/filesync"
)

// createSyncAgent inserts an online agent with file sync enabled.
func createSyncAgent(t *testing.T, repo AgentRepository, name string) *db.Agent {
	t.Helper()
	agent := &db.Agent{Name: name, Hostname: name, Status: "online", SyncDeviceID: "DEV-" + name}
	if err := repo.Create(context.Background(), agent); err != nil {
		t.Fatalf("Create agent: %v", err)
	}
	return agent
}

// createSyncGroup inserts a group with the given hub agent.
func createSyncGroup(t *testing.T, repo SyncRepository, name string, hubID uuid.UUID) *db.SyncGroup {
	t.Helper()
	group := &db.SyncGroup{Name: name, FolderID: "arkeep-" + name, Password: db.EncryptedString("secret"), IgnorePatterns: "[]"}
	hub := &db.SyncGroupMember{AgentID: hubID, Role: filesync.RoleHub, Mode: filesync.ModeSendReceive, Bootstrapped: true}
	if err := repo.CreateGroup(context.Background(), group, hub); err != nil {
		t.Fatalf("CreateGroup: %v", err)
	}
	return group
}

func addSpoke(t *testing.T, repo SyncRepository, groupID, agentID uuid.UUID, path string) *db.SyncGroupMember {
	t.Helper()
	m := &db.SyncGroupMember{GroupID: groupID, AgentID: agentID, Role: filesync.RoleSpoke, Path: path, Mode: filesync.ModeSendReceive, ConflictPaths: "[]"}
	if err := repo.CreateMember(context.Background(), m); err != nil {
		t.Fatalf("CreateMember: %v", err)
	}
	return m
}

// TestSyncRepository_MarkBootstrapped checks that recording a bootstrap never
// touches a member that was moved meanwhile, and writes nothing but the flag.
func TestSyncRepository_MarkBootstrapped(t *testing.T) {
	gdb := newTestDB(t)
	agents, repo := NewAgentRepository(gdb), NewSyncRepository(gdb)
	ctx := context.Background()
	group := createSyncGroup(t, repo, "docs", createSyncAgent(t, agents, "hub").ID)
	m := addSpoke(t, repo, group.ID, createSyncAgent(t, agents, "spoke").ID, "/data")

	// The admin moves the member after a report about /data was read.
	moved := *m
	moved.Path, moved.Mode = "/moved", filesync.ModeReceiveOnly
	if err := repo.UpdateMember(ctx, &moved); err != nil {
		t.Fatal(err)
	}
	if ok, err := repo.MarkBootstrapped(ctx, m.ID, "/data"); err != nil || ok {
		t.Fatalf("MarkBootstrapped for the old path = %v, %v; want false", ok, err)
	}
	got, _ := repo.GetMember(ctx, m.ID)
	if got.Bootstrapped || got.Path != "/moved" || got.Mode != filesync.ModeReceiveOnly {
		t.Errorf("member = %+v, want the moved settings untouched and not bootstrapped", got)
	}

	if ok, err := repo.MarkBootstrapped(ctx, m.ID, "/moved"); err != nil || !ok {
		t.Fatalf("MarkBootstrapped = %v, %v; want true", ok, err)
	}
	if ok, _ := repo.MarkBootstrapped(ctx, m.ID, "/moved"); ok {
		t.Error("marked twice")
	}
	got, _ = repo.GetMember(ctx, m.ID)
	if !got.Bootstrapped || got.Path != "/moved" || got.Mode != filesync.ModeReceiveOnly {
		t.Errorf("member = %+v", got)
	}
}

// TestSyncRepository_GroupLifecycle covers create, get, update, list and
// delete of a group, the hub member created with it, and the members deleted
// with it.
func TestSyncRepository_GroupLifecycle(t *testing.T) {
	gdb := newTestDB(t)
	agents, repo := NewAgentRepository(gdb), NewSyncRepository(gdb)
	ctx := context.Background()
	hub := createSyncAgent(t, agents, "hub")
	spoke := createSyncAgent(t, agents, "spoke")

	group := createSyncGroup(t, repo, "docs", hub.ID)
	addSpoke(t, repo, group.ID, spoke.ID, "/data")
	createSyncGroup(t, repo, "Alpha", hub.ID)

	got, err := repo.GetGroup(ctx, group.ID)
	if err != nil {
		t.Fatalf("GetGroup: %v", err)
	}
	if string(got.Password) != "secret" || got.FolderID != "arkeep-docs" {
		t.Errorf("GetGroup = %+v, want the stored folder ID and password", got)
	}

	got.Name, got.Paused, got.VersioningDays = "renamed", true, 7
	got.FolderID, got.Password = "changed", db.EncryptedString("changed")
	if err := repo.UpdateGroup(ctx, got); err != nil {
		t.Fatalf("UpdateGroup: %v", err)
	}
	got, _ = repo.GetGroup(ctx, group.ID)
	if got.Name != "renamed" || !got.Paused || got.VersioningDays != 7 {
		t.Errorf("after UpdateGroup = %+v, want the new settings", got)
	}
	if got.FolderID != "arkeep-docs" || string(got.Password) != "secret" {
		t.Errorf("UpdateGroup changed the folder ID or password: %+v", got)
	}

	list, total, err := repo.ListGroups(ctx, ListOptions{Limit: 10})
	if err != nil {
		t.Fatalf("ListGroups: %v", err)
	}
	if total != 2 || len(list) != 2 || list[0].Name != "Alpha" {
		t.Errorf("ListGroups = %d %+v, want 2 groups by name", total, list)
	}

	if err := repo.DeleteGroup(ctx, group.ID); err != nil {
		t.Fatalf("DeleteGroup: %v", err)
	}
	if _, err := repo.GetGroup(ctx, group.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("GetGroup after delete: err = %v, want ErrNotFound", err)
	}
	if members, _ := repo.ListMembersByAgent(ctx, spoke.ID); len(members) != 0 {
		t.Errorf("members of the deleted group = %+v, want none", members)
	}
	if err := repo.DeleteGroup(ctx, group.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("DeleteGroup twice: err = %v, want ErrNotFound", err)
	}
}

// TestSyncRepository_NotFound checks that every method addressing a missing
// row returns ErrNotFound.
func TestSyncRepository_NotFound(t *testing.T) {
	repo := NewSyncRepository(newTestDB(t))
	ctx := context.Background()
	missing := uuid.New()
	tests := map[string]error{
		"GetGroup":         func() error { _, err := repo.GetGroup(ctx, missing); return err }(),
		"UpdateGroup":      repo.UpdateGroup(ctx, &db.SyncGroup{Base: db.Base{ID: missing}}),
		"GetMember":        func() error { _, err := repo.GetMember(ctx, missing); return err }(),
		"UpdateMember":     repo.UpdateMember(ctx, &db.SyncGroupMember{Base: db.Base{ID: missing}, Mode: filesync.ModeSendOnly}),
		"DeleteMember":     repo.DeleteMember(ctx, missing),
		"SaveMemberStatus": repo.SaveMemberStatus(ctx, &db.SyncGroupMember{Base: db.Base{ID: missing}}),
	}
	for name, err := range tests {
		if !errors.Is(err, ErrNotFound) {
			t.Errorf("%s: err = %v, want ErrNotFound", name, err)
		}
	}
}

// TestSyncRepository_CreateMemberConflict checks that the unique constraints
// surface as ErrConflict: an agent joins a group once, a group has one hub.
func TestSyncRepository_CreateMemberConflict(t *testing.T) {
	gdb := newTestDB(t)
	agents, repo := NewAgentRepository(gdb), NewSyncRepository(gdb)
	ctx := context.Background()
	hub := createSyncAgent(t, agents, "hub")
	spoke := createSyncAgent(t, agents, "spoke")
	other := createSyncAgent(t, agents, "other")
	group := createSyncGroup(t, repo, "docs", hub.ID)
	addSpoke(t, repo, group.ID, spoke.ID, "/data")

	tests := map[string]*db.SyncGroupMember{
		"same agent twice": {GroupID: group.ID, AgentID: spoke.ID, Role: filesync.RoleSpoke, Path: "/other", Mode: filesync.ModeSendReceive},
		"second hub":       {GroupID: group.ID, AgentID: other.ID, Role: filesync.RoleHub, Mode: filesync.ModeSendReceive},
	}
	for name, m := range tests {
		if err := repo.CreateMember(ctx, m); !errors.Is(err, ErrConflict) {
			t.Errorf("%s: err = %v, want ErrConflict", name, err)
		}
	}
}

// TestSyncRepository_SettingsAndStatusDoNotClobber checks that UpdateMember
// and SaveMemberStatus each write only their own columns: a settings update
// made from a copy read before a status report keeps the report, and the
// other way around.
func TestSyncRepository_SettingsAndStatusDoNotClobber(t *testing.T) {
	gdb := newTestDB(t)
	agents, repo := NewAgentRepository(gdb), NewSyncRepository(gdb)
	ctx := context.Background()
	hub := createSyncAgent(t, agents, "hub")
	spoke := createSyncAgent(t, agents, "spoke")
	group := createSyncGroup(t, repo, "docs", hub.ID)
	member := addSpoke(t, repo, group.ID, spoke.ID, "/data")

	// Both copies are read before either write.
	settings, _ := repo.GetMember(ctx, member.ID)
	status, _ := repo.GetMember(ctx, member.ID)

	now := time.Now().UTC().Truncate(time.Second)
	status.State, status.Error, status.NeedItems, status.NeedBytes, status.GlobalBytes = filesync.StateSyncing, "boom", 3, 300, 900
	status.Conflicts, status.ConflictPaths, status.HubConnected = 1, `["a.txt"]`, true
	status.StatusAt, status.LastSyncedAt, status.HubUnreachableSince, status.HubUnreachableNotified = &now, &now, &now, true
	status.Path, status.Bootstrapped = "/status-copy", true // must not be written
	if err := repo.SaveMemberStatus(ctx, status); err != nil {
		t.Fatalf("SaveMemberStatus: %v", err)
	}

	settings.Path, settings.Mode, settings.AllowExisting = "/new", filesync.ModeReceiveOnly, true
	if err := repo.UpdateMember(ctx, settings); err != nil {
		t.Fatalf("UpdateMember: %v", err)
	}

	got, err := repo.GetMember(ctx, member.ID)
	if err != nil {
		t.Fatalf("GetMember: %v", err)
	}
	if got.Path != "/new" || got.Mode != filesync.ModeReceiveOnly || !got.AllowExisting || got.Bootstrapped {
		t.Errorf("settings = path %q mode %q allow %v bootstrapped %v, want the UpdateMember values", got.Path, got.Mode, got.AllowExisting, got.Bootstrapped)
	}
	if got.State != filesync.StateSyncing || got.Error != "boom" || got.NeedItems != 3 || got.NeedBytes != 300 ||
		got.GlobalBytes != 900 || got.Conflicts != 1 || got.ConflictPaths != `["a.txt"]` || !got.HubConnected ||
		got.StatusAt == nil || got.LastSyncedAt == nil || got.HubUnreachableSince == nil || !got.HubUnreachableNotified {
		t.Errorf("status = %+v, want the SaveMemberStatus values kept", got)
	}

	// A status report sent from a copy read before the settings update keeps them.
	status.State = filesync.StateIdle
	if err := repo.SaveMemberStatus(ctx, status); err != nil {
		t.Fatalf("SaveMemberStatus: %v", err)
	}
	got, _ = repo.GetMember(ctx, member.ID)
	if got.State != filesync.StateIdle || got.Path != "/new" || got.Mode != filesync.ModeReceiveOnly {
		t.Errorf("after the second report = state %q path %q mode %q, want idle and the settings kept", got.State, got.Path, got.Mode)
	}

	// And UpdateGroup leaves the members alone.
	if err := repo.UpdateGroup(ctx, &db.SyncGroup{Base: db.Base{ID: group.ID}, Name: "renamed", IgnorePatterns: "[]"}); err != nil {
		t.Fatalf("UpdateGroup: %v", err)
	}
	if got, _ := repo.GetMember(ctx, member.ID); got.Path != "/new" {
		t.Errorf("UpdateGroup changed a member: %+v", got)
	}
}

// TestSyncRepository_ListMembers checks the join with the agents and the
// order: the hub of each group first, then its spokes by agent name.
func TestSyncRepository_ListMembers(t *testing.T) {
	gdb := newTestDB(t)
	agents, repo := NewAgentRepository(gdb), NewSyncRepository(gdb)
	ctx := context.Background()
	hub := createSyncAgent(t, agents, "zz-hub")
	hub.SyncHubAddresses = "tcp://hub:22000"
	if err := agents.Update(ctx, hub); err != nil {
		t.Fatalf("Update agent: %v", err)
	}
	bravo := createSyncAgent(t, agents, "Bravo")
	alpha := createSyncAgent(t, agents, "alpha")
	g1 := createSyncGroup(t, repo, "one", hub.ID)
	g2 := createSyncGroup(t, repo, "two", hub.ID)
	addSpoke(t, repo, g1.ID, bravo.ID, "/b")
	addSpoke(t, repo, g1.ID, alpha.ID, "/a")
	addSpoke(t, repo, g2.ID, alpha.ID, "/a2")

	if got, err := repo.ListMembers(ctx); err != nil || got == nil || len(got) != 0 {
		t.Errorf("ListMembers() = %v, %v, want an empty slice", got, err)
	}

	got, err := repo.ListMembers(ctx, g1.ID)
	if err != nil {
		t.Fatalf("ListMembers: %v", err)
	}
	var names []string
	for _, m := range got {
		names = append(names, m.AgentName)
	}
	if len(names) != 3 || names[0] != "zz-hub" || names[1] != "alpha" || names[2] != "Bravo" {
		t.Fatalf("ListMembers order = %v, want [zz-hub alpha Bravo]", names)
	}
	if got[0].AgentStatus != "online" || got[0].AgentDeviceID != "DEV-zz-hub" || got[0].AgentHubAddresses != "tcp://hub:22000" || got[0].Role != filesync.RoleHub {
		t.Errorf("hub member = %+v, want the agent fields joined", got[0])
	}
	if got[1].Path != "/a" || got[1].GroupID != g1.ID || got[1].ID == (uuid.UUID{}) {
		t.Errorf("spoke member = %+v, want its own columns", got[1])
	}

	both, err := repo.ListMembers(ctx, g1.ID, g2.ID)
	if err != nil || len(both) != 5 {
		t.Errorf("ListMembers(two groups) = %d members, %v, want 5", len(both), err)
	}

	byAgent, err := repo.ListMembersByAgent(ctx, alpha.ID)
	if err != nil || len(byAgent) != 2 {
		t.Errorf("ListMembersByAgent = %+v, %v, want 2 memberships", byAgent, err)
	}
}

// TestSyncRepository_ListHubUnreachable checks the candidate query of the
// hub-unreachable notification: online spokes, unreachable since before the
// cutoff, not yet notified.
func TestSyncRepository_ListHubUnreachable(t *testing.T) {
	gdb := newTestDB(t)
	agents, repo := NewAgentRepository(gdb), NewSyncRepository(gdb)
	ctx := context.Background()
	cutoff := time.Now().UTC()
	old, recent := cutoff.Add(-time.Hour), cutoff.Add(time.Minute)

	hub := createSyncAgent(t, agents, "hub")
	group := createSyncGroup(t, repo, "docs", hub.ID)
	tests := []struct {
		name     string
		online   bool
		since    *time.Time
		notified bool
		want     bool
	}{
		{"due", true, &old, false, true},
		{"recent", true, &recent, false, false},
		{"notified", true, &old, true, false},
		{"reachable", true, nil, false, false},
		{"offline", false, &old, false, false},
	}
	var wantID uuid.UUID
	for _, tt := range tests {
		agent := createSyncAgent(t, agents, tt.name)
		if !tt.online {
			if err := agents.UpdateStatus(ctx, agent.ID, "offline", cutoff); err != nil {
				t.Fatalf("UpdateStatus: %v", err)
			}
		}
		m := addSpoke(t, repo, group.ID, agent.ID, "/"+tt.name)
		m.HubUnreachableSince, m.HubUnreachableNotified = tt.since, tt.notified
		if err := repo.SaveMemberStatus(ctx, m); err != nil {
			t.Fatalf("SaveMemberStatus: %v", err)
		}
		if tt.want {
			wantID = m.ID
		}
	}
	// The hub itself is never a candidate.
	members, _ := repo.ListMembers(ctx, group.ID)
	members[0].HubUnreachableSince = &old
	if err := repo.SaveMemberStatus(ctx, &members[0].SyncGroupMember); err != nil {
		t.Fatalf("SaveMemberStatus hub: %v", err)
	}

	got, err := repo.ListHubUnreachable(ctx, cutoff)
	if err != nil {
		t.Fatalf("ListHubUnreachable: %v", err)
	}
	if len(got) != 1 || got[0].ID != wantID || got[0].AgentName != "due" {
		t.Errorf("ListHubUnreachable = %+v, want only the due spoke", got)
	}
}
