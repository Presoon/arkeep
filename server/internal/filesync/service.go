// Package filesync drives file sync between agents (ADR 0018). It turns the
// sync groups stored in the database into the desired state of each agent,
// delivers it on the agent's job stream, and records what agents report back.
//
// The server never talks to Syncthing: every agent runs and configures its
// own instance from the desired state it is sent (agent/internal/syncthing).
package filesync

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/arkeep-io/arkeep/server/internal/db"
	"github.com/arkeep-io/arkeep/server/internal/notification"
	"github.com/arkeep-io/arkeep/server/internal/repositories"
	syncapi "github.com/arkeep-io/arkeep/shared/filesync"
	proto "github.com/arkeep-io/arkeep/shared/proto"
)

const (
	// hubUnreachableAfter is how long a connected spoke may fail to reach its
	// hub before it is notified. Shorter outages (a hub restart, a network
	// blip) are not worth a notification.
	hubUnreachableAfter = 15 * time.Minute
	// watchInterval is how often outages past hubUnreachableAfter are looked for.
	watchInterval = time.Minute
	// maxConflictPaths bounds the conflict files stored per member.
	maxConflictPaths = 20
)

// dispatcher sends an assignment on an agent's job stream. Implemented by
// *agentmanager.Manager.
type dispatcher interface {
	Dispatch(agentID string, job *proto.JobAssignment) error
	IsConnected(agentID string) bool
}

// notifier sends file-sync notifications. Implemented by
// *notification.NotificationService.
type notifier interface {
	NotifySyncIssue(ctx context.Context, issue notification.SyncIssue) error
}

// Service builds and delivers the desired sync state of agents and stores
// the folder statuses they report.
type Service struct {
	repo     repositories.SyncRepository
	agents   repositories.AgentRepository
	dispatch dispatcher
	notif    notifier // may be nil — notifications are then skipped
	logger   *zap.Logger

	// pushMu makes reading an agent's desired state and sending it one step.
	// Two changes saved one after the other are pushed by two requests: left
	// to interleave, the older configuration could be the last one the agent
	// receives, and the one it then keeps enforcing.
	pushMu sync.Mutex
}

// NewService creates the file-sync service. notif may be nil.
func NewService(repo repositories.SyncRepository, agents repositories.AgentRepository, dispatch dispatcher, notif notifier, logger *zap.Logger) *Service {
	return &Service{
		repo:     repo,
		agents:   agents,
		dispatch: dispatch,
		notif:    notif,
		logger:   logger.Named("filesync"),
	}
}

// Start notifies outages of the hub until ctx is cancelled. Launch it as a
// goroutine:
//
//	go svc.Start(ctx)
func (s *Service) Start(ctx context.Context) {
	ticker := time.NewTicker(watchInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.NotifyHubUnreachable(ctx)
		}
	}
}

// ─── Desired state ───────────────────────────────────────────────────────────

// PushAgents sends each of the agents its current sync configuration. Agents
// that are offline are skipped: they receive it when they connect
// (AgentConnected). Called after every change to a sync group.
func (s *Service) PushAgents(ctx context.Context, agentIDs ...uuid.UUID) {
	seen := make(map[uuid.UUID]bool, len(agentIDs))
	for _, id := range agentIDs {
		if seen[id] {
			continue
		}
		seen[id] = true
		if err := s.push(ctx, id); err != nil {
			s.logger.Warn("failed to send sync configuration", zap.String("agent_id", id.String()), zap.Error(err))
		}
	}
}

// push sends one agent its desired state, when it is connected and runs with
// file sync. An agent that does not advertise file sync is never sent a
// configuration: it predates the feature or has it turned off.
func (s *Service) push(ctx context.Context, agentID uuid.UUID) error {
	if !s.dispatch.IsConnected(agentID.String()) {
		return nil
	}
	agent, err := s.agents.GetByID(ctx, agentID)
	if err != nil {
		return err
	}
	if agent.SyncDeviceID == "" {
		return nil
	}

	s.pushMu.Lock()
	defer s.pushMu.Unlock()
	cfg, err := s.DesiredState(ctx, agentID)
	if err != nil {
		return err
	}
	payload, err := json.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("filesync: marshal sync configuration: %w", err)
	}
	return s.dispatch.Dispatch(agentID.String(), &proto.JobAssignment{
		JobId:   newID(),
		Type:    proto.JobType_JOB_TYPE_SYNC_CONFIG,
		Payload: payload,
	})
}

// newID returns a time-ordered ID for an assignment that is not a job.
func newID() string {
	id, err := uuid.NewV7()
	if err != nil {
		return uuid.NewString()
	}
	return id.String()
}

// generation identifies the placement of a member: the membership and its
// directory. It is sent with the folder and echoed in the agent's status, so
// a report about an earlier placement (the member was re-added, or moved) is
// not taken for one about the current placement.
func generation(m *db.SyncGroupMember) string {
	sum := sha256.Sum256([]byte(m.ID.String() + "\x00" + m.Path))
	return hex.EncodeToString(sum[:8])
}

// DesiredState returns the complete sync configuration of an agent: one
// folder per sync group it is a member of. An agent in no group gets an empty
// configuration, which makes it drop every folder it still syncs.
func (s *Service) DesiredState(ctx context.Context, agentID uuid.UUID) (syncapi.Config, error) {
	cfg := syncapi.Config{Folders: []syncapi.Folder{}}

	memberships, err := s.repo.ListMembersByAgent(ctx, agentID)
	if err != nil {
		return cfg, err
	}
	groupIDs := make([]uuid.UUID, len(memberships))
	for i, m := range memberships {
		groupIDs[i] = m.GroupID
	}
	members, err := s.repo.ListMembers(ctx, groupIDs...)
	if err != nil {
		return cfg, err
	}

	for _, m := range memberships {
		group, err := s.repo.GetGroup(ctx, m.GroupID)
		if err != nil {
			return cfg, err
		}
		folder := syncapi.Folder{
			FolderID:   group.FolderID,
			Generation: generation(&m),
			Label:      group.Name,
			Role:       m.Role,
			Paused:     group.Paused,
			Devices:    []syncapi.Device{},
		}

		if m.Role == syncapi.RoleHub {
			// The hub is told who may connect, and nothing that would let it
			// read the data: no password, no path, no ignore patterns.
			folder.Bootstrapped = true
			for _, peer := range members {
				if peer.GroupID == m.GroupID && peer.Role == syncapi.RoleSpoke && peer.AgentDeviceID != "" {
					folder.Devices = append(folder.Devices, syncapi.Device{DeviceID: peer.AgentDeviceID, Name: peer.AgentName})
				}
			}
		} else {
			folder.Path = m.Path
			folder.Mode = m.Mode
			folder.Password = string(group.Password)
			folder.Bootstrapped = m.Bootstrapped
			folder.AllowExisting = m.AllowExisting
			folder.IgnorePatterns = decodeList(group.IgnorePatterns)
			folder.VersioningDays = group.VersioningDays
			// A hub that currently runs without file sync has no device to
			// dial. The folder stays in the spoke's configuration, without a
			// peer, so it carries on where it left off once the hub is back.
			for _, peer := range members {
				if peer.GroupID == m.GroupID && peer.Role == syncapi.RoleHub && peer.AgentDeviceID != "" {
					folder.Devices = append(folder.Devices, syncapi.Device{
						DeviceID:  peer.AgentDeviceID,
						Name:      peer.AgentName,
						Addresses: SplitAddresses(peer.AgentHubAddresses),
					})
				}
			}
		}
		cfg.Folders = append(cfg.Folders, folder)
	}
	return cfg, nil
}

// Action asks a connected agent to run an action (syncapi.Action*) on a
// folder. Returns agentmanager.ErrAgentNotConnected when the agent is offline.
func (s *Service) Action(_ context.Context, agentID uuid.UUID, folderID, action string) error {
	payload, err := json.Marshal(syncapi.Action{FolderID: folderID, Action: action})
	if err != nil {
		return fmt.Errorf("filesync: marshal sync action: %w", err)
	}
	return s.dispatch.Dispatch(agentID.String(), &proto.JobAssignment{
		JobId:   newID(),
		Type:    proto.JobType_JOB_TYPE_SYNC_ACTION,
		Payload: payload,
	})
}

// ─── Agent lifecycle (called by the gRPC server) ─────────────────────────────

// AgentConnected sends an agent its sync configuration when it opens its job
// stream. An outage of the hub is measured from the agent's reconnection, not
// from before it went offline.
func (s *Service) AgentConnected(ctx context.Context, agentID uuid.UUID) {
	memberships, err := s.repo.ListMembersByAgent(ctx, agentID)
	if err != nil {
		s.logger.Warn("failed to load sync memberships", zap.String("agent_id", agentID.String()), zap.Error(err))
		return
	}
	for i := range memberships {
		m := &memberships[i]
		if m.HubUnreachableSince == nil {
			continue
		}
		m.HubUnreachableSince, m.HubUnreachableNotified = nil, false
		if err := s.repo.SaveMemberStatus(ctx, m); err != nil {
			s.logger.Warn("failed to reset hub outage", zap.String("member_id", m.ID.String()), zap.Error(err))
		}
	}
	s.PushAgents(ctx, agentID)
}

// AgentSyncChanged is called when an agent registers with a Syncthing
// identity or hub addresses different from the ones on record.
//
// A new device ID means a new Syncthing home: whatever the agent's
// directories hold was not checked against the group by this identity. Its
// spoke memberships start over (receive-only until in sync, existing files
// merged only after a new confirmation) so stale files cannot flow back into
// the group. The peers of the agent are then sent the new device ID or
// addresses.
func (s *Service) AgentSyncChanged(ctx context.Context, agentID uuid.UUID, deviceChanged bool) {
	memberships, err := s.repo.ListMembersByAgent(ctx, agentID)
	if err != nil {
		s.logger.Warn("failed to load sync memberships", zap.String("agent_id", agentID.String()), zap.Error(err))
		return
	}
	if len(memberships) == 0 {
		return
	}

	groupIDs := make([]uuid.UUID, len(memberships))
	for i := range memberships {
		m := &memberships[i]
		groupIDs[i] = m.GroupID
		if !deviceChanged || m.Role != syncapi.RoleSpoke || (!m.Bootstrapped && !m.AllowExisting) {
			continue
		}
		m.Bootstrapped, m.AllowExisting = false, false
		if err := s.repo.UpdateMember(ctx, m); err != nil {
			s.logger.Warn("failed to restart the bootstrap of a sync member", zap.String("member_id", m.ID.String()), zap.Error(err))
		}
	}

	peers, err := s.repo.ListMembers(ctx, groupIDs...)
	if err != nil {
		s.logger.Warn("failed to load sync peers", zap.String("agent_id", agentID.String()), zap.Error(err))
		return
	}
	ids := make([]uuid.UUID, 0, len(peers))
	for _, p := range peers {
		// The agent itself is sent its configuration when it opens its stream.
		if p.AgentID != agentID {
			ids = append(ids, p.AgentID)
		}
	}
	s.PushAgents(ctx, ids...)
}

// ─── Status ──────────────────────────────────────────────────────────────────

// HandleReport stores the folder statuses an agent reported and notifies the
// problems that are new: a folder entering the error state, new conflicts.
func (s *Service) HandleReport(ctx context.Context, agentID uuid.UUID, report *proto.SyncStatusReport) error {
	memberships, err := s.repo.ListMembersByAgent(ctx, agentID)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	bootstrapped := false

	for i := range memberships {
		m := &memberships[i]
		group, err := s.repo.GetGroup(ctx, m.GroupID)
		if err != nil {
			return err
		}
		var st *proto.SyncFolderStatus
		for _, f := range report.Folders {
			if f.FolderId == group.FolderID && f.Generation == generation(m) {
				st = f
			}
		}
		if st == nil {
			// The agent has not been sent this folder yet, or reports on an
			// earlier placement of the member (it was moved or re-added since).
			continue
		}

		wasError := m.State == syncapi.StateError
		newConflicts := int(st.Conflicts) > m.Conflicts

		m.State = st.State
		m.Error = st.Error
		m.NeedItems, m.NeedBytes, m.GlobalBytes = st.NeedItems, st.NeedBytes, st.GlobalBytes
		m.Conflicts = int(st.Conflicts)
		m.ConflictPaths = encodeList(st.ConflictPaths)
		m.HubConnected = st.HubConnected
		m.StatusAt = &now
		if st.State == syncapi.StateIdle && st.HubConnected {
			m.LastSyncedAt = &now
		}
		switch {
		case st.HubConnected:
			m.HubUnreachableSince, m.HubUnreachableNotified = nil, false
		case m.HubUnreachableSince == nil:
			m.HubUnreachableSince = &now
		}
		if err := s.repo.SaveMemberStatus(ctx, m); err != nil {
			return err
		}

		// Recorded once and never taken back: from now on the spoke is told
		// to run in its own mode. Only the flag is written, and only if the
		// member is still where this report found it: the settings read above
		// may have been changed by an admin since.
		if st.Bootstrapped && !m.Bootstrapped {
			marked, err := s.repo.MarkBootstrapped(ctx, m.ID, m.Path)
			if err != nil {
				return err
			}
			bootstrapped = bootstrapped || marked
		}

		if st.State == syncapi.StateError && !wasError {
			s.notify(ctx, notification.SyncIssueError, group, agentID, st.Error)
		}
		if newConflicts {
			s.notify(ctx, notification.SyncIssueConflict, group, agentID, strings.Join(st.ConflictPaths, ", "))
		}
	}

	if bootstrapped {
		s.PushAgents(ctx, agentID)
	}
	return nil
}

// NotifyHubUnreachable notifies, once per outage, the spokes of connected
// agents that have been unable to reach their hub for hubUnreachableAfter.
// Returns how many were notified.
func (s *Service) NotifyHubUnreachable(ctx context.Context) int {
	members, err := s.repo.ListHubUnreachable(ctx, time.Now().UTC().Add(-hubUnreachableAfter))
	if err != nil {
		s.logger.Error("failed to list spokes that cannot reach their hub", zap.Error(err))
		return 0
	}
	notified := 0
	for i := range members {
		m := &members[i].SyncGroupMember
		group, err := s.repo.GetGroup(ctx, m.GroupID)
		if err != nil {
			s.logger.Warn("failed to load sync group", zap.String("group_id", m.GroupID.String()), zap.Error(err))
			continue
		}
		m.HubUnreachableNotified = true
		if err := s.repo.SaveMemberStatus(ctx, m); err != nil {
			s.logger.Warn("failed to record hub outage notification", zap.String("member_id", m.ID.String()), zap.Error(err))
			continue
		}
		s.notify(ctx, notification.SyncIssueHubUnreachable, group, m.AgentID, "")
		notified++
	}
	return notified
}

// notify sends a file-sync notification about one member.
func (s *Service) notify(ctx context.Context, kind string, group *db.SyncGroup, agentID uuid.UUID, detail string) {
	if s.notif == nil {
		return
	}
	issue := notification.SyncIssue{
		Kind:      kind,
		GroupID:   group.ID,
		GroupName: group.Name,
		AgentID:   agentID,
		AgentName: agentID.String(),
		Detail:    detail,
	}
	if agent, err := s.agents.GetByID(ctx, agentID); err == nil {
		issue.AgentName = agent.Name
	}
	if err := s.notif.NotifySyncIssue(ctx, issue); err != nil {
		s.logger.Warn("failed to send sync notification", zap.String("type", kind), zap.Error(err))
	}
}

// ─── Helpers ─────────────────────────────────────────────────────────────────

// SplitAddresses splits the comma-separated hub addresses of an agent.
func SplitAddresses(raw string) []string {
	var out []string
	for _, a := range strings.Split(raw, ",") {
		if a = strings.TrimSpace(a); a != "" {
			out = append(out, a)
		}
	}
	return out
}

// decodeList decodes a JSON array stored in a text column.
func decodeList(raw string) []string {
	var out []string
	_ = json.Unmarshal([]byte(raw), &out) // an unreadable column is an empty list
	return out
}

// encodeList encodes at most maxConflictPaths strings as a JSON array.
func encodeList(items []string) string {
	if len(items) > maxConflictPaths {
		items = items[:maxConflictPaths]
	}
	if items == nil {
		items = []string{}
	}
	data, err := json.Marshal(items)
	if err != nil {
		return "[]"
	}
	return string(data)
}
