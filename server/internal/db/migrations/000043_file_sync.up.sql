-- Migration: 000043_file_sync
-- File sync (ADR 0018): directories kept in sync between agents by Syncthing,
-- in a hub-and-spoke layout. A sync group has exactly one hub, an agent that
-- stores an encrypted copy and is the only member that accepts connections,
-- and any number of spokes, agents holding the files in plain text at a path.
--
-- agents.sync_* are what an agent advertises when it registers with file sync
-- enabled: its Syncthing device ID and version, and the addresses spokes dial
-- it at when it was started as a hub. All empty for an agent without it.
ALTER TABLE agents ADD COLUMN sync_device_id TEXT NOT NULL DEFAULT '';
ALTER TABLE agents ADD COLUMN sync_version TEXT NOT NULL DEFAULT '';
ALTER TABLE agents ADD COLUMN sync_hub_addresses TEXT NOT NULL DEFAULT '';

-- password encrypts the folder towards the hub: an EncryptedString, never
-- returned by the API (ADR 0007). folder_id is the Syncthing folder ID shared
-- by every member, generated once and never changed.
CREATE TABLE IF NOT EXISTS sync_groups (
    id               TEXT      NOT NULL PRIMARY KEY,
    created_at       TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at       TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    name             TEXT      NOT NULL,
    folder_id        TEXT      NOT NULL,
    password         TEXT      NOT NULL,
    paused           BOOLEAN   NOT NULL DEFAULT false,
    ignore_patterns  TEXT      NOT NULL DEFAULT '[]',
    versioning_days  INTEGER   NOT NULL DEFAULT 0
);
CREATE UNIQUE INDEX IF NOT EXISTS idx_sync_groups_folder_id ON sync_groups (folder_id);

-- One row per agent in a group: its settings, then the last status the agent
-- reported for the folder. Deleting a group drops its members; an agent that
-- is still a member cannot be deleted (the API refuses it).
CREATE TABLE IF NOT EXISTS sync_group_members (
    id                        TEXT      NOT NULL PRIMARY KEY,
    created_at                TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    updated_at                TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    group_id                  TEXT      NOT NULL,
    agent_id                  TEXT      NOT NULL,
    role                      TEXT      NOT NULL,
    path                      TEXT      NOT NULL DEFAULT '',
    mode                      TEXT      NOT NULL DEFAULT 'sendreceive',
    bootstrapped              BOOLEAN   NOT NULL DEFAULT false,
    allow_existing            BOOLEAN   NOT NULL DEFAULT false,
    state                     TEXT      NOT NULL DEFAULT '',
    error                     TEXT      NOT NULL DEFAULT '',
    need_items                BIGINT    NOT NULL DEFAULT 0,
    need_bytes                BIGINT    NOT NULL DEFAULT 0,
    global_bytes              BIGINT    NOT NULL DEFAULT 0,
    conflicts                 INTEGER   NOT NULL DEFAULT 0,
    conflict_paths            TEXT      NOT NULL DEFAULT '[]',
    hub_connected             BOOLEAN   NOT NULL DEFAULT false,
    status_at                 TIMESTAMP,
    last_synced_at            TIMESTAMP,
    hub_unreachable_since     TIMESTAMP,
    hub_unreachable_notified  BOOLEAN   NOT NULL DEFAULT false,

    CONSTRAINT fk_sync_group_members_group  FOREIGN KEY (group_id) REFERENCES sync_groups (id) ON DELETE CASCADE,
    CONSTRAINT fk_sync_group_members_agent  FOREIGN KEY (agent_id) REFERENCES agents      (id),
    CONSTRAINT sync_group_members_role_check CHECK (role IN ('hub', 'spoke')),
    CONSTRAINT sync_group_members_mode_check CHECK (mode IN ('sendreceive', 'sendonly', 'receiveonly')),
    CONSTRAINT uq_sync_group_members_group_agent UNIQUE (group_id, agent_id)
);
-- A group has at most one hub.
CREATE UNIQUE INDEX IF NOT EXISTS uq_sync_group_members_hub ON sync_group_members (group_id) WHERE role = 'hub';
CREATE INDEX IF NOT EXISTS idx_sync_group_members_agent_id ON sync_group_members (agent_id);
