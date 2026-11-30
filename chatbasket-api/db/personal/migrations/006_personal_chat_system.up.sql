-- +migrate Up

-- ======================================
-- Table: chats
--        Stores 1v1 chat metadata (not messages themselves)
-- ======================================
CREATE TABLE IF NOT EXISTS chats (
    id                                  UUID            PRIMARY KEY,  -- Go-generated UUID
    participant_1_id                    UUID            NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    participant_2_id                    UUID            NOT NULL REFERENCES users(id) ON DELETE CASCADE,

-- Unread Counts & Read Status
p1_unread_count INTEGER NOT NULL DEFAULT 0,
p2_unread_count INTEGER NOT NULL DEFAULT 0,
p1_last_read_at TIMESTAMPTZ,
p2_last_read_at TIMESTAMPTZ,

-- Per-Participant Delivery Timestamps (High-Water Mark)
p1_last_delivered_at TIMESTAMPTZ,
p2_last_delivered_at TIMESTAMPTZ,

-- Last Message Preview (Per-Participant, persistent even if message is deleted)
last_message_created_at             TIMESTAMPTZ,
    last_message_sender_id              UUID,
    last_message_id                     UUID,
    p1_last_message_content             TEXT,
    p2_last_message_content             TEXT,
    p1_last_message_type                TEXT,
    p2_last_message_type                TEXT,

    created_at                          TIMESTAMPTZ     NOT NULL,
    updated_at                          TIMESTAMPTZ     NOT NULL,
    CONSTRAINT chats_unique_pair UNIQUE(participant_1_id, participant_2_id),
    CONSTRAINT chats_no_self_chat CHECK (participant_1_id != participant_2_id),
    CONSTRAINT chats_ordered_pair CHECK (participant_1_id < participant_2_id)
);

-- Add comments for developer clarity
COMMENT ON COLUMN chats.p1_unread_count IS 'Unread count for participant_1_id';
COMMENT ON COLUMN chats.p2_unread_count IS 'Unread count for participant_2_id';
COMMENT ON COLUMN chats.p1_last_delivered_at IS 'Timestamp of the last message delivered to participant 1';
COMMENT ON COLUMN chats.p2_last_delivered_at IS 'Timestamp of the last message delivered to participant 2';
COMMENT ON COLUMN chats.last_message_id IS 'UUID of the message currently displayed as the preview';
COMMENT ON COLUMN chats.p1_last_message_content IS 'Last message preview content for participant_1';
COMMENT ON COLUMN chats.p2_last_message_content IS 'Last message preview content for participant_2';
COMMENT ON COLUMN chats.p1_last_message_type IS 'Last message type for participant_1 preview';
COMMENT ON COLUMN chats.p2_last_message_type IS 'Last message type for participant_2 preview';

-- Drop existing trigger if already present
DROP TRIGGER IF EXISTS chats_timestamps_trigger ON chats;

-- Attach auto timestamp trigger
CREATE TRIGGER chats_timestamps_trigger
BEFORE INSERT OR UPDATE ON chats
FOR EACH ROW
EXECUTE FUNCTION set_timestamps();

-- Explicit index for participant lookups
CREATE INDEX IF NOT EXISTS idx_chats_participant_1 ON chats (
    participant_1_id,
    created_at DESC
);

CREATE INDEX IF NOT EXISTS idx_chats_participant_2 ON chats (
    participant_2_id,
    created_at DESC
);
-- ======================================
-- End of chats table section
-- ======================================

-- ======================================
-- Table: messages
--        Temporary message relay storage (ephemeral)
-- ======================================
CREATE TABLE IF NOT EXISTS messages (
    id                                  UUID            PRIMARY KEY,  -- Go-generated UUID
    chat_id                             UUID            NOT NULL REFERENCES chats(id) ON DELETE CASCADE,
    sender_id                           UUID            NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    recipient_id                        UUID            NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    sender_session_id                   UUID            NOT NULL,     -- Which sender session authored this message. Set only from the session middleware at insert.

-- Message content (encrypted at device level in future E2EE phase)
content TEXT NOT NULL,
message_type TEXT NOT NULL DEFAULT 'text' CHECK (
    message_type IN (
        'text',
        'image',
        'video',
        'audio',
        'file',
        'unsent'
    )
),

-- Message Reply & Quoting
reply_to_message_id UUID,

-- File Attachment Fields
file_id TEXT,
file_name TEXT,
file_size BIGINT,
file_mime_type TEXT,
file_token_id TEXT,
file_token_secret TEXT,
file_token_expiry TIMESTAMPTZ,
thumbnail_file_id TEXT,
thumbnail_token_id TEXT,
thumbnail_token_secret TEXT,

-- Delivery tracking for primary-device-centric relay
delivered_to_recipient BOOLEAN NOT NULL DEFAULT FALSE,
delivered_to_recipient_primary BOOLEAN NOT NULL DEFAULT FALSE,
synced_to_sender_primary BOOLEAN NOT NULL DEFAULT FALSE,

-- Per-user deletion flags
deleted_by_sender BOOLEAN NOT NULL DEFAULT FALSE,
deleted_by_recipient BOOLEAN NOT NULL DEFAULT FALSE,

-- Retry and TTL management
delivery_attempts INTEGER NOT NULL DEFAULT 0,
expires_at TIMESTAMPTZ NOT NULL, -- 30-day TTL default
created_at TIMESTAMPTZ NOT NULL,
updated_at TIMESTAMPTZ NOT NULL,

-- Read receipt tracking
read_by_recipient BOOLEAN NOT NULL DEFAULT FALSE,
read_acked_by_sender BOOLEAN NOT NULL DEFAULT FALSE,
read_at TIMESTAMPTZ,
CONSTRAINT messages_valid_participants CHECK (sender_id != recipient_id),

-- File Attachment Constraints
CONSTRAINT messages_file_size_limit
        CHECK (file_size IS NULL OR file_size <= 104857600), -- 100MB limit
    -- 'text' has no file. Media types allow file_id to be NULL ONLY when
    -- payload is stripped upon delivery to both primaries. 'unsent' is allowed
    -- with or without a file.
    CONSTRAINT messages_file_type_validation
        CHECK (
            (message_type = 'text' AND file_id IS NULL) OR
            (message_type = 'unsent') OR
            (message_type IN ('image', 'video', 'audio', 'file') AND (
                file_id IS NOT NULL OR
                (delivered_to_recipient_primary = TRUE AND synced_to_sender_primary = TRUE)
            ))
        ),

    -- Lifecycle prerequisite check constraints
    CONSTRAINT chk_messages_read_prerequisite
        CHECK (read_by_recipient = FALSE OR delivered_to_recipient = TRUE),
    CONSTRAINT chk_messages_read_ack_prerequisite
        CHECK (read_acked_by_sender = FALSE OR read_by_recipient = TRUE)
);

-- Drop existing trigger if already present
DROP TRIGGER IF EXISTS messages_timestamps_trigger ON messages;

-- Attach auto timestamp trigger
CREATE TRIGGER messages_timestamps_trigger
BEFORE INSERT OR UPDATE ON messages
FOR EACH ROW
EXECUTE FUNCTION set_timestamps();

-- Index for pending delivery queries (critical for relay performance)
CREATE INDEX IF NOT EXISTS idx_messages_pending_delivery ON messages (
    recipient_id,
    delivered_to_recipient,
    expires_at
)
WHERE
    delivered_to_recipient = FALSE;

-- Index for sender primary sync queue
CREATE INDEX IF NOT EXISTS idx_messages_pending_sender_sync ON messages (
    sender_id,
    synced_to_sender_primary,
    expires_at
)
WHERE
    synced_to_sender_primary = FALSE;

-- Index for TTL cleanup job
CREATE INDEX IF NOT EXISTS idx_messages_expired ON messages (expires_at)
WHERE
    expires_at IS NOT NULL;

-- Index for chat history retrieval
CREATE INDEX IF NOT EXISTS idx_messages_chat_history ON messages (chat_id, created_at DESC);

-- Index for file cleanup
CREATE INDEX IF NOT EXISTS idx_messages_file_cleanup ON messages (file_id)
WHERE
    file_id IS NOT NULL;

-- Index for expired file tokens
CREATE INDEX IF NOT EXISTS idx_messages_expired_file_tokens ON messages (file_token_expiry)
WHERE
    file_id IS NOT NULL
    AND file_token_expiry IS NOT NULL;

-- Sender-side file scan for account deletion
CREATE INDEX IF NOT EXISTS idx_messages_files_sender_id
    ON messages (sender_id, id)
    WHERE file_id IS NOT NULL;

-- Recipient-side file scan for account deletion
CREATE INDEX IF NOT EXISTS idx_messages_files_recipient_id
    ON messages (recipient_id, id)
    WHERE file_id IS NOT NULL;

-- TTL-expired messages with no R2 file attached
CREATE INDEX IF NOT EXISTS idx_messages_expired_no_file
    ON messages (expires_at)
    WHERE file_id IS NULL;

-- Fully-acknowledged text-only messages (both primary devices confirmed delivery and read)
CREATE INDEX IF NOT EXISTS idx_messages_ack_no_file
    ON messages (created_at)
    WHERE file_id IS NULL
      AND delivered_to_recipient_primary = TRUE
      AND synced_to_sender_primary = TRUE
      AND read_by_recipient = TRUE
      AND read_acked_by_sender = TRUE;

-- Messages in a blocked-user chat with no R2 file attached
CREATE INDEX IF NOT EXISTS idx_messages_chat_no_file
    ON messages (chat_id)
    WHERE file_id IS NULL;

-- Partial index for fast unread message lookups
CREATE INDEX IF NOT EXISTS idx_messages_unread
    ON messages (chat_id, recipient_id, read_by_recipient)
    WHERE read_by_recipient = FALSE;

-- Partial index for fast sender read-receipt catchup
CREATE INDEX IF NOT EXISTS idx_messages_read_unacked
    ON messages (chat_id, sender_id, read_by_recipient, read_acked_by_sender)
    WHERE read_by_recipient = TRUE AND read_acked_by_sender = FALSE;

-- Composite keyset indexes for high-performance (created_at ASC, id ASC) seek pagination on pending messages
CREATE INDEX IF NOT EXISTS idx_messages_recipient_keyset
    ON messages (recipient_id, created_at ASC, id ASC)
    WHERE deleted_by_recipient = FALSE;

CREATE INDEX IF NOT EXISTS idx_messages_sender_keyset
    ON messages (sender_id, created_at ASC, id ASC)
    WHERE deleted_by_sender = FALSE;

-- Composite keyset index for high-performance (created_at ASC, id ASC) seek pagination on chat messages
CREATE INDEX IF NOT EXISTS idx_messages_chat_keyset
    ON messages (chat_id, created_at ASC, id ASC);

-- ======================================
-- End of messages table section
-- ======================================

-- ======================================
-- Table: message_sync_actions
--        Relay for cross-device synchronization (unsend, delete_for_me)
-- ======================================
CREATE TABLE IF NOT EXISTS message_sync_actions (
    id UUID PRIMARY KEY,
    user_id UUID NOT NULL,
    action_type TEXT NOT NULL,
    payload JSONB NOT NULL,
    target_session_id UUID NOT NULL,
    created_at TIMESTAMPTZ NOT NULL,
    updated_at TIMESTAMPTZ NOT NULL,
    CONSTRAINT fk_sync_actions_user FOREIGN KEY (user_id) REFERENCES users (id) ON DELETE CASCADE,
    CONSTRAINT fk_sync_actions_target_session FOREIGN KEY (target_session_id) REFERENCES sessions (id) ON DELETE CASCADE,
    CONSTRAINT ck_sync_action_type CHECK (
        action_type IN ('unsend', 'delete_for_me')
    )
);

-- Drop existing trigger if already present
DROP TRIGGER IF EXISTS sync_actions_timestamps_trigger ON message_sync_actions;

-- Attach auto timestamp trigger
CREATE TRIGGER sync_actions_timestamps_trigger
BEFORE INSERT OR UPDATE ON message_sync_actions
FOR EACH ROW
EXECUTE FUNCTION set_timestamps();

-- Index for fetching pending actions for a specific session
CREATE INDEX IF NOT EXISTS idx_sync_actions_session_pending ON message_sync_actions (
    target_session_id,
    created_at
);

-- Old cross-device sync actions (30-day retention rule)
CREATE INDEX IF NOT EXISTS idx_sync_actions_created_at
    ON message_sync_actions (created_at);

-- Blocked-user sync actions payload chatId lookups (expression index)
CREATE INDEX IF NOT EXISTS idx_sync_actions_payload_chat_id
    ON message_sync_actions (((payload->>'chatId')::uuid));

-- ======================================
-- End of message_sync_actions table section
-- ======================================

-- ======================================
-- End of migration: Chat System (Consolidated)
-- ======================================