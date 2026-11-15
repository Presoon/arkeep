package repositories

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"github.com/arkeep-io/arkeep/server/internal/db"
	"github.com/arkeep-io/arkeep/shared/filesync"
)

// gormSyncRepository is the GORM implementation of SyncRepository.
type gormSyncRepository struct {
	db *gorm.DB
}

// NewSyncRepository returns a SyncRepository backed by the provided *gorm.DB.
func NewSyncRepository(db *gorm.DB) SyncRepository {
	return &gormSyncRepository{db: db}
}

// Columns written by each update. Settings and status are saved by different
// callers (the API and the agents' status reports), so each writes only its
// own columns and a concurrent write of the other kind is never undone.
var (
	syncGroupSettingsColumns  = []string{"name", "paused", "ignore_patterns", "versioning_days", "updated_at"}
	syncMemberSettingsColumns = []string{"path", "mode", "bootstrapped", "allow_existing", "updated_at"}
	syncMemberStatusColumns   = []string{
		"state", "error", "need_items", "need_bytes", "global_bytes", "conflicts", "conflict_paths",
		"hub_connected", "status_at", "last_synced_at", "hub_unreachable_since", "hub_unreachable_notified",
	}
)

// syncMemberSelect reads a member with the agent fields of SyncMember.
const syncMemberSelect = "m.*, a.name AS agent_name, a.status AS agent_status, " +
	"a.sync_device_id AS agent_device_id, a.sync_hub_addresses AS agent_hub_addresses"

// isUniqueViolation reports whether err is a unique constraint violation, as
// SQLite and PostgreSQL word it.
func isUniqueViolation(err error) bool {
	msg := err.Error()
	return strings.Contains(msg, "UNIQUE constraint failed") || strings.Contains(msg, "duplicate key value")
}

// CreateGroup inserts the group and its hub member in one transaction.
func (r *gormSyncRepository) CreateGroup(ctx context.Context, group *db.SyncGroup, hub *db.SyncGroupMember) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Create(group).Error; err != nil {
			return fmt.Errorf("sync: create group: %w", err)
		}
		hub.GroupID = group.ID
		if err := tx.Create(hub).Error; err != nil {
			return fmt.Errorf("sync: create hub member: %w", err)
		}
		return nil
	})
}

// GetGroup retrieves a group by its UUID. Returns ErrNotFound if it does not exist.
func (r *gormSyncRepository) GetGroup(ctx context.Context, id uuid.UUID) (*db.SyncGroup, error) {
	var group db.SyncGroup
	if err := r.db.WithContext(ctx).First(&group, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("sync: get group: %w", err)
	}
	return &group, nil
}

// UpdateGroup saves the settings of a group, never its folder ID or password.
func (r *gormSyncRepository) UpdateGroup(ctx context.Context, group *db.SyncGroup) error {
	result := r.db.WithContext(ctx).Model(group).Select(syncGroupSettingsColumns).Updates(group)
	if result.Error != nil {
		return fmt.Errorf("sync: update group: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteGroup deletes a group and its members. The members are deleted
// explicitly rather than left to ON DELETE CASCADE, so the outcome does not
// depend on SQLite's foreign key enforcement being on.
func (r *gormSyncRepository) DeleteGroup(ctx context.Context, id uuid.UUID) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Delete(&db.SyncGroupMember{}, "group_id = ?", id).Error; err != nil {
			return fmt.Errorf("sync: delete group members: %w", err)
		}
		result := tx.Delete(&db.SyncGroup{}, "id = ?", id)
		if result.Error != nil {
			return fmt.Errorf("sync: delete group: %w", result.Error)
		}
		if result.RowsAffected == 0 {
			return ErrNotFound
		}
		return nil
	})
}

// ListGroups returns a page of groups ordered by name, and the total count.
func (r *gormSyncRepository) ListGroups(ctx context.Context, opts ListOptions) ([]db.SyncGroup, int64, error) {
	var total int64
	if err := r.db.WithContext(ctx).Model(&db.SyncGroup{}).Count(&total).Error; err != nil {
		return nil, 0, fmt.Errorf("sync: list groups count: %w", err)
	}
	var groups []db.SyncGroup
	if err := r.db.WithContext(ctx).
		Limit(opts.Limit).
		Offset(opts.Offset).
		Order("LOWER(name) ASC, id ASC").
		Find(&groups).Error; err != nil {
		return nil, 0, fmt.Errorf("sync: list groups: %w", err)
	}
	return groups, total, nil
}

// CreateMember adds a member. Returns ErrConflict when the agent is already a
// member of the group, or when a second hub is added.
func (r *gormSyncRepository) CreateMember(ctx context.Context, member *db.SyncGroupMember) error {
	if err := r.db.WithContext(ctx).Create(member).Error; err != nil {
		if isUniqueViolation(err) {
			return ErrConflict
		}
		return fmt.Errorf("sync: create member: %w", err)
	}
	return nil
}

// GetMember retrieves a member by its UUID. Returns ErrNotFound if it does not exist.
func (r *gormSyncRepository) GetMember(ctx context.Context, id uuid.UUID) (*db.SyncGroupMember, error) {
	var member db.SyncGroupMember
	if err := r.db.WithContext(ctx).First(&member, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("sync: get member: %w", err)
	}
	return &member, nil
}

// UpdateMember saves the settings of a member, never its status columns.
func (r *gormSyncRepository) UpdateMember(ctx context.Context, member *db.SyncGroupMember) error {
	result := r.db.WithContext(ctx).Model(member).Select(syncMemberSettingsColumns).Updates(member)
	if result.Error != nil {
		return fmt.Errorf("sync: update member: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// MarkBootstrapped sets bootstrapped on a member still at path. One statement,
// so a path change saved meanwhile cannot be undone or wrongly confirmed.
func (r *gormSyncRepository) MarkBootstrapped(ctx context.Context, id uuid.UUID, path string) (bool, error) {
	result := r.db.WithContext(ctx).Model(&db.SyncGroupMember{}).
		Where("id = ? AND path = ? AND bootstrapped = ?", id, path, false).
		Update("bootstrapped", true)
	if result.Error != nil {
		return false, fmt.Errorf("sync: mark member bootstrapped: %w", result.Error)
	}
	return result.RowsAffected > 0, nil
}

// DeleteMember deletes a member. Returns ErrNotFound if it does not exist.
func (r *gormSyncRepository) DeleteMember(ctx context.Context, id uuid.UUID) error {
	result := r.db.WithContext(ctx).Delete(&db.SyncGroupMember{}, "id = ?", id)
	if result.Error != nil {
		return fmt.Errorf("sync: delete member: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// ListMembers returns the members of the given groups with their agents: the
// hub of each group first, then its spokes by agent name. An agent in a sync
// group cannot be deleted, so the join never drops a member.
func (r *gormSyncRepository) ListMembers(ctx context.Context, groupIDs ...uuid.UUID) ([]SyncMember, error) {
	members := []SyncMember{}
	if len(groupIDs) == 0 {
		return members, nil
	}
	if err := r.db.WithContext(ctx).
		Table("sync_group_members m").
		Select(syncMemberSelect).
		Joins("INNER JOIN agents a ON a.id = m.agent_id AND a.deleted_at IS NULL").
		Where("m.group_id IN ?", groupIDs).
		Order(clauseHubFirst).
		Scan(&members).Error; err != nil {
		return nil, fmt.Errorf("sync: list members: %w", err)
	}
	return members, nil
}

// clauseHubFirst orders members by group, the hub first, then by agent name.
const clauseHubFirst = "m.group_id, CASE WHEN m.role = '" + filesync.RoleHub + "' THEN 0 ELSE 1 END, LOWER(a.name), m.id"

// ListMembersByAgent returns every membership of an agent.
func (r *gormSyncRepository) ListMembersByAgent(ctx context.Context, agentID uuid.UUID) ([]db.SyncGroupMember, error) {
	var members []db.SyncGroupMember
	if err := r.db.WithContext(ctx).Where("agent_id = ?", agentID).Order("id").Find(&members).Error; err != nil {
		return nil, fmt.Errorf("sync: list members by agent: %w", err)
	}
	return members, nil
}

// SaveMemberStatus writes the status columns of a member, never its settings.
func (r *gormSyncRepository) SaveMemberStatus(ctx context.Context, member *db.SyncGroupMember) error {
	result := r.db.WithContext(ctx).Model(member).Select(syncMemberStatusColumns).Updates(member)
	if result.Error != nil {
		return fmt.Errorf("sync: save member status: %w", result.Error)
	}
	if result.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// ListHubUnreachable returns the spokes of online agents that have been unable
// to reach their hub since before cutoff and were not notified yet.
func (r *gormSyncRepository) ListHubUnreachable(ctx context.Context, cutoff time.Time) ([]SyncMember, error) {
	var members []SyncMember
	if err := r.db.WithContext(ctx).
		Table("sync_group_members m").
		Select(syncMemberSelect).
		Joins("INNER JOIN agents a ON a.id = m.agent_id AND a.deleted_at IS NULL").
		Where("m.role = ? AND m.hub_unreachable_since < ? AND m.hub_unreachable_notified = ? AND a.status = ?",
			filesync.RoleSpoke, cutoff, false, "online").
		Order(clauseHubFirst).
		Scan(&members).Error; err != nil {
		return nil, fmt.Errorf("sync: list hub unreachable: %w", err)
	}
	return members, nil
}
