package store

const initialSchemaSQL = `
CREATE TABLE IF NOT EXISTS schema_migrations (
	version INTEGER PRIMARY KEY,
	applied_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS conversations (
	id TEXT PRIMARY KEY,
	owner TEXT NOT NULL,
	title TEXT NOT NULL,
	title_source TEXT NOT NULL CHECK (title_source IN ('auto', 'manual')),
	origin TEXT NOT NULL CHECK (origin IN ('web', 'api', 'voice_delegation', 'voice_live', 'bridge')),
	voice_satellite_id TEXT,
	agent_file_path TEXT,
	model_override TEXT,
	thinking_level TEXT NOT NULL DEFAULT 'normal' CHECK (thinking_level IN ('quick', 'normal', 'deep', 'off')),
	group_reply_mode TEXT NOT NULL DEFAULT 'auto' CHECK (group_reply_mode IN ('auto', 'mentions_only')),
	archived_at TEXT,
	created_at TEXT NOT NULL,
	updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS participants (
	conversation_id TEXT NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
	member_id TEXT NOT NULL,
	added_by TEXT,
	added_at TEXT NOT NULL,
	last_read_message_id INTEGER,
	muted INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (conversation_id, member_id)
);

CREATE INDEX IF NOT EXISTS idx_participants_member ON participants(member_id, conversation_id);

CREATE TABLE IF NOT EXISTS messages (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	conversation_id TEXT NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
	sender_kind TEXT NOT NULL CHECK (sender_kind IN ('member', 'outside', 'agent', 'system')),
	sender_id TEXT,
	sender_display_name TEXT NOT NULL,
	body_markdown TEXT NOT NULL,
	tool_summary_json TEXT,
	event_kind TEXT CHECK (event_kind IS NULL OR event_kind IN ('browser_help_request', 'browser_drive_started', 'browser_drive_ended')),
	sent_to_agent INTEGER NOT NULL DEFAULT 1,
	source_platform TEXT,
	source_external_user_id TEXT,
	source_message_id TEXT,
	created_at TEXT NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_messages_conversation_id ON messages(conversation_id, id);

CREATE UNIQUE INDEX IF NOT EXISTS idx_messages_source_unique
	ON messages(source_platform, source_message_id)
	WHERE source_platform IS NOT NULL AND source_message_id IS NOT NULL;

CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(
	body_markdown,
	content='messages',
	content_rowid='id'
);

CREATE TRIGGER IF NOT EXISTS messages_fts_ai AFTER INSERT ON messages BEGIN
	INSERT INTO messages_fts(rowid, body_markdown) VALUES (new.id, new.body_markdown);
END;

CREATE TRIGGER IF NOT EXISTS messages_fts_ad AFTER DELETE ON messages BEGIN
	INSERT INTO messages_fts(messages_fts, rowid, body_markdown) VALUES ('delete', old.id, old.body_markdown);
END;

CREATE TRIGGER IF NOT EXISTS messages_fts_au AFTER UPDATE OF body_markdown ON messages BEGIN
	INSERT INTO messages_fts(messages_fts, rowid, body_markdown) VALUES ('delete', old.id, old.body_markdown);
	INSERT INTO messages_fts(rowid, body_markdown) VALUES (new.id, new.body_markdown);
END;

CREATE VIRTUAL TABLE IF NOT EXISTS conversations_fts USING fts5(
	title,
	content='conversations',
	content_rowid='rowid'
);

CREATE TRIGGER IF NOT EXISTS conversations_fts_ai AFTER INSERT ON conversations BEGIN
	INSERT INTO conversations_fts(rowid, title) VALUES (new.rowid, new.title);
END;

CREATE TRIGGER IF NOT EXISTS conversations_fts_ad AFTER DELETE ON conversations BEGIN
	INSERT INTO conversations_fts(conversations_fts, rowid, title) VALUES ('delete', old.rowid, old.title);
END;

CREATE TRIGGER IF NOT EXISTS conversations_fts_au AFTER UPDATE OF title ON conversations BEGIN
	INSERT INTO conversations_fts(conversations_fts, rowid, title) VALUES ('delete', old.rowid, old.title);
	INSERT INTO conversations_fts(rowid, title) VALUES (new.rowid, new.title);
END;

CREATE TABLE IF NOT EXISTS attachments (
	id TEXT PRIMARY KEY,
	conversation_id TEXT REFERENCES conversations(id) ON DELETE CASCADE,
	message_id INTEGER REFERENCES messages(id) ON DELETE CASCADE,
	uploaded_by TEXT NOT NULL,
	mime_type TEXT NOT NULL,
	size_bytes INTEGER NOT NULL,
	storage_path TEXT NOT NULL,
	created_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS auth_sessions (
	id_hash TEXT PRIMARY KEY,
	member_id TEXT NOT NULL,
	created_at TEXT NOT NULL,
	last_seen_at TEXT NOT NULL,
	expires_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS api_tokens (
	id TEXT PRIMARY KEY,
	token_hash TEXT NOT NULL UNIQUE,
	name TEXT NOT NULL,
	kind TEXT NOT NULL CHECK (kind IN ('member', 'bridge')),
	member_id TEXT,
	platform TEXT,
	created_at TEXT NOT NULL,
	last_used_at TEXT,
	revoked_at TEXT
);

CREATE TABLE IF NOT EXISTS push_subscriptions (
	id TEXT PRIMARY KEY,
	member_id TEXT NOT NULL,
	label TEXT NOT NULL,
	endpoint TEXT NOT NULL UNIQUE,
	p256dh TEXT NOT NULL,
	auth TEXT NOT NULL,
	created_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS gateway_state (
	key TEXT PRIMARY KEY,
	value TEXT NOT NULL,
	updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS voice_tasks (
	id TEXT PRIMARY KEY,
	conversation_id TEXT NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
	satellite_id TEXT,
	status TEXT NOT NULL CHECK (status IN ('waiting_for_model', 'running', 'needs_browser', 'completed', 'failed', 'aborted')),
	summary TEXT,
	created_at TEXT NOT NULL,
	completed_at TEXT
);

CREATE TABLE IF NOT EXISTS research_tasks (
	conversation_id TEXT PRIMARY KEY REFERENCES conversations(id) ON DELETE CASCADE,
	requested_by TEXT NOT NULL,
	status TEXT NOT NULL CHECK (status IN ('running', 'needs_browser', 'completed', 'failed', 'cancelled')),
	restarts INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL,
	completed_at TEXT
);

CREATE TABLE IF NOT EXISTS notification_settings (
	member_id TEXT PRIMARY KEY,
	channels TEXT NOT NULL DEFAULT '',
	satellite_id TEXT NOT NULL DEFAULT '',
	conversation_id TEXT REFERENCES conversations(id) ON DELETE SET NULL,
	updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS thinking_preferences (
	member_id TEXT NOT NULL,
	model TEXT NOT NULL,
	last_used TEXT NOT NULL DEFAULT '',
	default_level TEXT NOT NULL DEFAULT '',
	updated_at TEXT NOT NULL,
	PRIMARY KEY (member_id, model)
);

-- NULL and '' mean that the Member keeps the configured default.
CREATE TABLE IF NOT EXISTS model_menu_preferences (
	member_id TEXT NOT NULL,
	model TEXT NOT NULL,
	label TEXT NOT NULL DEFAULT '',
	shown INTEGER,
	position INTEGER,
	updated_at TEXT NOT NULL,
	PRIMARY KEY (member_id, model)
);

CREATE TABLE IF NOT EXISTS voice_bindings (
	ha_conversation_id TEXT PRIMARY KEY,
	satellite_id TEXT,
	conversation_id TEXT NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
	is_stub INTEGER NOT NULL DEFAULT 0,
	updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS external_accounts (
	platform TEXT NOT NULL,
	external_user_id TEXT NOT NULL,
	member_id TEXT NOT NULL,
	created_at TEXT NOT NULL,
	PRIMARY KEY (platform, external_user_id)
);

CREATE TABLE IF NOT EXISTS conversation_links (
	platform TEXT NOT NULL,
	external_channel_id TEXT NOT NULL,
	conversation_id TEXT NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
	created_at TEXT NOT NULL,
	PRIMARY KEY (platform, external_channel_id)
);

CREATE TABLE IF NOT EXISTS conversation_branches (
	conversation_id TEXT PRIMARY KEY REFERENCES conversations(id) ON DELETE CASCADE,
	source_id TEXT REFERENCES conversations(id) ON DELETE SET NULL,
	last_copied_message_id INTEGER NOT NULL
);

CREATE INDEX IF NOT EXISTS idx_conversation_branches_source ON conversation_branches(source_id);
`
