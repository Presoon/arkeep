DROP TABLE IF EXISTS sync_group_members;
DROP TABLE IF EXISTS sync_groups;
ALTER TABLE agents DROP COLUMN sync_hub_addresses;
ALTER TABLE agents DROP COLUMN sync_version;
ALTER TABLE agents DROP COLUMN sync_device_id;
