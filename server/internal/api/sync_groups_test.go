package api

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/arkeep-io/arkeep/server/internal/agentmanager"
	"github.com/arkeep-io/arkeep/server/internal/db"
	"github.com/arkeep-io/arkeep/server/internal/repositories"
	"github.com/arkeep-io/arkeep/shared/filesync"
)

// syncAction records one SyncService.Action call.
type syncAction struct {
	agentID          uuid.UUID
	folderID, action string
}

// fakeSyncService is a test double for SyncService: it records every push and
// action, and fails actions with actionErr.
type fakeSyncService struct {
	mu        sync.Mutex
	pushes    [][]uuid.UUID
	actions   []syncAction
	actionErr error
}

func (f *fakeSyncService) PushAgents(_ context.Context, agentIDs ...uuid.UUID) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pushes = append(f.pushes, agentIDs)
}

func (f *fakeSyncService) Action(_ context.Context, agentID uuid.UUID, folderID, action string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.actions = append(f.actions, syncAction{agentID, folderID, action})
	return f.actionErr
}

// takeActions returns the recorded actions and forgets them.
func (f *fakeSyncService) takeActions() []syncAction {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.actions
	f.actions = nil
	return out
}

// lastPush returns the agents of the last push, sorted, and forgets every push.
func (f *fakeSyncService) lastPush(t *testing.T) []uuid.UUID {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.pushes) == 0 {
		t.Fatal("no agent was pushed its sync configuration")
	}
	ids := slices.Clone(f.pushes[len(f.pushes)-1])
	f.pushes = nil
	slices.SortFunc(ids, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
	return ids
}

// assertPushed fails unless the last push went to exactly want.
func assertPushed(t *testing.T, e *testEnv, want ...uuid.UUID) {
	t.Helper()
	got := e.sync.lastPush(t)
	slices.SortFunc(want, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
	if !slices.Equal(got, want) {
		t.Errorf("pushed to %v, want %v", got, want)
	}
}

// createSyncAgent inserts an agent with file sync enabled; hub also gives it
// a hub address.
func createSyncAgent(t *testing.T, deps *testDeps, name string, hub bool) *db.Agent {
	t.Helper()
	a := &db.Agent{Name: name, Status: "online", SyncDeviceID: "DEVICE-" + name, SyncVersion: "v2.0.0"}
	if hub {
		a.SyncHubAddresses = "tcp://" + name + ":22000"
	}
	if err := deps.agents.Create(context.Background(), a); err != nil {
		t.Fatalf("createSyncAgent: %v", err)
	}
	return a
}

// createSyncGroupAPI creates a group through the API and returns it.
func createSyncGroupAPI(t *testing.T, e *testEnv, token, name string, hubID uuid.UUID) syncGroupResponse {
	t.Helper()
	resp := e.post(t, "/api/v1/sync-groups", token, map[string]any{
		"name": name, "hub_agent_id": hubID, "ignore_patterns": []string{"node_modules"}, "versioning_days": 7,
	})
	if resp.StatusCode != http.StatusCreated {
		assertStatus(t, resp, http.StatusCreated)
		t.FailNow()
	}
	var g syncGroupResponse
	decodeData(t, resp, &g)
	return g
}

// addSpokeAPI adds a spoke through the API and returns the group.
func addSpokeAPI(t *testing.T, e *testEnv, token string, groupID string, body map[string]any) syncGroupResponse {
	t.Helper()
	resp := e.post(t, "/api/v1/sync-groups/"+groupID+"/members", token, body)
	if resp.StatusCode != http.StatusCreated {
		assertStatus(t, resp, http.StatusCreated)
		t.FailNow()
	}
	var g syncGroupResponse
	decodeData(t, resp, &g)
	return g
}

// readBody returns the raw response body.
func readBody(t *testing.T, resp *http.Response) string {
	t.Helper()
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	return string(b)
}

func TestSyncGroupHandler_Create(t *testing.T) {
	t.Run("creates a group with its hub and never returns the password", func(t *testing.T) {
		e := newTestEnv(t)
		hub := createSyncAgent(t, e.deps, "hub", true)

		resp := e.post(t, "/api/v1/sync-groups", e.adminToken(t), map[string]any{
			"name": "  Documents  ", "hub_agent_id": hub.ID, "ignore_patterns": []string{"node_modules", "*.tmp"},
		})
		assertStatus(t, resp, http.StatusCreated)
		body := readBody(t, resp)

		groups, _, err := e.deps.syncs.ListGroups(context.Background(), repositories.ListOptions{Limit: 10})
		if err != nil || len(groups) != 1 {
			t.Fatalf("groups = %+v, %v, want one", groups, err)
		}
		g := groups[0]
		if !regexp.MustCompile(`^arkeep-[0-9a-f]{16}$`).MatchString(g.FolderID) {
			t.Errorf("folder_id = %q, want arkeep- and 16 hex characters", g.FolderID)
		}
		if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(string(g.Password)) {
			t.Errorf("password = %q, want 32 random bytes hex encoded", g.Password)
		}
		if strings.Contains(body, string(g.Password)) || strings.Contains(body, "password") {
			t.Errorf("response exposes the password: %s", body)
		}
		if g.Name != "Documents" || g.IgnorePatterns != `["node_modules","*.tmp"]` {
			t.Errorf("stored group = %+v, want the trimmed name and the patterns", g)
		}

		members, _ := e.deps.syncs.ListMembers(context.Background(), g.ID)
		if len(members) != 1 || members[0].AgentID != hub.ID || members[0].Role != filesync.RoleHub ||
			!members[0].Bootstrapped || members[0].Path != "" || members[0].Mode != filesync.ModeSendReceive {
			t.Errorf("members = %+v, want only the bootstrapped hub", members)
		}
		assertPushed(t, e, hub.ID)
	})

	t.Run("validates the request", func(t *testing.T) {
		e := newTestEnv(t)
		hub := createSyncAgent(t, e.deps, "hub", true)
		noAddr := createSyncAgent(t, e.deps, "spoke", false)
		plain := createDBAgent(t, e.deps, "plain")
		admin := e.adminToken(t)

		tests := []struct {
			name string
			body map[string]any
			want string
		}{
			{"empty name", map[string]any{"name": "  ", "hub_agent_id": hub.ID}, "name"},
			{"long name", map[string]any{"name": strings.Repeat("n", 101), "hub_agent_id": hub.ID}, "name"},
			{"bad ignore pattern", map[string]any{"name": "g", "hub_agent_id": hub.ID, "ignore_patterns": []string{"#include x"}}, "#include"},
			{"negative versioning", map[string]any{"name": "g", "hub_agent_id": hub.ID, "versioning_days": -1}, "versioning_days"},
			{"too much versioning", map[string]any{"name": "g", "hub_agent_id": hub.ID, "versioning_days": filesync.MaxVersioningDays + 1}, "versioning_days"},
			{"unknown hub", map[string]any{"name": "g", "hub_agent_id": uuid.New()}, "not found"},
			{"hub without address", map[string]any{"name": "g", "hub_agent_id": noAddr.ID}, "ARKEEP_SYNC_HUB_ADDR"},
			{"hub without sync", map[string]any{"name": "g", "hub_agent_id": plain.ID}, "ARKEEP_SYNC_ENABLED"},
		}
		for _, tt := range tests {
			t.Run(tt.name, func(t *testing.T) {
				resp := e.post(t, "/api/v1/sync-groups", admin, tt.body)
				if resp.StatusCode != http.StatusUnprocessableEntity {
					assertStatus(t, resp, http.StatusUnprocessableEntity)
					return
				}
				if body := readBody(t, resp); !strings.Contains(body, tt.want) {
					t.Errorf("body = %s, want it to mention %q", body, tt.want)
				}
			})
		}
		if groups, _, _ := e.deps.syncs.ListGroups(context.Background(), repositories.ListOptions{Limit: 10}); len(groups) != 0 {
			t.Errorf("groups = %+v, want none created", groups)
		}
	})
}

func TestSyncGroupHandler_Read(t *testing.T) {
	e := newTestEnv(t)
	admin, user := e.adminToken(t), e.userToken(t)
	hub := createSyncAgent(t, e.deps, "hub", true)
	spoke := createSyncAgent(t, e.deps, "spoke", false)
	docs := createSyncGroupAPI(t, e, admin, "docs", hub.ID)
	addSpokeAPI(t, e, admin, docs.ID, map[string]any{"agent_id": spoke.ID, "path": "/data/docs"})
	createSyncGroupAPI(t, e, admin, "Alpha", hub.ID)

	t.Run("lists every group with its members, hub first", func(t *testing.T) {
		resp := e.get(t, "/api/v1/sync-groups", user)
		assertStatus(t, resp, http.StatusOK)
		var list listSyncGroupsResponse
		decodeData(t, resp, &list)
		if list.Total != 2 || len(list.Items) != 2 || list.Items[0].Name != "Alpha" {
			t.Fatalf("list = %+v, want Alpha and docs", list)
		}
		d := list.Items[1]
		if len(d.Members) != 2 || d.Members[0].Role != filesync.RoleHub || d.Members[1].AgentName != "spoke" {
			t.Errorf("docs members = %+v, want the hub then the spoke", d.Members)
		}
		if len(list.Items[0].Members) != 1 || d.IgnorePatterns[0] != "node_modules" || d.VersioningDays != 7 {
			t.Errorf("list items = %+v, want each group's own members and settings", list.Items)
		}
	})

	t.Run("filters by agent", func(t *testing.T) {
		resp := e.get(t, "/api/v1/sync-groups?agent_id="+spoke.ID.String(), user)
		assertStatus(t, resp, http.StatusOK)
		var list listSyncGroupsResponse
		decodeData(t, resp, &list)
		if list.Total != 1 || len(list.Items) != 1 || list.Items[0].ID != docs.ID {
			t.Errorf("list = %+v, want only docs", list)
		}
		assertStatus(t, e.get(t, "/api/v1/sync-groups?agent_id=nope", user), http.StatusBadRequest)
	})

	t.Run("gets one group", func(t *testing.T) {
		resp := e.get(t, "/api/v1/sync-groups/"+docs.ID, user)
		assertStatus(t, resp, http.StatusOK)
		body := readBody(t, resp)
		for _, want := range []string{`"conflict_paths":[]`, `"status_at":null`, `"members":[`, `"folder_id":"arkeep-`} {
			if !strings.Contains(body, want) {
				t.Errorf("body = %s, want %s", body, want)
			}
		}
		assertStatus(t, e.get(t, "/api/v1/sync-groups/"+uuid.NewString(), user), http.StatusNotFound)
		assertStatus(t, e.get(t, "/api/v1/sync-groups", ""), http.StatusUnauthorized)
	})
}

func TestSyncGroupHandler_Update(t *testing.T) {
	e := newTestEnv(t)
	admin := e.adminToken(t)
	hub := createSyncAgent(t, e.deps, "hub", true)
	spoke := createSyncAgent(t, e.deps, "spoke", false)
	g := createSyncGroupAPI(t, e, admin, "docs", hub.ID)
	addSpokeAPI(t, e, admin, g.ID, map[string]any{"agent_id": spoke.ID, "path": "/data"})

	resp := e.patch(t, "/api/v1/sync-groups/"+g.ID, admin, map[string]any{"name": "renamed", "paused": true, "ignore_patterns": []string{}})
	assertStatus(t, resp, http.StatusOK)
	var got syncGroupResponse
	decodeData(t, resp, &got)
	if got.Name != "renamed" || !got.Paused || len(got.IgnorePatterns) != 0 || got.IgnorePatterns == nil || got.VersioningDays != 7 || got.FolderID != g.FolderID {
		t.Errorf("updated group = %+v, want the new settings and the rest kept", got)
	}
	assertPushed(t, e, hub.ID, spoke.ID)

	for name, body := range map[string]map[string]any{
		"empty name":          {"name": ""},
		"bad pattern":         {"ignore_patterns": []string{"a\nb"}},
		"too much versioning": {"versioning_days": filesync.MaxVersioningDays + 1},
	} {
		t.Run(name, func(t *testing.T) {
			assertStatus(t, e.patch(t, "/api/v1/sync-groups/"+g.ID, admin, body), http.StatusUnprocessableEntity)
		})
	}
	assertStatus(t, e.patch(t, "/api/v1/sync-groups/"+uuid.NewString(), admin, map[string]any{"paused": false}), http.StatusNotFound)
}

func TestSyncGroupHandler_Delete(t *testing.T) {
	e := newTestEnv(t)
	admin := e.adminToken(t)
	hub := createSyncAgent(t, e.deps, "hub", true)
	spoke := createSyncAgent(t, e.deps, "spoke", false)
	g := createSyncGroupAPI(t, e, admin, "docs", hub.ID)
	addSpokeAPI(t, e, admin, g.ID, map[string]any{"agent_id": spoke.ID, "path": "/data"})

	assertStatus(t, e.del(t, "/api/v1/sync-groups/"+g.ID, admin), http.StatusNoContent)
	assertPushed(t, e, hub.ID, spoke.ID)
	assertStatus(t, e.get(t, "/api/v1/sync-groups/"+g.ID, admin), http.StatusNotFound)
	assertStatus(t, e.del(t, "/api/v1/sync-groups/"+g.ID, admin), http.StatusNotFound)
}

func TestSyncGroupHandler_AddMember(t *testing.T) {
	e := newTestEnv(t)
	admin := e.adminToken(t)
	hub := createSyncAgent(t, e.deps, "hub", true)
	spoke := createSyncAgent(t, e.deps, "spoke", false)
	other := createSyncAgent(t, e.deps, "other", false)
	plain := createDBAgent(t, e.deps, "plain")
	g := createSyncGroupAPI(t, e, admin, "docs", hub.ID)
	second := createSyncGroupAPI(t, e, admin, "second", hub.ID)
	e.sync.lastPush(t)

	got := addSpokeAPI(t, e, admin, g.ID, map[string]any{"agent_id": spoke.ID, "path": "/data/docs"})
	if len(got.Members) != 2 {
		t.Fatalf("members = %+v, want the hub and the spoke", got.Members)
	}
	m := got.Members[1]
	if m.AgentID != spoke.ID.String() || m.Role != filesync.RoleSpoke || m.Mode != filesync.ModeSendReceive ||
		m.Bootstrapped || m.AllowExisting || m.Path != "/data/docs" || m.AgentStatus != "online" {
		t.Errorf("new member = %+v, want a spoke in sendreceive, not bootstrapped", m)
	}
	assertPushed(t, e, hub.ID, spoke.ID)

	addSpokeAPI(t, e, admin, g.ID, map[string]any{"agent_id": other.ID, "path": `C:\Users\me\docs`, "mode": filesync.ModeReceiveOnly, "allow_existing": true})
	assertPushed(t, e, hub.ID, spoke.ID, other.ID)

	tests := []struct {
		name   string
		group  string
		body   map[string]any
		status int
	}{
		{"agent without sync", g.ID, map[string]any{"agent_id": plain.ID, "path": "/data"}, http.StatusUnprocessableEntity},
		{"unknown agent", g.ID, map[string]any{"agent_id": uuid.New(), "path": "/data"}, http.StatusUnprocessableEntity},
		{"relative path", g.ID, map[string]any{"agent_id": plain.ID, "path": "data"}, http.StatusUnprocessableEntity},
		{"missing path", second.ID, map[string]any{"agent_id": spoke.ID}, http.StatusUnprocessableEntity},
		{"dot-dot path", second.ID, map[string]any{"agent_id": spoke.ID, "path": "/data/../etc"}, http.StatusUnprocessableEntity},
		{"bad mode", second.ID, map[string]any{"agent_id": spoke.ID, "path": "/x", "mode": "mirror"}, http.StatusUnprocessableEntity},
		{"hub as spoke", g.ID, map[string]any{"agent_id": hub.ID, "path": "/data"}, http.StatusConflict},
		{"member twice", g.ID, map[string]any{"agent_id": spoke.ID, "path": "/elsewhere"}, http.StatusConflict},
		{"same path in another group", second.ID, map[string]any{"agent_id": spoke.ID, "path": "/data/docs"}, http.StatusConflict},
		{"same path spelled differently", second.ID, map[string]any{"agent_id": spoke.ID, "path": "/data/docs/."}, http.StatusConflict},
		{"directory inside a path of another group", second.ID, map[string]any{"agent_id": spoke.ID, "path": "/data/docs/sub"}, http.StatusConflict},
		{"directory around a path of another group", second.ID, map[string]any{"agent_id": spoke.ID, "path": "/data"}, http.StatusConflict},
		{"unknown group", uuid.NewString(), map[string]any{"agent_id": spoke.ID, "path": "/x"}, http.StatusNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertStatus(t, e.post(t, "/api/v1/sync-groups/"+tt.group+"/members", admin, tt.body), tt.status)
		})
	}

	// The same agent may join another group with another path.
	addSpokeAPI(t, e, admin, second.ID, map[string]any{"agent_id": spoke.ID, "path": "/data/other"})
}

func TestSyncGroupHandler_UpdateMember(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	admin := e.adminToken(t)
	hub := createSyncAgent(t, e.deps, "hub", true)
	spoke := createSyncAgent(t, e.deps, "spoke", false)
	g := createSyncGroupAPI(t, e, admin, "docs", hub.ID)
	other := createSyncGroupAPI(t, e, admin, "other", hub.ID)
	got := addSpokeAPI(t, e, admin, g.ID, map[string]any{"agent_id": spoke.ID, "path": "/data", "allow_existing": true})
	hubMember, spokeMember := got.Members[0], got.Members[1]
	memberURL := "/api/v1/sync-groups/" + g.ID + "/members/" + spokeMember.ID
	addSpokeAPI(t, e, admin, other.ID, map[string]any{"agent_id": spoke.ID, "path": "/taken"})

	setBootstrapped := func() {
		t.Helper()
		m, err := e.deps.syncs.GetMember(ctx, uuid.MustParse(spokeMember.ID))
		if err != nil {
			t.Fatalf("GetMember: %v", err)
		}
		m.Bootstrapped = true
		if err := e.deps.syncs.UpdateMember(ctx, m); err != nil {
			t.Fatalf("UpdateMember: %v", err)
		}
	}
	update := func(body map[string]any) syncMemberResponse {
		t.Helper()
		resp := e.patch(t, memberURL, admin, body)
		assertStatus(t, resp, http.StatusOK)
		var g syncGroupResponse
		decodeData(t, resp, &g)
		return g.Members[1]
	}

	setBootstrapped()
	if m := update(map[string]any{"mode": filesync.ModeSendOnly}); m.Mode != filesync.ModeSendOnly || !m.Bootstrapped || !m.AllowExisting {
		t.Errorf("after a mode change = %+v, want bootstrapped and allow_existing kept", m)
	}
	assertPushed(t, e, hub.ID, spoke.ID)
	if m := update(map[string]any{"allow_existing": false}); m.AllowExisting || !m.Bootstrapped {
		t.Errorf("after allow_existing=false = %+v, want bootstrapped kept", m)
	}
	if m := update(map[string]any{"path": "/new"}); m.Path != "/new" || m.Bootstrapped || m.AllowExisting {
		t.Errorf("after a path change = %+v, want bootstrapped and allow_existing reset", m)
	}
	setBootstrapped()
	if m := update(map[string]any{"path": "/newer", "allow_existing": true}); m.Path != "/newer" || m.Bootstrapped || !m.AllowExisting {
		t.Errorf("after a path change with allow_existing = %+v, want bootstrapped reset and allow_existing set", m)
	}

	tests := []struct {
		name   string
		url    string
		body   map[string]any
		status int
	}{
		{"hub", "/api/v1/sync-groups/" + g.ID + "/members/" + hubMember.ID, map[string]any{"mode": filesync.ModeSendOnly}, http.StatusUnprocessableEntity},
		{"bad path", memberURL, map[string]any{"path": "relative"}, http.StatusUnprocessableEntity},
		{"bad mode", memberURL, map[string]any{"mode": "mirror"}, http.StatusUnprocessableEntity},
		{"path of another group", memberURL, map[string]any{"path": "/taken"}, http.StatusConflict},
		{"member of another group", "/api/v1/sync-groups/" + other.ID + "/members/" + spokeMember.ID, map[string]any{"mode": filesync.ModeSendOnly}, http.StatusNotFound},
		{"unknown member", "/api/v1/sync-groups/" + g.ID + "/members/" + uuid.NewString(), map[string]any{}, http.StatusNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertStatus(t, e.patch(t, tt.url, admin, tt.body), tt.status)
		})
	}
}

func TestSyncGroupHandler_RemoveMember(t *testing.T) {
	e := newTestEnv(t)
	admin := e.adminToken(t)
	hub := createSyncAgent(t, e.deps, "hub", true)
	spoke := createSyncAgent(t, e.deps, "spoke", false)
	other := createSyncAgent(t, e.deps, "other", false)
	g := createSyncGroupAPI(t, e, admin, "docs", hub.ID)
	addSpokeAPI(t, e, admin, g.ID, map[string]any{"agent_id": other.ID, "path": "/o"})
	got := addSpokeAPI(t, e, admin, g.ID, map[string]any{"agent_id": spoke.ID, "path": "/s"})
	base := "/api/v1/sync-groups/" + g.ID + "/members/"

	assertStatus(t, e.del(t, base+got.Members[0].ID, admin), http.StatusConflict)

	var spokeMemberID string
	for _, m := range got.Members {
		if m.AgentID == spoke.ID.String() {
			spokeMemberID = m.ID
		}
	}
	assertStatus(t, e.del(t, base+spokeMemberID, admin), http.StatusNoContent)
	// The removed spoke is pushed too, so it drops the folder.
	assertPushed(t, e, hub.ID, spoke.ID, other.ID)
	assertStatus(t, e.del(t, base+spokeMemberID, admin), http.StatusNotFound)
}

func TestSyncGroupHandler_Actions(t *testing.T) {
	e := newTestEnv(t)
	admin := e.adminToken(t)
	hub := createSyncAgent(t, e.deps, "hub", true)
	spoke := createSyncAgent(t, e.deps, "spoke", false)
	ro := createSyncAgent(t, e.deps, "ro", false)
	g := createSyncGroupAPI(t, e, admin, "docs", hub.ID)
	addSpokeAPI(t, e, admin, g.ID, map[string]any{"agent_id": spoke.ID, "path": "/s"})
	got := addSpokeAPI(t, e, admin, g.ID, map[string]any{"agent_id": ro.ID, "path": "/r", "mode": filesync.ModeReceiveOnly})
	ids := map[string]string{}
	for _, m := range got.Members {
		ids[m.AgentName] = m.ID
	}
	url := func(agent, action string) string {
		return "/api/v1/sync-groups/" + g.ID + "/members/" + ids[agent] + "/" + action
	}

	tests := []struct {
		name   string
		url    string
		status int
		want   *syncAction
	}{
		{"rescan a spoke", url("spoke", "rescan"), http.StatusNoContent, &syncAction{spoke.ID, g.FolderID, filesync.ActionRescan}},
		{"rescan the hub", url("hub", "rescan"), http.StatusUnprocessableEntity, nil},
		{"revert a receive-only spoke", url("ro", "revert"), http.StatusNoContent, &syncAction{ro.ID, g.FolderID, filesync.ActionRevert}},
		{"revert a sendreceive spoke", url("spoke", "revert"), http.StatusUnprocessableEntity, nil},
		{"revert the hub", url("hub", "revert"), http.StatusUnprocessableEntity, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertStatus(t, e.post(t, tt.url, admin, nil), tt.status)
			actions := e.sync.takeActions()
			switch {
			case tt.want == nil && len(actions) != 0:
				t.Errorf("actions = %+v, want none", actions)
			case tt.want != nil && (len(actions) != 1 || actions[0] != *tt.want):
				t.Errorf("actions = %+v, want %+v", actions, *tt.want)
			}
		})
	}

	t.Run("agent not connected", func(t *testing.T) {
		e.sync.mu.Lock()
		e.sync.actionErr = agentmanager.ErrAgentNotConnected
		e.sync.mu.Unlock()
		resp := e.post(t, url("spoke", "rescan"), admin, nil)
		if resp.StatusCode != http.StatusConflict {
			assertStatus(t, resp, http.StatusConflict)
			return
		}
		if body := readBody(t, resp); !strings.Contains(body, "agent is not connected") {
			t.Errorf("body = %s, want agent is not connected", body)
		}
	})
}

// TestSyncGroupHandler_StatusRoundTrip checks that the status an agent
// reports (SaveMemberStatus) reaches the API response, field by field.
func TestSyncGroupHandler_StatusRoundTrip(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	admin := e.adminToken(t)
	hub := createSyncAgent(t, e.deps, "hub", true)
	spoke := createSyncAgent(t, e.deps, "spoke", false)
	g := createSyncGroupAPI(t, e, admin, "docs", hub.ID)
	got := addSpokeAPI(t, e, admin, g.ID, map[string]any{"agent_id": spoke.ID, "path": "/s"})

	at := time.Date(2026, 11, 15, 10, 30, 0, 0, time.UTC)
	m, err := e.deps.syncs.GetMember(ctx, uuid.MustParse(got.Members[1].ID))
	if err != nil {
		t.Fatalf("GetMember: %v", err)
	}
	m.State, m.Error, m.NeedItems, m.NeedBytes, m.GlobalBytes = filesync.StateSyncing, "disk full", 4, 400, 4000
	m.Conflicts, m.ConflictPaths, m.HubConnected, m.StatusAt, m.LastSyncedAt = 2, `["a.txt","b/c.txt"]`, true, &at, &at
	if err := e.deps.syncs.SaveMemberStatus(ctx, m); err != nil {
		t.Fatalf("SaveMemberStatus: %v", err)
	}

	resp := e.get(t, "/api/v1/sync-groups/"+g.ID, admin)
	assertStatus(t, resp, http.StatusOK)
	var group syncGroupResponse
	decodeData(t, resp, &group)
	s := group.Members[1]
	want := "2026-11-15T10:30:00Z"
	if s.State != filesync.StateSyncing || s.Error != "disk full" || s.NeedItems != 4 || s.NeedBytes != 400 || s.GlobalBytes != 4000 ||
		s.Conflicts != 2 || !slices.Equal(s.ConflictPaths, []string{"a.txt", "b/c.txt"}) || !s.HubConnected ||
		s.StatusAt == nil || *s.StatusAt != want || s.LastSyncedAt == nil || *s.LastSyncedAt != want {
		t.Errorf("member status = %+v, want the reported values", s)
	}
}

// TestSyncGroupHandler_Audit checks that every mutation is audited, and that
// no audit entry carries the password.
func TestSyncGroupHandler_Audit(t *testing.T) {
	e := newTestEnv(t)
	ctx := context.Background()
	admin := e.adminToken(t)
	hub := createSyncAgent(t, e.deps, "hub", true)
	spoke := createSyncAgent(t, e.deps, "spoke", false)
	g := createSyncGroupAPI(t, e, admin, "docs", hub.ID)
	got := addSpokeAPI(t, e, admin, g.ID, map[string]any{"agent_id": spoke.ID, "path": "/s", "mode": filesync.ModeReceiveOnly})
	member := "/api/v1/sync-groups/" + g.ID + "/members/" + got.Members[1].ID
	assertStatus(t, e.patch(t, "/api/v1/sync-groups/"+g.ID, admin, map[string]any{"paused": true}), http.StatusOK)
	assertStatus(t, e.patch(t, member, admin, map[string]any{"allow_existing": true}), http.StatusOK)
	assertStatus(t, e.post(t, member+"/rescan", admin, nil), http.StatusNoContent)
	assertStatus(t, e.post(t, member+"/revert", admin, nil), http.StatusNoContent)
	assertStatus(t, e.del(t, member, admin), http.StatusNoContent)
	assertStatus(t, e.del(t, "/api/v1/sync-groups/"+g.ID, admin), http.StatusNoContent)

	entries, _, err := e.deps.audit.List(ctx, repositories.AuditFilter{Action: "sync_group."}, repositories.ListOptions{Limit: 20})
	if err != nil {
		t.Fatalf("audit list: %v", err)
	}
	var actions []string
	for _, entry := range entries {
		actions = append(actions, entry.Action)
		if entry.ResourceType != "sync_group" || entry.ResourceID != g.ID || strings.Contains(entry.Details, "password") {
			t.Errorf("audit entry = %+v, want resource sync_group %s and no password", entry, g.ID)
		}
	}
	for _, want := range []string{"create", "update", "delete", "member_add", "member_update", "member_remove", "rescan", "revert"} {
		if !slices.Contains(actions, "sync_group."+want) {
			t.Errorf("audit actions = %v, want sync_group.%s", actions, want)
		}
	}
}

// TestSyncGroupHandler_NilService checks that a handler without a sync
// service still stores changes, and refuses actions instead of panicking.
func TestSyncGroupHandler_NilService(t *testing.T) {
	deps := newTestDeps(t)
	h := NewSyncGroupHandler(deps.syncs, deps.agents, nil, deps.audit, zap.NewNop())
	r := chi.NewRouter()
	r.Post("/api/v1/sync-groups", h.Create)
	r.Post("/api/v1/sync-groups/{id}/members/{member_id}/rescan", h.Rescan)
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	e := &testEnv{Server: srv, deps: deps}

	hub := createSyncAgent(t, deps, "hub", true)
	g := createSyncGroupAPI(t, e, "", "docs", hub.ID)
	spoke := createSyncAgent(t, deps, "spoke", false)
	m := &db.SyncGroupMember{GroupID: uuid.MustParse(g.ID), AgentID: spoke.ID, Role: filesync.RoleSpoke, Path: "/s", Mode: filesync.ModeSendReceive}
	if err := deps.syncs.CreateMember(context.Background(), m); err != nil {
		t.Fatalf("CreateMember: %v", err)
	}
	assertStatus(t, e.post(t, "/api/v1/sync-groups/"+g.ID+"/members/"+m.ID.String()+"/rescan", "", nil), http.StatusServiceUnavailable)
}

func TestSyncGroupHandler_AdminOnly(t *testing.T) {
	e := newTestEnv(t)
	admin, user := e.adminToken(t), e.userToken(t)
	hub := createSyncAgent(t, e.deps, "hub", true)
	spoke := createSyncAgent(t, e.deps, "spoke", false)
	g := createSyncGroupAPI(t, e, admin, "docs", hub.ID)
	got := addSpokeAPI(t, e, admin, g.ID, map[string]any{"agent_id": spoke.ID, "path": "/s"})
	member := "/api/v1/sync-groups/" + g.ID + "/members/" + got.Members[1].ID
	e.sync.lastPush(t)

	for _, rt := range []struct{ method, path string }{
		{http.MethodPost, "/api/v1/sync-groups"},
		{http.MethodPatch, "/api/v1/sync-groups/" + g.ID},
		{http.MethodDelete, "/api/v1/sync-groups/" + g.ID},
		{http.MethodPost, "/api/v1/sync-groups/" + g.ID + "/members"},
		{http.MethodPatch, member},
		{http.MethodDelete, member},
		{http.MethodPost, member + "/rescan"},
		{http.MethodPost, member + "/revert"},
	} {
		t.Run(rt.method+" "+rt.path, func(t *testing.T) {
			assertStatus(t, e.doJSON(t, rt.method, rt.path, user, map[string]any{}), http.StatusForbidden)
		})
	}
	e.sync.mu.Lock()
	defer e.sync.mu.Unlock()
	if len(e.sync.pushes) != 0 || len(e.sync.actions) != 0 {
		t.Errorf("a refused request reached the sync service: pushes %v, actions %v", e.sync.pushes, e.sync.actions)
	}
}
