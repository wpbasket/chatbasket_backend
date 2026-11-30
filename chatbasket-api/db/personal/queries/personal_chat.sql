-- ===========================================
-- Chat Queries for sqlc
-- ===========================================

-- name: CreateChat :one
INSERT INTO
    chats (
        id,
        participant_1_id,
        participant_2_id
    )
VALUES (
        $1,
        LEAST($2::uuid, $3::uuid),
        GREATEST($2::uuid, $3::uuid)
    )
ON CONFLICT (
    participant_1_id,
    participant_2_id
) DO
UPDATE
SET
    updated_at = now()
RETURNING
    *;

-- name: GetChatByParticipants :one
SELECT *
FROM chats
WHERE
    participant_1_id = LEAST($1::uuid, $2::uuid)
    AND participant_2_id = GREATEST($1::uuid, $2::uuid)
LIMIT 1;

-- name: GetUserChatsLite :many
-- Lite version: reads ONLY from chats table.
-- Profile hydration (name, username, avatar, privacy) is delegated
-- to the personalProfilePersonalChatProvider at the service layer.
SELECT
    c.id,
    c.participant_1_id,
    c.participant_2_id,
    c.p1_unread_count,
    c.p2_unread_count,
    c.p1_last_read_at,
    c.p2_last_read_at,
    c.p1_last_delivered_at,
    c.p2_last_delivered_at,
    c.p1_last_message_content,
    c.p2_last_message_content,
    c.p1_last_message_type,
    c.p2_last_message_type,
    c.last_message_created_at,
    c.created_at,
    c.updated_at,
    c.last_message_sender_id,
    c.last_message_id,
    (CASE
        WHEN c.participant_1_id = $1 THEN c.participant_2_id
        ELSE c.participant_1_id
    END)::UUID AS other_user_id,

-- Unread Count (From Metadata)
(CASE
    WHEN c.participant_1_id = $1 THEN c.p1_unread_count
    ELSE c.p2_unread_count
END)::INT AS unread_count,

-- Per-Participant Last Message Preview
(CASE
    WHEN c.participant_1_id = $1 THEN COALESCE(c.p1_last_message_content, '')
    ELSE COALESCE(c.p2_last_message_content, '')
END)::TEXT AS last_message_content,
(CASE
    WHEN c.participant_1_id = $1 THEN COALESCE(c.p1_last_message_type, '')
    ELSE COALESCE(c.p2_last_message_type, '')
END)::TEXT AS last_message_type,

-- Last Message Status (Calculated from chat metadata only)
(CASE
    WHEN c.last_message_created_at IS NULL THEN ''
    WHEN c.last_message_created_at <= (
        CASE
            WHEN c.participant_1_id = $1 THEN COALESCE(c.p2_last_read_at, '0001-01-01T00:00:00Z'::TIMESTAMPTZ)
            ELSE COALESCE(c.p1_last_read_at, '0001-01-01T00:00:00Z'::TIMESTAMPTZ)
        END
    ) THEN 'read'
    WHEN c.last_message_created_at <= (
        CASE
            WHEN c.participant_1_id = $1 THEN COALESCE(c.p2_last_delivered_at, '0001-01-01T00:00:00Z'::TIMESTAMPTZ)
            ELSE COALESCE(c.p1_last_delivered_at, '0001-01-01T00:00:00Z'::TIMESTAMPTZ)
        END
    ) THEN 'delivered'
    ELSE 'sent'
END)::TEXT AS last_message_status,
(CASE
    WHEN c.participant_1_id = $1 THEN COALESCE(c.p2_last_read_at, '0001-01-01T00:00:00Z'::TIMESTAMPTZ)
    ELSE COALESCE(c.p1_last_read_at, '0001-01-01T00:00:00Z'::TIMESTAMPTZ)
END)::TIMESTAMPTZ AS other_user_last_read_at,
(CASE
    WHEN c.participant_1_id = $1 THEN COALESCE(c.p2_last_delivered_at, '0001-01-01T00:00:00Z'::TIMESTAMPTZ)
    ELSE COALESCE(c.p1_last_delivered_at, '0001-01-01T00:00:00Z'::TIMESTAMPTZ)
END)::TIMESTAMPTZ AS other_user_last_delivered_at
FROM chats c
WHERE
    c.participant_1_id = $1
    OR c.participant_2_id = $1
ORDER BY c.updated_at DESC;

-- name: GetChatByID :one
SELECT * FROM chats WHERE id = $1 LIMIT 1;

-- name: GetChatByIDForNoKeyUpdate :one
SELECT * FROM chats WHERE id = $1 LIMIT 1 FOR NO KEY UPDATE;


-- ===========================================
-- Message Operations
-- ===========================================

-- name: CreateMessage :one
INSERT INTO
    messages (
        id,
        chat_id,
        sender_id,
        recipient_id,
        content,
        message_type,
        expires_at,
        synced_to_sender_primary,
        sender_session_id,
        delivered_to_recipient_primary,
        reply_to_message_id
    )
VALUES (
        $1,
        $2,
        $3,
        $4,
        $5,
        $6,
        $7,
        $8,
        $9,
        $10,
        $11
    )
RETURNING
    *;

-- name: GetMessageByID :one
SELECT * FROM messages WHERE id = $1 LIMIT 1;

-- name: CheckMessageExists :one
SELECT EXISTS(SELECT 1 FROM messages WHERE id = $1);

-- name: GetPendingMessagesForRecipient :many
SELECT *
FROM messages
WHERE
    recipient_id = $1
    AND deleted_by_recipient = FALSE
    AND expires_at > now()
    AND created_at >= sqlc.arg('session_created_at')
    AND (
        sqlc.narg('after_created_at')::timestamptz IS NULL
        OR (created_at, id) > (sqlc.narg('after_created_at'), sqlc.narg('after_message_id')::uuid)
    )
ORDER BY created_at ASC, id ASC
LIMIT $2;

-- name: GetPendingSenderSyncMessages :many
SELECT *
FROM messages
WHERE
    sender_id = $1
    AND deleted_by_sender = FALSE
    AND expires_at > now()
    AND created_at >= sqlc.arg('session_created_at')
    AND (
        sqlc.narg('after_created_at')::timestamptz IS NULL
        OR (created_at, id) > (sqlc.narg('after_created_at'), sqlc.narg('after_message_id')::uuid)
    )
ORDER BY created_at ASC, id ASC
LIMIT $2;


-- name: MarkMessagesDeliveredToRecipientBatch :many
UPDATE messages
SET
    delivered_to_recipient = TRUE
WHERE
    id = ANY(sqlc.arg('message_ids')::uuid[])
    AND recipient_id = $1
    AND delivered_to_recipient = FALSE
    AND expires_at > now()
RETURNING id, chat_id, sender_id, file_id, delivered_to_recipient_primary, synced_to_sender_primary, read_by_recipient, read_acked_by_sender, created_at;

-- name: MarkMessagesDeliveredToRecipientPrimaryBatch :many
UPDATE messages
SET
    delivered_to_recipient = TRUE,
    delivered_to_recipient_primary = TRUE
WHERE
    id = ANY(sqlc.arg('message_ids')::uuid[])
    AND recipient_id = $1
    AND delivered_to_recipient_primary = FALSE
    AND expires_at > now()
RETURNING id, chat_id, sender_id, file_id, delivered_to_recipient_primary, synced_to_sender_primary, read_by_recipient, read_acked_by_sender, created_at;

-- name: StripDeliveredMessagePayload :exec
UPDATE messages
SET
    content = '',
    file_id = NULL,
    file_name = NULL,
    file_size = NULL,
    file_mime_type = NULL,
    file_token_id = NULL,
    file_token_secret = NULL,
    file_token_expiry = NULL,
    thumbnail_file_id = NULL,
    thumbnail_token_id = NULL,
    thumbnail_token_secret = NULL
WHERE
    id = $1
    AND delivered_to_recipient_primary = TRUE
    AND synced_to_sender_primary = TRUE;

-- name: MarkMessagesSyncedToSenderPrimaryBatch :many
UPDATE messages
SET
    synced_to_sender_primary = TRUE
WHERE
    id = ANY(sqlc.arg('message_ids')::uuid[])
    AND sender_id = $1
    AND synced_to_sender_primary = FALSE
    AND expires_at > now()
RETURNING id, chat_id, sender_id, file_id, delivered_to_recipient_primary, synced_to_sender_primary, read_by_recipient, read_acked_by_sender, created_at;

-- name: DeleteMessage :exec
DELETE FROM messages WHERE id = $1;

-- name: UpdateMessageToUnsent :execrows
UPDATE messages
SET
    content = 'Message unsent',
    message_type = 'unsent'
WHERE
    id = $1
    AND message_type != 'unsent'
    AND read_by_recipient = FALSE
    AND expires_at > now();

-- name: UpdateMessagesToUnsentBatch :many
UPDATE messages
SET
    content = 'Message unsent',
    message_type = 'unsent'
WHERE
    id = ANY(sqlc.arg('message_ids')::uuid[])
    AND message_type != 'unsent'
    AND read_by_recipient = FALSE
    AND expires_at > now()
RETURNING id;

-- name: ClearMessagesFileFieldsBatch :exec
UPDATE messages
SET
    file_id = NULL,
    file_name = NULL,
    file_size = NULL,
    file_mime_type = NULL,
    file_token_id = NULL,
    file_token_secret = NULL,
    file_token_expiry = NULL,
    updated_at = now()
WHERE
    id = ANY(sqlc.arg('message_ids')::uuid[]);


-- name: MarkMessagesDeletedBySenderBatch :many
UPDATE messages
SET
    deleted_by_sender = TRUE,
    synced_to_sender_primary = TRUE,
    updated_at = now()
WHERE
    id = ANY(sqlc.arg('message_ids')::uuid[])
    AND sender_id = sqlc.arg('sender_id')
    AND deleted_by_sender = FALSE
RETURNING id, chat_id, sender_id, recipient_id, file_id, delivered_to_recipient_primary, synced_to_sender_primary, read_by_recipient, read_acked_by_sender;

-- name: MarkMessagesDeletedByRecipientBatch :many
UPDATE messages
SET
    deleted_by_recipient = TRUE,
    delivered_to_recipient_primary = TRUE,
    updated_at = now()
WHERE
    id = ANY(sqlc.arg('message_ids')::uuid[])
    AND recipient_id = sqlc.arg('recipient_id')
    AND deleted_by_recipient = FALSE
RETURNING id, chat_id, sender_id, recipient_id, file_id, delivered_to_recipient_primary, synced_to_sender_primary, read_by_recipient, read_acked_by_sender;

-- name: MarkMessagesAsRead :many
UPDATE messages
SET
    read_by_recipient = TRUE,
    read_at = now()
WHERE
    chat_id = $1
    AND recipient_id = $2
    AND id = ANY(sqlc.arg('message_ids')::uuid[])
    AND delivered_to_recipient = TRUE
    AND read_by_recipient = FALSE
    AND expires_at > now()
RETURNING id, read_at;

-- name: MarkMessagesReadAckedBySender :many
-- Scoped by the caller's sender_id and the IDs only, so the rows may come from
-- any chats. RETURNING chat_id gives each row's chat for the cleanup sweep.
UPDATE messages
SET
    read_acked_by_sender = TRUE
WHERE
    sender_id = $1
    AND id = ANY(sqlc.arg('message_ids')::uuid[])
    AND read_by_recipient = TRUE
    AND read_acked_by_sender = FALSE
    AND expires_at > now()
RETURNING id, chat_id, sender_id, file_id, delivered_to_recipient_primary, synced_to_sender_primary, read_by_recipient, read_acked_by_sender, created_at;

-- name: GetMessagesForMarkChatRead :many
SELECT
    id,
    chat_id,
    sender_id,
    recipient_id,
    read_by_recipient,
    read_at,
    read_acked_by_sender,
    created_at,
    expires_at
FROM messages
WHERE id = ANY(sqlc.arg('message_ids')::uuid[]);

-- name: GetMessagesForReadAckBatch :many
SELECT
    id,
    chat_id,
    sender_id,
    recipient_id,
    file_id,
    delivered_to_recipient_primary,
    synced_to_sender_primary,
    read_by_recipient,
    read_at,
    read_acked_by_sender,
    created_at,
    expires_at
FROM messages
WHERE id = ANY(sqlc.arg('message_ids')::uuid[]);

-- name: GetMessagesForAckAndReadBatch :many
SELECT
    id,
    chat_id,
    sender_id,
    recipient_id,
    file_id,
    delivered_to_recipient,
    delivered_to_recipient_primary,
    synced_to_sender_primary,
    read_by_recipient,
    read_acked_by_sender,
    read_at,
    created_at,
    expires_at
FROM messages
WHERE id = ANY(sqlc.arg('message_ids')::uuid[]);

-- name: GetMessagesForDeliveryAckBatch :many
SELECT
    id,
    chat_id,
    sender_id,
    recipient_id,
    file_id,
    delivered_to_recipient,
    delivered_to_recipient_primary,
    synced_to_sender_primary,
    read_by_recipient,
    read_at,
    read_acked_by_sender,
    created_at,
    expires_at
FROM messages
WHERE id = ANY(sqlc.arg('message_ids')::uuid[]);

-- name: GetMessagesForDeleteForMeBatch :many
SELECT
    id,
    chat_id,
    sender_id,
    recipient_id,
    file_id,
    delivered_to_recipient_primary,
    synced_to_sender_primary,
    read_by_recipient,
    read_acked_by_sender,
    deleted_by_sender,
    deleted_by_recipient,
    expires_at
FROM messages
WHERE
    id = ANY(sqlc.arg('message_ids')::uuid[]);

-- name: GetMessagesForUnsendBatch :many
SELECT
    id,
    chat_id,
    sender_id,
    recipient_id,
    message_type,
    file_id,
    read_by_recipient,
    expires_at
FROM messages
WHERE
    id = ANY(sqlc.arg('message_ids')::uuid[]);

-- name: CleanupFullyAcknowledgedReadMessagesInChat :exec
DELETE FROM messages
WHERE
    chat_id = $1
    AND read_by_recipient = TRUE
    AND read_acked_by_sender = TRUE
    AND delivered_to_recipient_primary = TRUE
    AND synced_to_sender_primary = TRUE
    AND file_id IS NULL;



-- name: GetChatMessages :many
SELECT *
FROM messages
WHERE
    chat_id = $1
    AND expires_at > now()
    AND created_at >= sqlc.arg('session_created_at')
    AND (
        (
            sender_id = sqlc.arg('user_id')::uuid
            AND deleted_by_sender = FALSE
        )
        OR (
            recipient_id = sqlc.arg('user_id')::uuid
            AND deleted_by_recipient = FALSE
        )
    )
    AND (
        sqlc.narg('after_created_at')::timestamptz IS NULL
        OR (created_at, id) > (sqlc.narg('after_created_at')::timestamptz, sqlc.narg('after_message_id')::uuid)
    )
ORDER BY created_at ASC, id ASC
LIMIT $2;



-- ===========================================
-- Messaging Eligibility Checks
-- ===========================================


-- name: IsChatParticipant :one
SELECT EXISTS (
        SELECT 1
        FROM chats
        WHERE
            id = $1::uuid
            AND (
                $2::uuid = participant_1_id
                OR $2::uuid = participant_2_id
            )
    );

-- ===========================================
-- File Messaging Operations
-- ===========================================

-- name: CreateMessageWithFile :one
INSERT INTO
    messages (
        id,
        chat_id,
        sender_id,
        recipient_id,
        content,
        message_type,
        file_id,
        file_name,
        file_size,
        file_mime_type,
        file_token_id,
        file_token_secret,
        file_token_expiry,
        expires_at,
        synced_to_sender_primary,
        sender_session_id,
        delivered_to_recipient_primary,
        reply_to_message_id
    )
VALUES (
        $1,
        $2,
        $3,
        $4,
        $5,
        $6,
        $7,
        $8,
        $9,
        $10,
        $11,
        $12,
        $13,
        $14,
        $15,
        $16,
        $17,
        $18
    )
RETURNING
    *;



-- ===========================================
-- Chat Status Update Operations (Phase 2b)
-- ===========================================

-- name: UpdateChatStatus :exec
UPDATE chats
SET
    p1_last_message_content = $2,
    p2_last_message_content = $2,
    last_message_created_at = $3,
    p1_last_message_type = $4,
    p2_last_message_type = $4,
    last_message_sender_id = $5,
    last_message_id = $6,
    p1_unread_count = CASE
        WHEN participant_1_id != $5 THEN p1_unread_count + 1
        ELSE p1_unread_count
    END,
    p2_unread_count = CASE
        WHEN participant_2_id != $5 THEN p2_unread_count + 1
        ELSE p2_unread_count
    END,
    updated_at = now()
WHERE
    id = $1;

-- name: UpdateChatUnsendPreview :exec
UPDATE chats
SET
    p1_last_message_content = 'Message unsent',
    p2_last_message_content = 'Message unsent',
    p1_last_message_type = 'unsent',
    p2_last_message_type = 'unsent',
    updated_at = now()
WHERE
    id = sqlc.arg ('id')
    AND last_message_id = sqlc.arg ('last_message_id');

-- name: UpdateChatUnsendPreviewBatch :exec
UPDATE chats
SET
    p1_last_message_content = 'Message unsent',
    p2_last_message_content = 'Message unsent',
    p1_last_message_type = 'unsent',
    p2_last_message_type = 'unsent',
    updated_at = now()
WHERE
    id = sqlc.arg('id')
    AND last_message_id = ANY(sqlc.arg('message_ids')::uuid[]);

-- name: UpdateChatUnsendDecrement :exec
UPDATE chats
SET
    p1_unread_count = CASE
        WHEN participant_1_id = sqlc.arg ('recipient_id') THEN GREATEST(
            0,
            p1_unread_count - sqlc.arg ('amount')::int
        )
        ELSE p1_unread_count
    END,
    p2_unread_count = CASE
        WHEN participant_2_id = sqlc.arg ('recipient_id') THEN GREATEST(
            0,
            p2_unread_count - sqlc.arg ('amount')::int
        )
        ELSE p2_unread_count
    END,
    updated_at = now()
WHERE
    id = sqlc.arg ('id');

-- name: ResetChatReadStatus :one
UPDATE chats
SET
    p1_unread_count = CASE
        WHEN participant_1_id = $2 THEN 0
        ELSE p1_unread_count
    END,
    p1_last_read_at = CASE
        WHEN participant_1_id = $2 THEN now()
        ELSE p1_last_read_at
    END,
    p2_unread_count = CASE
        WHEN participant_2_id = $2 THEN 0
        ELSE p2_unread_count
    END,
    p2_last_read_at = CASE
        WHEN participant_2_id = $2 THEN now()
        ELSE p2_last_read_at
    END,
    updated_at = now()
WHERE
    id = $1
    AND (
        participant_1_id = $2
        OR participant_2_id = $2
    )
RETURNING updated_at;

-- name: GetExpiredMessagesWithFiles :many
SELECT *
FROM messages
WHERE (
        expires_at < now()
        OR (
            delivered_to_recipient_primary = TRUE
            AND synced_to_sender_primary = TRUE
        )
    )
    AND file_id IS NOT NULL
    AND id > sqlc.arg('last_id')
ORDER BY id ASC
LIMIT $1;

-- ===========================================
-- Sync Action Operations
-- ===========================================

-- name: CreateUnsendSyncActions :execrows
INSERT INTO
    message_sync_actions (
        id,
        user_id,
        target_session_id,
        action_type,
        payload,
        created_at,
        updated_at
    )
SELECT
    uuidv7(),
    s.auth_user_id,
    s.id,
    sqlc.arg('action_type'),
    sqlc.arg('payload'),
    now(),
    now()
FROM sessions s
WHERE
    s.auth_user_id = sqlc.arg('user_id')
    AND s.expires_at > now()
    AND (
        sqlc.narg('exclude_session_id')::uuid IS NULL
        OR s.id <> sqlc.narg('exclude_session_id')::uuid
    );

-- name: CreateDeleteForMeSyncActions :execrows
INSERT INTO message_sync_actions (
    id,
    user_id,
    target_session_id,
    action_type,
    payload,
    created_at,
    updated_at
)
SELECT
    uuidv7(),
    s.auth_user_id,
    s.id,
    'delete_for_me',
    raw_payload::jsonb,
    now(),
    now()
FROM sessions s
CROSS JOIN unnest(sqlc.arg('payloads')::text[]) AS raw_payload
WHERE
    s.auth_user_id = sqlc.arg('user_id')
    AND s.expires_at > now()
    AND s.id <> sqlc.arg('exclude_session_id');

-- name: GetPendingSyncActions :many
SELECT *
FROM message_sync_actions
WHERE
    target_session_id = $1
    AND user_id = $2
ORDER BY created_at ASC
LIMIT $3;

-- name: ConsumeSyncAction :exec
DELETE FROM message_sync_actions
WHERE
    id = $1
    AND user_id = $2
    AND target_session_id = $3;


-- ===========================================
-- Per-Participant Preview Operations
-- ===========================================

-- name: ClearLastMessageForParticipantBatch :exec
-- Clears the last message preview for a specific participant across all matching chats (used by batch Delete for Me).
-- Only fires for chats where last_message_id matches any of the deleted messages.
UPDATE chats
SET
    p1_last_message_content = CASE
        WHEN participant_1_id = sqlc.arg ('user_id') THEN NULL
        ELSE p1_last_message_content
    END,
    p1_last_message_type = CASE
        WHEN participant_1_id = sqlc.arg ('user_id') THEN NULL
        ELSE p1_last_message_type
    END,
    p2_last_message_content = CASE
        WHEN participant_2_id = sqlc.arg ('user_id') THEN NULL
        ELSE p2_last_message_content
    END,
    p2_last_message_type = CASE
        WHEN participant_2_id = sqlc.arg ('user_id') THEN NULL
        ELSE p2_last_message_type
    END,
    updated_at = now()
WHERE
    last_message_id = ANY(sqlc.arg ('message_ids')::uuid[]);

-- name: UpdateChatLastDeliveredAt :exec
UPDATE chats
SET
    p1_last_delivered_at = CASE
        WHEN participant_1_id = sqlc.arg ('participant_id') THEN GREATEST(
            COALESCE(
                p1_last_delivered_at,
                '0001-01-01'::TIMESTAMPTZ
            ),
            sqlc.arg ('last_delivered_at')::TIMESTAMPTZ
        )
        ELSE p1_last_delivered_at
    END,
    p2_last_delivered_at = CASE
        WHEN participant_2_id = sqlc.arg ('participant_id') THEN GREATEST(
            COALESCE(
                p2_last_delivered_at,
                '0001-01-01'::TIMESTAMPTZ
            ),
            sqlc.arg ('last_delivered_at')::TIMESTAMPTZ
        )
        ELSE p2_last_delivered_at
    END,
    updated_at = now()
WHERE
    id = sqlc.arg ('chat_id');

-- ===========================================
-- Block Cleanup Operations (Background Worker)
-- ===========================================



-- name: GetMessagesWithFilesForBlockedUsers :many
-- Fetches messages with files for chats between blocked users for cleanup.
SELECT m.*
FROM messages m
INNER JOIN chats c ON m.chat_id = c.id
INNER JOIN user_blocks ub ON (
    (c.participant_1_id = ub.blocker_user_id AND c.participant_2_id = ub.blocked_user_id)
    OR
    (c.participant_1_id = ub.blocked_user_id AND c.participant_2_id = ub.blocker_user_id)
)
WHERE m.file_id IS NOT NULL
AND m.id > sqlc.arg('last_id')
ORDER BY m.id ASC
LIMIT sqlc.arg('limit');


-- name: UpsertHistorySync :one
INSERT INTO history_sync (
    id, user_id, session_id, chats_json, expires_at, created_at, updated_at
) VALUES (
    $1, $2, $3, $4, $5, now(), now()
)
ON CONFLICT (session_id) DO UPDATE SET
    id = EXCLUDED.id,
    chats_json = EXCLUDED.chats_json,
    payload = NULL,
    expires_at = EXCLUDED.expires_at,
    updated_at = now()
RETURNING id;

-- name: UploadHistorySyncPayload :execrows
UPDATE history_sync 
SET payload = $1, updated_at = now() 
WHERE id = $2 AND user_id = $3 AND expires_at > now();

-- name: GetHistorySyncForDownload :one
SELECT payload 
FROM history_sync 
WHERE id = $1 AND session_id = $2;

-- name: DeleteHistorySync :execrows
DELETE FROM history_sync
WHERE id = $1 AND user_id = $2 AND session_id = $3;



-- name: DeleteExpiredMessagesWithFilesBatch :execrows
-- Deletes exactly the expired rows whose IDs are supplied, after their files
-- have been removed from R2. TTL supersedes relay delivery.
DELETE FROM messages
WHERE id = ANY(sqlc.arg('message_ids')::uuid[])
  AND expires_at < now();

-- name: DeleteExpiredMessagesWithoutFilesBatch :execrows
-- Bounded cleanup batch: deletes expired messages without attached files.
-- Controlled from Go with a batch_size parameter and a time budget.
WITH batch AS (
  SELECT id FROM messages
  WHERE expires_at < now() AND file_id IS NULL
  FOR UPDATE SKIP LOCKED
  LIMIT sqlc.arg('batch_size')
)
DELETE FROM messages AS m
USING batch
WHERE m.id = batch.id;

-- name: DeleteFullyAcknowledgedMessagesWithoutFilesBatch :execrows
-- Bounded cleanup batch: deletes text-only messages fully acknowledged by both primaries, read, and read ACKed by sender.
-- Controlled from Go with a batch_size parameter and a time budget.
WITH batch AS (
  SELECT id FROM messages
  WHERE file_id IS NULL
    AND delivered_to_recipient_primary = TRUE
    AND synced_to_sender_primary = TRUE
    AND read_by_recipient = TRUE
    AND read_acked_by_sender = TRUE
  FOR UPDATE SKIP LOCKED
  LIMIT sqlc.arg('batch_size')
)
DELETE FROM messages AS m
USING batch
WHERE m.id = batch.id;

-- name: DeleteBlockedUserMessagesWithoutFilesBatch :execrows
-- Bounded cleanup batch: deletes no-file messages in chats between blocked users.
-- Controlled from Go with a batch_size parameter and a time budget.
WITH batch AS (
  SELECT m.id FROM messages m
  JOIN chats c ON m.chat_id = c.id
  JOIN user_blocks ub ON (
    (c.participant_1_id = ub.blocker_user_id AND c.participant_2_id = ub.blocked_user_id)
    OR (c.participant_1_id = ub.blocked_user_id AND c.participant_2_id = ub.blocker_user_id)
  )
  WHERE m.file_id IS NULL
  FOR UPDATE SKIP LOCKED
  LIMIT sqlc.arg('batch_size')
)
DELETE FROM messages AS m
USING batch
WHERE m.id = batch.id;

-- name: CleanupSyncActionsForBlockedUsersBatch :execrows
-- Bounded cleanup batch: deletes sync actions for chats between blocked users.
-- Controlled from Go with a batch_size parameter and a time budget.
WITH batch AS (
  SELECT msa.id FROM message_sync_actions msa
  JOIN chats c ON (msa.payload::jsonb->>'chatId')::uuid = c.id
  JOIN user_blocks ub ON (
    (c.participant_1_id = ub.blocker_user_id AND c.participant_2_id = ub.blocked_user_id)
    OR (c.participant_1_id = ub.blocked_user_id AND c.participant_2_id = ub.blocker_user_id)
  )
  FOR UPDATE SKIP LOCKED
  LIMIT sqlc.arg('batch_size')
)
DELETE FROM message_sync_actions AS msa
USING batch
WHERE msa.id = batch.id;

-- name: DeleteOldSyncActionsBatch :execrows
-- Bounded cleanup batch: deletes sync actions older than 30 days.
-- Controlled from Go with a batch_size parameter and a time budget.
WITH batch AS (
  SELECT id FROM message_sync_actions
  WHERE created_at < now() - INTERVAL '30 days'
  FOR UPDATE SKIP LOCKED
  LIMIT sqlc.arg('batch_size')
)
DELETE FROM message_sync_actions AS msa
USING batch
WHERE msa.id = batch.id;

-- name: DeleteExpiredHistorySyncBatch :execrows
-- Bounded cleanup batch: deletes expired history-sync records.
-- Controlled from Go with a batch_size parameter and a time budget.
WITH batch AS (
  SELECT id FROM history_sync
  WHERE expires_at < now()
  FOR UPDATE SKIP LOCKED
  LIMIT sqlc.arg('batch_size')
)
DELETE FROM history_sync AS hs
USING batch
WHERE hs.id = batch.id;

-- name: GetHistorySyncMeta :one
SELECT user_id, session_id, expires_at 
FROM history_sync 
WHERE id = $1;

-- name: GetHistorySyncRequest :one
SELECT session_id, chats_json, expires_at
FROM history_sync
WHERE id = $1 AND user_id = $2;

-- name: GetMessagesWithFilesByChatID :many
SELECT * FROM messages
WHERE chat_id = $1 AND file_id IS NOT NULL;

-- name: DeleteMessagesByChatID :exec
DELETE FROM messages WHERE chat_id = $1;

-- name: GetMessagesWithFilesForUserUnion :many
-- Single round-trip file discovery for account deletion.
-- One index-backed branch per side (never OR): the sent branch rides
-- idx_messages_files_sender_id, the received branch rides
-- idx_messages_files_recipient_id. The service advances each keyset cursor
-- independently (side column) and merges in memory (dedup by file_id).
-- The old single-query OR could not use an index and scanned while holding
-- chat row locks; disjoint sides (no self messages) make UNION ALL exact.
-- No outer ORDER BY: the service advances each side's cursor from the
-- side column, so row order across sides is irrelevant.
SELECT u.id, u.file_id, u.side FROM (
    (SELECT m1.id, m1.file_id, 'sent'::TEXT AS side
     FROM messages AS m1
     WHERE m1.sender_id = sqlc.arg('user_id')
       AND m1.file_id IS NOT NULL
       AND m1.id > sqlc.arg('last_sent_id')
     ORDER BY m1.id ASC
     LIMIT sqlc.arg('limit'))
    UNION ALL
    (SELECT m2.id, m2.file_id, 'received'::TEXT AS side
     FROM messages AS m2
     WHERE m2.recipient_id = sqlc.arg('user_id')
       AND m2.file_id IS NOT NULL
       AND m2.id > sqlc.arg('last_received_id')
     ORDER BY m2.id ASC
     LIMIT sqlc.arg('limit'))
) AS u;

-- name: LockUserChatsForUpdate :many
-- Acquires exclusive row-level locks on all chats involving the user to prevent concurrent message writes during account deletion
SELECT id
FROM chats
WHERE participant_1_id = $1 OR participant_2_id = $1
FOR UPDATE;

-- name: RecordMessageHistory :exec
-- Records message ID in the append-only partitioned history table for deduplication
INSERT INTO message_history (id, created_at)
VALUES ($1, $2)
ON CONFLICT (id, created_at) DO NOTHING;

-- name: CheckMessageHistoryExists :one
-- Checks whether a message ID has ever been recorded in the history/tombstone table
SELECT EXISTS (
    SELECT 1 FROM message_history WHERE id = $1
);

