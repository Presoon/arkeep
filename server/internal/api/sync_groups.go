package api

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/arkeep-io/arkeep/server/internal/agentmanager"
	"github.com/arkeep-io/arkeep/server/internal/db"
	"github.com/arkeep-io/arkeep/server/internal/repositories"
	"github.com/arkeep-io/arkeep/shared/filesync"
)

// SyncService delivers sync configuration and actions to agents.
type SyncService interface {
	// PushAgents sends each of the agents its current sync configuration, if it is connected.
	PushAgents(ctx context.Context, agentIDs ...uuid.UUID)
	// Action asks a connected agent to run an action (filesync.Action*) on a folder.
	// Returns agentmanager.ErrAgentNotConnected when the agent is offline.
	Action(ctx context.Context, agentID uuid.UUID, folderID, action string) error
}

// syncGroupNameMaxLen bounds the name of a sync group.
const syncGroupNameMaxLen = 100

// SyncGroupHandler groups the HTTP handlers of file sync groups (ADR 0018).
type SyncGroupHandler struct {
	sync      repositories.SyncRepository
	agents    repositories.AgentRepository
	svc       SyncService
	auditRepo repositories.AuditRepository
	logger    *zap.Logger
}

// NewSyncGroupHandler creates a new SyncGroupHandler. svc may be nil: the
// configuration is then stored but never pushed, and actions are refused.
func NewSyncGroupHandler(sync repositories.SyncRepository, agents repositories.AgentRepository, svc SyncService, auditRepo repositories.AuditRepository, logger *zap.Logger) *SyncGroupHandler {
	return &SyncGroupHandler{
		sync:      sync,
		agents:    agents,
		svc:       svc,
		auditRepo: auditRepo,
		logger:    logger.Named("sync_group_handler"),
	}
}

// syncMemberResponse is the JSON representation of a sync group member.
type syncMemberResponse struct {
	ID            string   `json:"id"`
	AgentID       string   `json:"agent_id"`
	AgentName     string   `json:"agent_name"`
	AgentStatus   string   `json:"agent_status"`
	Role          string   `json:"role"`
	Path          string   `json:"path"`
	Mode          string   `json:"mode"`
	Bootstrapped  bool     `json:"bootstrapped"`
	AllowExisting bool     `json:"allow_existing"`
	State         string   `json:"state"`
	Error         string   `json:"error"`
	NeedItems     int64    `json:"need_items"`
	NeedBytes     int64    `json:"need_bytes"`
	GlobalBytes   int64    `json:"global_bytes"`
	Conflicts     int      `json:"conflicts"`
	ConflictPaths []string `json:"conflict_paths"`
	HubConnected  bool     `json:"hub_connected"`
	StatusAt      *string  `json:"status_at"`
	LastSyncedAt  *string  `json:"last_synced_at"`
}

// syncGroupResponse is the JSON representation of a sync group. The password
// is never part of it (ADR 0007).
type syncGroupResponse struct {
	ID             string               `json:"id"`
	Name           string               `json:"name"`
	FolderID       string               `json:"folder_id"`
	Paused         bool                 `json:"paused"`
	IgnorePatterns []string             `json:"ignore_patterns"`
	VersioningDays int                  `json:"versioning_days"`
	CreatedAt      string               `json:"created_at"`
	UpdatedAt      string               `json:"updated_at"`
	Members        []syncMemberResponse `json:"members"`
}

// listSyncGroupsResponse wraps a paginated list of sync groups.
type listSyncGroupsResponse struct {
	Items []syncGroupResponse `json:"items"`
	Total int64               `json:"total"`
}

// decodeStringList decodes a JSON array column, never returning nil.
func decodeStringList(raw string) []string {
	var out []string
	if err := json.Unmarshal([]byte(raw), &out); err != nil || out == nil {
		return []string{}
	}
	return out
}

// formatTimePtr formats an optional time as RFC 3339.
func formatTimePtr(t *time.Time) *string {
	if t == nil {
		return nil
	}
	s := t.UTC().Format(time.RFC3339)
	return &s
}

// syncGroupToResponse converts a group and its members (hub first, as
// ListMembers orders them) to a syncGroupResponse.
func syncGroupToResponse(g *db.SyncGroup, members []repositories.SyncMember) syncGroupResponse {
	resp := syncGroupResponse{
		ID:             g.ID.String(),
		Name:           g.Name,
		FolderID:       g.FolderID,
		Paused:         g.Paused,
		IgnorePatterns: decodeStringList(g.IgnorePatterns),
		VersioningDays: g.VersioningDays,
		CreatedAt:      g.CreatedAt.UTC().Format(time.RFC3339),
		UpdatedAt:      g.UpdatedAt.UTC().Format(time.RFC3339),
		Members:        make([]syncMemberResponse, 0, len(members)),
	}
	for _, m := range members {
		resp.Members = append(resp.Members, syncMemberResponse{
			ID:            m.ID.String(),
			AgentID:       m.AgentID.String(),
			AgentName:     m.AgentName,
			AgentStatus:   m.AgentStatus,
			Role:          m.Role,
			Path:          m.Path,
			Mode:          m.Mode,
			Bootstrapped:  m.Bootstrapped,
			AllowExisting: m.AllowExisting,
			State:         m.State,
			Error:         m.Error,
			NeedItems:     m.NeedItems,
			NeedBytes:     m.NeedBytes,
			GlobalBytes:   m.GlobalBytes,
			Conflicts:     m.Conflicts,
			ConflictPaths: decodeStringList(m.ConflictPaths),
			HubConnected:  m.HubConnected,
			StatusAt:      formatTimePtr(m.StatusAt),
			LastSyncedAt:  formatTimePtr(m.LastSyncedAt),
		})
	}
	return resp
}

// randomHex returns n random bytes from crypto/rand, hex encoded.
func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// validateGroupSettings checks the settings shared by create and update.
// Returns the message of the first rule broken, or "".
func validateGroupSettings(name string, patterns []string, versioningDays int) string {
	if name == "" || utf8.RuneCountInString(name) > syncGroupNameMaxLen {
		return fmt.Sprintf("name must be 1 to %d characters", syncGroupNameMaxLen)
	}
	if err := filesync.ValidateIgnorePatterns(patterns); err != nil {
		return err.Error()
	}
	if versioningDays < 0 || versioningDays > filesync.MaxVersioningDays {
		return fmt.Sprintf("versioning_days must be between 0 and %d", filesync.MaxVersioningDays)
	}
	return ""
}

// encodePatterns stores ignore patterns as the JSON array the column holds.
func encodePatterns(patterns []string) string {
	if patterns == nil {
		patterns = []string{}
	}
	data, _ := json.Marshal(patterns)
	return string(data)
}

// memberAgentIDs returns the agent IDs of members, plus extra, without duplicates.
func memberAgentIDs(members []repositories.SyncMember, extra ...uuid.UUID) []uuid.UUID {
	ids := make([]uuid.UUID, 0, len(members)+len(extra))
	for _, m := range members {
		ids = append(ids, m.AgentID)
	}
	for _, id := range extra {
		if !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return ids
}

// push sends the agents their new sync configuration. A nil service (tests)
// skips it.
func (h *SyncGroupHandler) push(ctx context.Context, ids []uuid.UUID) {
	if h.svc != nil && len(ids) > 0 {
		h.svc.PushAgents(ctx, ids...)
	}
}

// loadGroup reads the group of the {id} path parameter with its members.
// Writes the error response and returns false when it cannot.
func (h *SyncGroupHandler) loadGroup(w http.ResponseWriter, r *http.Request) (*db.SyncGroup, []repositories.SyncMember, bool) {
	id, ok := parseUUID(w, r, "id")
	if !ok {
		return nil, nil, false
	}
	group, err := h.sync.GetGroup(r.Context(), id)
	if err != nil {
		if errors.Is(err, repositories.ErrNotFound) {
			ErrNotFound(w)
			return nil, nil, false
		}
		h.logger.Error("failed to get sync group", zap.String("id", id.String()), zap.Error(err))
		ErrInternal(w)
		return nil, nil, false
	}
	members, err := h.sync.ListMembers(r.Context(), group.ID)
	if err != nil {
		h.logger.Error("failed to list sync group members", zap.String("id", id.String()), zap.Error(err))
		ErrInternal(w)
		return nil, nil, false
	}
	return group, members, true
}

// loadMember is loadGroup plus the member of the {member_id} path parameter,
// which must belong to the group.
func (h *SyncGroupHandler) loadMember(w http.ResponseWriter, r *http.Request) (*db.SyncGroup, []repositories.SyncMember, *repositories.SyncMember, bool) {
	group, members, ok := h.loadGroup(w, r)
	if !ok {
		return nil, nil, nil, false
	}
	memberID, ok := parseUUID(w, r, "member_id")
	if !ok {
		return nil, nil, nil, false
	}
	for i := range members {
		if members[i].ID == memberID {
			return group, members, &members[i], true
		}
	}
	ErrNotFound(w)
	return nil, nil, nil, false
}

// respondGroup writes the group as it is now, with status.
func (h *SyncGroupHandler) respondGroup(w http.ResponseWriter, r *http.Request, group *db.SyncGroup, status int) {
	members, err := h.sync.ListMembers(r.Context(), group.ID)
	if err != nil {
		h.logger.Error("failed to list sync group members", zap.String("id", group.ID.String()), zap.Error(err))
		ErrInternal(w)
		return
	}
	resp := syncGroupToResponse(group, members)
	if status == http.StatusCreated {
		Created(w, resp)
		return
	}
	Ok(w, resp)
}

// List handles GET /api/v1/sync-groups. ?agent_id= returns only the groups
// the agent is a member of.
func (h *SyncGroupHandler) List(w http.ResponseWriter, r *http.Request) {
	opts := paginationOpts(r)

	var groups []db.SyncGroup
	var total int64
	if raw := r.URL.Query().Get("agent_id"); raw != "" {
		agentID, err := uuid.Parse(raw)
		if err != nil {
			ErrBadRequest(w, "invalid agent_id: must be a valid UUID")
			return
		}
		groups, err = h.agentGroups(r.Context(), agentID)
		if err != nil {
			h.logger.Error("failed to list sync groups of agent", zap.String("agent_id", raw), zap.Error(err))
			ErrInternal(w)
			return
		}
		// shortcut: paginated in memory, an agent is a member of a handful of groups.
		total = int64(len(groups))
		groups = groups[min(opts.Offset, len(groups)):min(opts.Offset+opts.Limit, len(groups))]
	} else {
		var err error
		groups, total, err = h.sync.ListGroups(r.Context(), opts)
		if err != nil {
			h.logger.Error("failed to list sync groups", zap.Error(err))
			ErrInternal(w)
			return
		}
	}

	ids := make([]uuid.UUID, len(groups))
	for i := range groups {
		ids[i] = groups[i].ID
	}
	members, err := h.sync.ListMembers(r.Context(), ids...)
	if err != nil {
		h.logger.Error("failed to list sync group members", zap.Error(err))
		ErrInternal(w)
		return
	}
	byGroup := make(map[uuid.UUID][]repositories.SyncMember, len(groups))
	for _, m := range members {
		byGroup[m.GroupID] = append(byGroup[m.GroupID], m)
	}

	items := make([]syncGroupResponse, len(groups))
	for i := range groups {
		items[i] = syncGroupToResponse(&groups[i], byGroup[groups[i].ID])
	}
	Ok(w, listSyncGroupsResponse{Items: items, Total: total})
}

// agentGroups returns the groups an agent is a member of, ordered by name.
func (h *SyncGroupHandler) agentGroups(ctx context.Context, agentID uuid.UUID) ([]db.SyncGroup, error) {
	memberships, err := h.sync.ListMembersByAgent(ctx, agentID)
	if err != nil {
		return nil, err
	}
	groups := make([]db.SyncGroup, 0, len(memberships))
	for _, m := range memberships {
		g, err := h.sync.GetGroup(ctx, m.GroupID)
		if err != nil {
			return nil, err
		}
		groups = append(groups, *g)
	}
	slices.SortFunc(groups, func(a, b db.SyncGroup) int {
		return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
	return groups, nil
}

// GetByID handles GET /api/v1/sync-groups/{id}.
func (h *SyncGroupHandler) GetByID(w http.ResponseWriter, r *http.Request) {
	group, members, ok := h.loadGroup(w, r)
	if !ok {
		return
	}
	Ok(w, syncGroupToResponse(group, members))
}

// createSyncGroupRequest is the JSON body expected by POST /api/v1/sync-groups.
type createSyncGroupRequest struct {
	Name           string    `json:"name"`
	HubAgentID     uuid.UUID `json:"hub_agent_id"`
	IgnorePatterns []string  `json:"ignore_patterns"`
	VersioningDays int       `json:"versioning_days"`
}

// Create handles POST /api/v1/sync-groups (admin only). The server generates
// the Syncthing folder ID and the password that encrypts the folder towards
// the hub; the group starts with its hub as only member.
func (h *SyncGroupHandler) Create(w http.ResponseWriter, r *http.Request) {
	var req createSyncGroupRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	if msg := validateGroupSettings(req.Name, req.IgnorePatterns, req.VersioningDays); msg != "" {
		ErrUnprocessable(w, msg)
		return
	}

	hub, err := h.agents.GetByID(r.Context(), req.HubAgentID)
	if err != nil {
		if errors.Is(err, repositories.ErrNotFound) {
			ErrUnprocessable(w, "hub agent not found")
			return
		}
		h.logger.Error("failed to get hub agent", zap.String("agent_id", req.HubAgentID.String()), zap.Error(err))
		ErrInternal(w)
		return
	}
	if hub.SyncDeviceID == "" || hub.SyncHubAddresses == "" {
		ErrUnprocessable(w, "the hub agent must run with file sync enabled and a hub address (ARKEEP_SYNC_ENABLED=true, ARKEEP_SYNC_HUB_ADDR)")
		return
	}

	folderSuffix, err := randomHex(8)
	if err != nil {
		h.logger.Error("failed to generate folder id", zap.Error(err))
		ErrInternal(w)
		return
	}
	password, err := randomHex(32)
	if err != nil {
		h.logger.Error("failed to generate folder password", zap.Error(err))
		ErrInternal(w)
		return
	}

	group := &db.SyncGroup{
		Name:           req.Name,
		FolderID:       "arkeep-" + folderSuffix,
		Password:       db.EncryptedString(password),
		IgnorePatterns: encodePatterns(req.IgnorePatterns),
		VersioningDays: req.VersioningDays,
	}
	// The hub has no path and no mode of its own: it stores every folder under
	// its data directory, and is bootstrapped by definition.
	hubMember := &db.SyncGroupMember{
		AgentID:       hub.ID,
		Role:          filesync.RoleHub,
		Mode:          filesync.ModeSendReceive,
		Bootstrapped:  true,
		ConflictPaths: "[]",
	}
	if err := h.sync.CreateGroup(r.Context(), group, hubMember); err != nil {
		h.logger.Error("failed to create sync group", zap.Error(err))
		ErrInternal(w)
		return
	}

	h.push(r.Context(), []uuid.UUID{hub.ID})
	logAudit(r, h.auditRepo, h.logger, "sync_group.create", "sync_group", group.ID.String(), map[string]any{
		"name": group.Name, "hub_agent_id": hub.ID.String(),
	})
	h.respondGroup(w, r, group, http.StatusCreated)
}

// updateSyncGroupRequest is the JSON body expected by PATCH
// /api/v1/sync-groups/{id}. All fields are optional.
type updateSyncGroupRequest struct {
	Name           *string   `json:"name"`
	Paused         *bool     `json:"paused"`
	IgnorePatterns *[]string `json:"ignore_patterns"`
	VersioningDays *int      `json:"versioning_days"`
}

// Update handles PATCH /api/v1/sync-groups/{id} (admin only).
func (h *SyncGroupHandler) Update(w http.ResponseWriter, r *http.Request) {
	group, members, ok := h.loadGroup(w, r)
	if !ok {
		return
	}
	var req updateSyncGroupRequest
	if !decodeJSON(w, r, &req) {
		return
	}

	patterns := decodeStringList(group.IgnorePatterns)
	if req.Name != nil {
		group.Name = strings.TrimSpace(*req.Name)
	}
	if req.Paused != nil {
		group.Paused = *req.Paused
	}
	if req.IgnorePatterns != nil {
		patterns = *req.IgnorePatterns
	}
	if req.VersioningDays != nil {
		group.VersioningDays = *req.VersioningDays
	}
	if msg := validateGroupSettings(group.Name, patterns, group.VersioningDays); msg != "" {
		ErrUnprocessable(w, msg)
		return
	}
	group.IgnorePatterns = encodePatterns(patterns)

	if err := h.sync.UpdateGroup(r.Context(), group); err != nil {
		if errors.Is(err, repositories.ErrNotFound) {
			ErrNotFound(w)
			return
		}
		h.logger.Error("failed to update sync group", zap.String("id", group.ID.String()), zap.Error(err))
		ErrInternal(w)
		return
	}

	h.push(r.Context(), memberAgentIDs(members))
	logAudit(r, h.auditRepo, h.logger, "sync_group.update", "sync_group", group.ID.String(), map[string]any{
		"name": group.Name, "paused": group.Paused, "ignore_patterns": patterns, "versioning_days": group.VersioningDays,
	})
	h.respondGroup(w, r, group, http.StatusOK)
}

// Delete handles DELETE /api/v1/sync-groups/{id} (admin only). The members
// drop the folder from Syncthing; no file is deleted on any of them.
func (h *SyncGroupHandler) Delete(w http.ResponseWriter, r *http.Request) {
	group, members, ok := h.loadGroup(w, r)
	if !ok {
		return
	}
	if err := h.sync.DeleteGroup(r.Context(), group.ID); err != nil {
		if errors.Is(err, repositories.ErrNotFound) {
			ErrNotFound(w)
			return
		}
		h.logger.Error("failed to delete sync group", zap.String("id", group.ID.String()), zap.Error(err))
		ErrInternal(w)
		return
	}

	h.push(r.Context(), memberAgentIDs(members))
	logAudit(r, h.auditRepo, h.logger, "sync_group.delete", "sync_group", group.ID.String(), map[string]any{"name": group.Name})
	NoContent(w)
}

// syncMemberRequest is the JSON body of POST /api/v1/sync-groups/{id}/members
// and PATCH .../members/{member_id}. agent_id is only read on create; every
// other field is optional.
type syncMemberRequest struct {
	AgentID       uuid.UUID `json:"agent_id"`
	Path          *string   `json:"path"`
	Mode          *string   `json:"mode"`
	AllowExisting *bool     `json:"allow_existing"`
}

// pathInOtherGroup reports whether agentID already syncs path, a directory
// inside it or one around it in a group other than groupID: two Syncthing
// folders on the same files would carry each other's changes and deletions
// into both groups. The agent checks again against its real filesystem.
func (h *SyncGroupHandler) pathInOtherGroup(ctx context.Context, agentID, groupID uuid.UUID, path string) (bool, error) {
	memberships, err := h.sync.ListMembersByAgent(ctx, agentID)
	if err != nil {
		return false, err
	}
	for _, m := range memberships {
		if m.GroupID != groupID && m.Role == filesync.RoleSpoke && filesync.PathsOverlap(m.Path, path) {
			return true, nil
		}
	}
	return false, nil
}

// AddMember handles POST /api/v1/sync-groups/{id}/members (admin only). The
// new spoke starts receive-only until its first full sync (Bootstrapped).
func (h *SyncGroupHandler) AddMember(w http.ResponseWriter, r *http.Request) {
	group, members, ok := h.loadGroup(w, r)
	if !ok {
		return
	}
	var req syncMemberRequest
	if !decodeJSON(w, r, &req) {
		return
	}

	agent, err := h.agents.GetByID(r.Context(), req.AgentID)
	if err != nil {
		if errors.Is(err, repositories.ErrNotFound) {
			ErrUnprocessable(w, "agent not found")
			return
		}
		h.logger.Error("failed to get agent", zap.String("agent_id", req.AgentID.String()), zap.Error(err))
		ErrInternal(w)
		return
	}
	if agent.SyncDeviceID == "" {
		ErrUnprocessable(w, "file sync is not enabled on this agent: start it with ARKEEP_SYNC_ENABLED=true")
		return
	}
	path := ""
	if req.Path != nil {
		path = *req.Path
	}
	if err := filesync.ValidatePath(path); err != nil {
		ErrUnprocessable(w, err.Error())
		return
	}
	mode := filesync.ModeSendReceive
	if req.Mode != nil {
		mode = *req.Mode
	}
	if err := filesync.ValidateMode(mode); err != nil {
		ErrUnprocessable(w, err.Error())
		return
	}
	for _, m := range members {
		if m.AgentID == agent.ID && m.Role == filesync.RoleHub {
			ErrConflict(w, "this agent is the hub of the group and cannot also be a spoke of it")
			return
		}
	}
	if clash, err := h.pathInOtherGroup(r.Context(), agent.ID, group.ID, path); err != nil {
		h.logger.Error("failed to list agent memberships", zap.String("agent_id", agent.ID.String()), zap.Error(err))
		ErrInternal(w)
		return
	} else if clash {
		ErrConflict(w, "this agent already syncs this path, or a directory inside or around it, in another group")
		return
	}

	member := &db.SyncGroupMember{
		GroupID:       group.ID,
		AgentID:       agent.ID,
		Role:          filesync.RoleSpoke,
		Path:          path,
		Mode:          mode,
		AllowExisting: req.AllowExisting != nil && *req.AllowExisting,
		ConflictPaths: "[]",
	}
	if err := h.sync.CreateMember(r.Context(), member); err != nil {
		if errors.Is(err, repositories.ErrConflict) {
			ErrConflict(w, "this agent is already a member of the group")
			return
		}
		h.logger.Error("failed to add sync group member", zap.String("id", group.ID.String()), zap.Error(err))
		ErrInternal(w)
		return
	}

	h.push(r.Context(), memberAgentIDs(members, agent.ID))
	logAudit(r, h.auditRepo, h.logger, "sync_group.member_add", "sync_group", group.ID.String(), map[string]any{
		"member_id": member.ID.String(), "agent_id": agent.ID.String(), "path": path, "mode": mode, "allow_existing": member.AllowExisting,
	})
	h.respondGroup(w, r, group, http.StatusCreated)
}

// UpdateMember handles PATCH /api/v1/sync-groups/{id}/members/{member_id}
// (admin only). A new path is a new directory: the spoke bootstraps again,
// and files already there need a fresh confirmation (allow_existing).
func (h *SyncGroupHandler) UpdateMember(w http.ResponseWriter, r *http.Request) {
	group, members, member, ok := h.loadMember(w, r)
	if !ok {
		return
	}
	var req syncMemberRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if member.Role == filesync.RoleHub {
		ErrUnprocessable(w, "the hub has no settings to change")
		return
	}

	m := member.SyncGroupMember
	if req.Path != nil && *req.Path != m.Path {
		if err := filesync.ValidatePath(*req.Path); err != nil {
			ErrUnprocessable(w, err.Error())
			return
		}
		if clash, err := h.pathInOtherGroup(r.Context(), m.AgentID, group.ID, *req.Path); err != nil {
			h.logger.Error("failed to list agent memberships", zap.String("agent_id", m.AgentID.String()), zap.Error(err))
			ErrInternal(w)
			return
		} else if clash {
			ErrConflict(w, "this agent already syncs this path, or a directory inside or around it, in another group")
			return
		}
		m.Path, m.Bootstrapped, m.AllowExisting = *req.Path, false, false
	}
	if req.Mode != nil {
		if err := filesync.ValidateMode(*req.Mode); err != nil {
			ErrUnprocessable(w, err.Error())
			return
		}
		m.Mode = *req.Mode
	}
	if req.AllowExisting != nil {
		m.AllowExisting = *req.AllowExisting
	}

	if err := h.sync.UpdateMember(r.Context(), &m); err != nil {
		if errors.Is(err, repositories.ErrNotFound) {
			ErrNotFound(w)
			return
		}
		h.logger.Error("failed to update sync group member", zap.String("member_id", m.ID.String()), zap.Error(err))
		ErrInternal(w)
		return
	}

	h.push(r.Context(), memberAgentIDs(members))
	logAudit(r, h.auditRepo, h.logger, "sync_group.member_update", "sync_group", group.ID.String(), map[string]any{
		"member_id": m.ID.String(), "agent_id": m.AgentID.String(), "path": m.Path, "mode": m.Mode, "allow_existing": m.AllowExisting,
	})
	h.respondGroup(w, r, group, http.StatusOK)
}

// RemoveMember handles DELETE /api/v1/sync-groups/{id}/members/{member_id}
// (admin only). The agent drops the folder from Syncthing and keeps its
// files: removing a member never deletes anything, on it or on the others.
func (h *SyncGroupHandler) RemoveMember(w http.ResponseWriter, r *http.Request) {
	group, members, member, ok := h.loadMember(w, r)
	if !ok {
		return
	}
	if member.Role == filesync.RoleHub {
		ErrConflict(w, "the hub cannot be removed: delete the group instead")
		return
	}
	if err := h.sync.DeleteMember(r.Context(), member.ID); err != nil {
		if errors.Is(err, repositories.ErrNotFound) {
			ErrNotFound(w)
			return
		}
		h.logger.Error("failed to remove sync group member", zap.String("member_id", member.ID.String()), zap.Error(err))
		ErrInternal(w)
		return
	}

	h.push(r.Context(), memberAgentIDs(members))
	logAudit(r, h.auditRepo, h.logger, "sync_group.member_remove", "sync_group", group.ID.String(), map[string]any{
		"member_id": member.ID.String(), "agent_id": member.AgentID.String(), "path": member.Path,
	})
	NoContent(w)
}

// Rescan handles POST /api/v1/sync-groups/{id}/members/{member_id}/rescan
// (admin only): the spoke rescans its directory now instead of waiting for
// the next change notification or periodic scan.
func (h *SyncGroupHandler) Rescan(w http.ResponseWriter, r *http.Request) {
	group, _, member, ok := h.loadMember(w, r)
	if !ok {
		return
	}
	if member.Role == filesync.RoleHub {
		ErrUnprocessable(w, "only a spoke can be rescanned")
		return
	}
	h.action(w, r, group, member, filesync.ActionRescan, "sync_group.rescan")
}

// Revert handles POST /api/v1/sync-groups/{id}/members/{member_id}/revert
// (admin only): a receive-only spoke undoes its local changes and takes the
// group's version of the files again.
func (h *SyncGroupHandler) Revert(w http.ResponseWriter, r *http.Request) {
	group, _, member, ok := h.loadMember(w, r)
	if !ok {
		return
	}
	if member.Role == filesync.RoleHub || member.Mode != filesync.ModeReceiveOnly {
		ErrUnprocessable(w, "only a receive-only spoke can revert its local changes")
		return
	}
	h.action(w, r, group, member, filesync.ActionRevert, "sync_group.revert")
}

// action asks the member's agent to run action on the group's folder.
func (h *SyncGroupHandler) action(w http.ResponseWriter, r *http.Request, group *db.SyncGroup, member *repositories.SyncMember, action, auditAction string) {
	if h.svc == nil {
		ErrServiceUnavailable(w, "file sync is not available")
		return
	}
	if err := h.svc.Action(r.Context(), member.AgentID, group.FolderID, action); err != nil {
		if errors.Is(err, agentmanager.ErrAgentNotConnected) {
			ErrConflict(w, "agent is not connected")
			return
		}
		h.logger.Error("sync action failed", zap.String("action", action), zap.String("member_id", member.ID.String()), zap.Error(err))
		ErrInternal(w)
		return
	}
	logAudit(r, h.auditRepo, h.logger, auditAction, "sync_group", group.ID.String(), map[string]any{
		"member_id": member.ID.String(), "agent_id": member.AgentID.String(),
	})
	NoContent(w)
}
