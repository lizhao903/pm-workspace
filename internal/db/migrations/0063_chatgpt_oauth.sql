-- Account label is public metadata. All tokens live in the vault.
ALTER TABLE agent_providers ADD COLUMN oauth_account TEXT NOT NULL DEFAULT '';
ALTER TABLE agent_providers ADD COLUMN oauth_connected INTEGER NOT NULL DEFAULT 0;
