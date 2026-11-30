package personal_chat

import (
	"chatbasket-api/internal/modules/personal/personal_chat/internal/personal_chat_store"
	"chatbasket-api/internal/platform/kit"
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// TestMarkChatRead_ReturnsFreshReadAt pins the chat-level readAt contract on a
// real database: the value must be the timestamp ResetChatReadStatus wrote, not
// the chat row's updated_at captured before the transaction started.
func TestMarkChatRead_ReturnsFreshReadAt(t *testing.T) {
	ctx, pool := newLivePool(t, 30*time.Second)

	chatID := uuid.New()
	msgID := uuid.New()

	u1, u2 := insertLiveUsers(t, ctx, pool, "MR", "mr-")

	_, err := pool.Exec(ctx, `
		INSERT INTO chats (id, participant_1_id, participant_2_id, created_at, updated_at)
		VALUES ($1, $2, $3, now(), now())`, chatID, u1, u2)
	require.NoError(t, err)

	_, err = pool.Exec(ctx, `
		INSERT INTO messages (
			id, chat_id, sender_id, recipient_id, content, message_type,
			sender_session_id,
			delivered_to_recipient, delivered_to_recipient_primary, synced_to_sender_primary,
			read_by_recipient, read_acked_by_sender,
			deleted_by_sender, deleted_by_recipient,
			expires_at, created_at, updated_at
		) VALUES (
			$1, $2, $3, $4, 'hello', 'text',
			$5,
			TRUE, TRUE, TRUE,
			FALSE, FALSE,
			FALSE, FALSE,
			now() + interval '1 day', now(), now()
		)`, msgID, chatID, u1, u2, uuid.New())
	require.NoError(t, err)

	defer func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM messages WHERE chat_id = $1`, chatID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM chats WHERE id = $1`, chatID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id IN ($1, $2)`, u1, u2)
		_, _ = pool.Exec(context.Background(), `DELETE FROM auth_users WHERE id IN ($1, $2)`, u1, u2)
	}()

	// Snapshot the value the old implementation used to return.
	var staleUpdatedAt time.Time
	require.NoError(t, pool.QueryRow(ctx, `SELECT updated_at FROM chats WHERE id = $1`, chatID).Scan(&staleUpdatedAt))

	store := personal_chat_store.New(pool)
	svc := &chatService{
		Pool:            pool,
		PostgresQuerier: store,
		PostgresQueries: store,
		PendingUploads:  &mockPendingUploadsChat{},
	}

	out, err := svc.MarkChatRead(ctx, &MarkChatReadPayload{
		MessageIDs: []string{msgID.String()},
	}, kit.UserId{UuidUserId: u1, StringUserId: u1.String()}, true)
	require.NoError(t, err)
	require.Equal(t, chatID, out.ChatID)
	require.Equal(t, u2, out.OtherUserID)
	require.False(t, out.ReadAt.IsZero())

	returned := out.ReadAt

	var lastReadAt time.Time
	require.NoError(t, pool.QueryRow(ctx, `SELECT p1_last_read_at FROM chats WHERE id = $1`, chatID).Scan(&lastReadAt))

	require.True(t, returned.Equal(lastReadAt),
		"readAt must equal the timestamp ResetChatReadStatus wrote (db=%s returned=%s)", lastReadAt, returned)
	require.True(t, returned.After(staleUpdatedAt),
		"readAt must be newer than the pre-transaction updated_at (before=%s returned=%s)", staleUpdatedAt, returned)
}

func TestDeleteMessageForMe_LiveDBBatchExecution(t *testing.T) {
	ctx, pool := newLivePool(t, 60*time.Second)

	chatID := uuid.New()

	u1, u2 := insertLiveUsers(t, ctx, pool, "Live", "")
	u1CallerSess := insertLiveSession(t, ctx, pool, u1, false)
	_ = insertLiveSession(t, ctx, pool, u1, true) // second session that receives delete_for_me sync action
	u2CallerSess := insertLiveSession(t, ctx, pool, u2, false)
	_ = insertLiveSession(t, ctx, pool, u2, true) // second session that receives delete_for_me sync action

	_, err := pool.Exec(ctx, `
		INSERT INTO chats (id, participant_1_id, participant_2_id, p1_last_message_content, p1_last_message_type, p2_last_message_content, p2_last_message_type, created_at, updated_at)
		VALUES ($1, $2, $3, 'preview 1', 'text', 'preview 2', 'text', now(), now());
	`, chatID, u1, u2)
	require.NoError(t, err)

	defer func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM message_sync_actions WHERE user_id IN ($1, $2)`, u1, u2)
		_, _ = pool.Exec(context.Background(), `DELETE FROM messages WHERE chat_id = $1`, chatID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM chats WHERE id = $1`, chatID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM sessions WHERE auth_user_id IN ($1, $2)`, u1, u2)
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id IN ($1, $2)`, u1, u2)
		_, _ = pool.Exec(context.Background(), `DELETE FROM auth_users WHERE id IN ($1, $2)`, u1, u2)
	}()

	const totalMessages = 100
	messageIDs := make([]uuid.UUID, totalMessages)
	for i := 0; i < totalMessages; i++ {
		msgID := uuid.New()
		messageIDs[i] = msgID

		sender := u1
		recipient := u2
		if i%2 == 1 {
			sender = u2
			recipient = u1
		}

		_, err = pool.Exec(ctx, `
			INSERT INTO messages (
				id, chat_id, sender_id, recipient_id, content, message_type,
				sender_session_id,
				delivered_to_recipient_primary, synced_to_sender_primary,
				deleted_by_sender, deleted_by_recipient,
				expires_at, created_at, updated_at
			) VALUES (
				$1, $2, $3, $4, 'test content', 'text',
				$5,
				TRUE, TRUE,
				FALSE, FALSE,
				now() + interval '1 day', now(), now()
			);
		`, msgID, chatID, sender, recipient, uuid.New())
		require.NoError(t, err)
	}

	// Link last_message_id on chat
	_, err = pool.Exec(ctx, `UPDATE chats SET last_message_id = $1 WHERE id = $2`, messageIDs[totalMessages-1], chatID)
	require.NoError(t, err)

	store := personal_chat_store.New(pool)
	svc := &chatService{
		PostgresQuerier: store,
		PostgresQueries: store,
		Pool:            pool,
		PendingUploads:  &mockPendingUploadsChat{},
	}

	start := time.Now()
	_, err = svc.DeleteMessageForMe(ctx, messageIDs, kit.UserId{UuidUserId: u1, StringUserId: u1.String()}, u1CallerSess)
	duration := time.Since(start)
	require.NoError(t, err)

	t.Logf(">>> 100-message batch DeleteMessageForMe execution time over Postgres DB: %v <<<", duration)
	require.Less(t, duration, 10*time.Second, "Batch execution must finish in under 10 seconds over remote Postgres DB")

	// 1. Verify sender soft deletes (50 rows)
	var senderDeletedCount int
	err = pool.QueryRow(ctx, `SELECT count(*) FROM messages WHERE id = ANY($1) AND sender_id = $2 AND deleted_by_sender = TRUE`, messageIDs, u1).Scan(&senderDeletedCount)
	require.NoError(t, err)
	require.Equal(t, 50, senderDeletedCount)

	// 2. Verify recipient soft deletes (50 rows)
	var recipientDeletedCount int
	err = pool.QueryRow(ctx, `SELECT count(*) FROM messages WHERE id = ANY($1) AND recipient_id = $2 AND deleted_by_recipient = TRUE`, messageIDs, u1).Scan(&recipientDeletedCount)
	require.NoError(t, err)
	require.Equal(t, 50, recipientDeletedCount)

	// 3. Verify chat preview cleared for u1, preserved for u2
	var p1Content, p2Content *string
	err = pool.QueryRow(ctx, `SELECT p1_last_message_content, p2_last_message_content FROM chats WHERE id = $1`, chatID).Scan(&p1Content, &p2Content)
	require.NoError(t, err)
	require.Nil(t, p1Content)
	require.NotNil(t, p2Content)
	require.Equal(t, "preview 2", *p2Content)

	// 4. Verify 1 grouped sync action created for u1 carrying chatId and all 100 messageIds
	var syncActionCount int
	err = pool.QueryRow(ctx, `SELECT count(*) FROM message_sync_actions WHERE user_id = $1 AND action_type = 'delete_for_me'`, u1).Scan(&syncActionCount)
	require.NoError(t, err)
	require.Equal(t, 1, syncActionCount)

	// 5. Verify grouped JSONB payload format
	var rawPayload []byte
	err = pool.QueryRow(ctx, `SELECT payload FROM message_sync_actions WHERE user_id = $1 AND action_type = 'delete_for_me' LIMIT 1`, u1).Scan(&rawPayload)
	require.NoError(t, err)
	t.Logf("Raw payload: %s", string(rawPayload))

	var sap SyncActionPayload
	err = json.Unmarshal(rawPayload, &sap)
	require.NoError(t, err)
	require.Equal(t, chatID.String(), sap.ChatID)
	require.Len(t, sap.MessageIDs, totalMessages)
	expectedStrIDs := make([]string, totalMessages)
	for i, id := range messageIDs {
		expectedStrIDs[i] = id.String()
	}
	require.ElementsMatch(t, expectedStrIDs, sap.MessageIDs)

	// 6. Test Idempotency: Second DeleteMessageForMe by u1 should be a no-op (0 new sync actions, 0 errors)
	_, err = svc.DeleteMessageForMe(ctx, messageIDs, kit.UserId{UuidUserId: u1, StringUserId: u1.String()}, u1CallerSess)
	require.NoError(t, err)

	var u1SyncAfterRepeat int
	err = pool.QueryRow(ctx, `SELECT count(*) FROM message_sync_actions WHERE user_id = $1 AND action_type = 'delete_for_me'`, u1).Scan(&u1SyncAfterRepeat)
	require.NoError(t, err)
	require.Equal(t, 1, u1SyncAfterRepeat, "Repeated delete by u1 must not create duplicate sync actions")

	// 7. Delete by u2 (second participant)
	_, err = svc.DeleteMessageForMe(ctx, messageIDs, kit.UserId{UuidUserId: u2, StringUserId: u2.String()}, u2CallerSess)
	require.NoError(t, err)

	var u2SyncCount int
	err = pool.QueryRow(ctx, `SELECT count(*) FROM message_sync_actions WHERE user_id = $1 AND action_type = 'delete_for_me'`, u2).Scan(&u2SyncCount)
	require.NoError(t, err)
	require.Equal(t, 1, u2SyncCount, "u2 delete must create 1 grouped sync action")

	// Both participants have now deleted: verify all messages have both flags = true
	var bothDeletedCount int
	err = pool.QueryRow(ctx, `SELECT count(*) FROM messages WHERE id = ANY($1) AND deleted_by_sender = TRUE AND deleted_by_recipient = TRUE`, messageIDs).Scan(&bothDeletedCount)
	require.NoError(t, err)
	require.Equal(t, 100, bothDeletedCount, "All 100 messages must have deleted_by_sender=TRUE and deleted_by_recipient=TRUE")

	// 8. Test Idempotency for u2: Repeat call by u2 is a no-op
	_, err = svc.DeleteMessageForMe(ctx, messageIDs, kit.UserId{UuidUserId: u2, StringUserId: u2.String()}, u2CallerSess)
	require.NoError(t, err)

	var u2SyncAfterRepeat int
	err = pool.QueryRow(ctx, `SELECT count(*) FROM message_sync_actions WHERE user_id = $1 AND action_type = 'delete_for_me'`, u2).Scan(&u2SyncAfterRepeat)
	require.NoError(t, err)
	require.Equal(t, 1, u2SyncAfterRepeat, "Repeated delete by u2 must not create duplicate sync actions")

	// Relay cleanup runs asynchronously after each call. Wait until every payload
	// has been stripped before the deferred pool.Close tears the connection down.
	require.Eventually(t, func() bool {
		var stripped int
		if queryErr := pool.QueryRow(ctx, `SELECT count(*) FROM messages WHERE id = ANY($1) AND content = ''`, messageIDs).Scan(&stripped); queryErr != nil {
			return false
		}
		return stripped == totalMessages
	}, 40*time.Second, 50*time.Millisecond, "async relay cleanup must strip all payloads")
}

// TestDeleteMessageForMe_LiveDB_RelayCleanupAndSyncActionChatID verifies on a
// real Postgres database:
//  1. Finding 1: when DeleteMessageForMe flips the caller's primary flag from
//     false -> true and the other participant's primary flag is already true,
//     async relay cleanup strips the payload (including media file_id) instead
//     of skipping on stale pre-update flags; messages whose peer primary flag is
//     still false are left intact.
//  2. Finding 2: secondary-created delete_for_me sync actions include chatId for
//     existing/expired messages (so block cleanup removes them) while purged
//     Category 4 IDs keep chatId omitted.
func TestDeleteMessageForMe_LiveDB_RelayCleanupAndSyncActionChatID(t *testing.T) {
	ctx, pool := newLivePool(t, 60*time.Second)

	chatID := uuid.New()
	u1, u2 := insertLiveUsers(t, ctx, pool, "DelFix", "delfix-")
	u1CallerSess := insertLiveSession(t, ctx, pool, u1, false)
	_ = insertLiveSession(t, ctx, pool, u1, true)
	u2CallerSess := insertLiveSession(t, ctx, pool, u2, false)

	_, err := pool.Exec(ctx, `
		INSERT INTO chats (id, participant_1_id, participant_2_id, created_at, updated_at)
		VALUES ($1, $2, $3, now(), now())`, chatID, u1, u2)
	require.NoError(t, err)

	defer func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM user_blocks WHERE blocker_user_id = $1`, u1)
		_, _ = pool.Exec(context.Background(), `DELETE FROM message_sync_actions WHERE user_id IN ($1, $2)`, u1, u2)
		_, _ = pool.Exec(context.Background(), `DELETE FROM messages WHERE chat_id = $1`, chatID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM chats WHERE id = $1`, chatID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM sessions WHERE auth_user_id IN ($1, $2)`, u1, u2)
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id IN ($1, $2)`, u1, u2)
		_, _ = pool.Exec(context.Background(), `DELETE FROM auth_users WHERE id IN ($1, $2)`, u1, u2)
	}()

	msgSenderText := uuid.New()  // sender deletes; recipient primary=true, sender primary=false -> stripped
	msgSenderMedia := uuid.New() // sender deletes media; recipient primary=true, sender primary=false -> stripped & file_id cleared
	msgRecipText := uuid.New()   // recipient deletes; sender primary=true, recipient primary=false -> stripped
	msgKeepText := uuid.New()    // sender deletes; recipient primary=false -> NOT stripped
	msgExpired := uuid.New()     // expired message; secondary delete still creates sync action with chatId
	msgPurged := uuid.New()      // Category 4 non-existent ID -> sync action omits chatId

	fileID := "delfix-test-file-" + msgSenderMedia.String()
	sessID := uuid.New()

	_, err = pool.Exec(ctx, `
		INSERT INTO messages (
			id, chat_id, sender_id, recipient_id, content, message_type, file_id,
			sender_session_id,
			delivered_to_recipient, delivered_to_recipient_primary, synced_to_sender_primary,
			deleted_by_sender, deleted_by_recipient,
			expires_at, created_at, updated_at
		) VALUES
		($1, $6, $7, $8, 'sender-flip-text', 'text', NULL, $10, TRUE, TRUE, FALSE, FALSE, FALSE, now() + interval '1 day', now(), now()),
		($2, $6, $7, $8, 'sender-flip-media', 'image', $9, $10, TRUE, TRUE, FALSE, FALSE, FALSE, now() + interval '1 day', now(), now()),
		($3, $6, $7, $8, 'recip-flip-text', 'text', NULL, $10, FALSE, FALSE, TRUE, FALSE, FALSE, now() + interval '1 day', now(), now()),
		($4, $6, $7, $8, 'keep-for-recipient', 'text', NULL, $10, FALSE, FALSE, FALSE, FALSE, FALSE, now() + interval '1 day', now(), now()),
		($5, $6, $7, $8, 'expired-msg', 'text', NULL, $10, FALSE, FALSE, FALSE, FALSE, FALSE, now() - interval '1 hour', now() - interval '2 days', now())`,
		msgSenderText, msgSenderMedia, msgRecipText, msgKeepText, msgExpired, chatID, u1, u2, fileID, sessID)
	require.NoError(t, err)

	store := personal_chat_store.New(pool)
	svc := &chatService{
		Pool:               pool,
		PostgresQuerier:    store,
		PostgresQueries:    store,
		MaintenanceQuerier: store,
		MaintenanceQueries: store,
		PendingUploads:     &mockPendingUploadsChat{},
	}

	// Caller session u1 deletes sender text, sender media, unreceived keep-text, expired, and purged IDs.
	_, err = svc.DeleteMessageForMe(ctx, []uuid.UUID{msgSenderText, msgSenderMedia, msgKeepText, msgExpired, msgPurged}, kit.UserId{UuidUserId: u1, StringUserId: u1.String()}, u1CallerSess)
	require.NoError(t, err)

	// Caller session u2 deletes msgRecipText.
	_, err = svc.DeleteMessageForMe(ctx, []uuid.UUID{msgRecipText}, kit.UserId{UuidUserId: u2, StringUserId: u2.String()}, u2CallerSess)
	require.NoError(t, err)

	// Wait for async relay cleanup to strip msgSenderText, msgSenderMedia, and msgRecipText.
	require.Eventually(t, func() bool {
		var c1, c2, c3 string
		var f2 *string
		if qErr := pool.QueryRow(ctx, `SELECT content FROM messages WHERE id = $1`, msgSenderText).Scan(&c1); qErr != nil {
			return false
		}
		if qErr := pool.QueryRow(ctx, `SELECT content, file_id FROM messages WHERE id = $1`, msgSenderMedia).Scan(&c2, &f2); qErr != nil {
			return false
		}
		if qErr := pool.QueryRow(ctx, `SELECT content FROM messages WHERE id = $1`, msgRecipText).Scan(&c3); qErr != nil {
			return false
		}
		return c1 == "" && c2 == "" && f2 == nil && c3 == ""
	}, 20*time.Second, 50*time.Millisecond, "eligible rows whose primary flag flipped must have payload and file_id stripped")

	// Undelivered peer row msgKeepText must NOT be stripped.
	var keepContent string
	require.NoError(t, pool.QueryRow(ctx, `SELECT content FROM messages WHERE id = $1`, msgKeepText).Scan(&keepContent))
	require.Equal(t, "keep-for-recipient", keepContent)

	// Verify sync actions created for u1:
	// - Existing/expired messages in chatID are grouped into 1 row carrying chatId = chatID
	// - Purged Category 4 message is in 1 row omitting chatId
	rows, err := pool.Query(ctx, `SELECT payload FROM message_sync_actions WHERE user_id = $1 AND action_type = 'delete_for_me'`, u1)
	require.NoError(t, err)
	defer rows.Close()

	var withChat []SyncActionPayload
	var withoutChat []SyncActionPayload
	for rows.Next() {
		var raw []byte
		require.NoError(t, rows.Scan(&raw))
		var sap SyncActionPayload
		require.NoError(t, json.Unmarshal(raw, &sap))
		if sap.ChatID != "" {
			withChat = append(withChat, sap)
		} else {
			withoutChat = append(withoutChat, sap)
		}
	}
	require.NoError(t, rows.Err())
	require.Len(t, withChat, 1, "existing/expired messages for the same chat must share 1 sync action row")
	require.Equal(t, chatID.String(), withChat[0].ChatID)
	require.ElementsMatch(t, []string{
		msgSenderText.String(),
		msgSenderMedia.String(),
		msgKeepText.String(),
		msgExpired.String(),
	}, withChat[0].MessageIDs)

	require.Len(t, withoutChat, 1, "purged Category 4 message must be placed in 1 un-scoped sync action row")
	require.Equal(t, []string{msgPurged.String()}, withoutChat[0].MessageIDs)

	// Verify block cleanup deletes u1's chat-scoped delete_for_me sync actions while leaving only the purged (no-chatId) row.
	_, err = pool.Exec(ctx, `
		INSERT INTO user_blocks (id, blocker_user_id, blocked_user_id, created_at, updated_at)
		VALUES ($1, $2, $3, now(), now())`, uuid.New(), u1, u2)
	require.NoError(t, err)

	var remainingAfterTrigger int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM message_sync_actions WHERE user_id = $1 AND action_type = 'delete_for_me'`, u1).Scan(&remainingAfterTrigger))
	require.Equal(t, 1, remainingAfterTrigger, "only the purged Category 4 action without chatId should remain after block cleanup")
}

// Live test for Option B cleanup semantics:
//   - R2 deletion is treated as successful (R2Pool is nil in this fixture).
//   - TTL-expired media rows are deleted entirely, even if the recipient primary
//     never acknowledged them.
//   - Unexpired media rows selected only because both primaries acknowledged are
//     not deleted; they keep their row and only have the payload stripped.
func TestCleanupExpiredMessages_LiveDBExpiredFileRowsDeleted(t *testing.T) {
	ctx, pool := newLivePool(t, 60*time.Second)

	chatID := uuid.New()

	u1, u2 := insertLiveUsers(t, ctx, pool, "Cleanup", "cleanup-")

	_, err := pool.Exec(ctx, `
		INSERT INTO chats (id, participant_1_id, participant_2_id, p1_last_message_content, p1_last_message_type, p2_last_message_content, p2_last_message_type, created_at, updated_at)
		VALUES ($1, $2, $3, 'preview 1', 'text', 'preview 2', 'text', now(), now());
	`, chatID, u1, u2)
	require.NoError(t, err)

	defer func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM messages WHERE chat_id = $1`, chatID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM chats WHERE id = $1`, chatID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id IN ($1, $2)`, u1, u2)
		_, _ = pool.Exec(context.Background(), `DELETE FROM auth_users WHERE id IN ($1, $2)`, u1, u2)
	}()

	msg1ID := uuid.New() // expired, undelivered → deleted
	msg2ID := uuid.New() // expired, both primaries → deleted
	msg3ID := uuid.New() // unexpired, both primaries → row kept, payload stripped

	file1 := "cleanup-test-file-1-" + msg1ID.String()
	file2 := "cleanup-test-file-2-" + msg2ID.String()
	file3 := "cleanup-test-file-3-" + msg3ID.String()

	_, err = pool.Exec(ctx, `
		INSERT INTO messages (
			id, chat_id, sender_id, recipient_id, content, message_type,
			file_id,
			sender_session_id,
			delivered_to_recipient_primary, synced_to_sender_primary,
			deleted_by_sender, deleted_by_recipient,
			expires_at, created_at, updated_at
		) VALUES
			($1, $4, $5, $6, 'expired undelivered', 'file', $7, $10, FALSE, FALSE, FALSE, FALSE, now() - interval '1 day', now() - interval '2 days', now()),
			($2, $4, $5, $6, 'expired both primaries', 'file', $8, $10, TRUE, TRUE, FALSE, FALSE, now() - interval '1 day', now() - interval '2 days', now()),
			($3, $4, $5, $6, 'unexpired both primaries', 'file', $9, $10, TRUE, TRUE, FALSE, FALSE, now() + interval '1 day', now() - interval '2 days', now());
	`, msg1ID, msg2ID, msg3ID, chatID, u1, u2, file1, file2, file3, uuid.New())
	require.NoError(t, err)

	store := personal_chat_store.New(pool)
	svc := &chatService{
		Pool:               pool,
		PostgresQuerier:    store,
		PostgresQueries:    store,
		MaintenancePool:    pool,
		MaintenanceQuerier: store,
		MaintenanceQueries: store,
		PendingUploads:     &mockPendingUploadsChat{},
		R2Pool:             nil, // Treat every R2 delete as successful.
	}

	require.NoError(t, svc.CleanupExpiredMessages(ctx))

	var count int
	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM messages WHERE id = $1`, msg1ID).Scan(&count))
	require.Zero(t, count, "expired undelivered media row must be deleted")

	require.NoError(t, pool.QueryRow(ctx, `SELECT count(*) FROM messages WHERE id = $1`, msg2ID).Scan(&count))
	require.Zero(t, count, "expired media row with both primaries must also be deleted")

	var fileID *string
	var content string
	require.NoError(t, pool.QueryRow(ctx, `SELECT file_id, content FROM messages WHERE id = $1`, msg3ID).Scan(&fileID, &content))
	require.Nil(t, fileID, "unexpired both-primary row must keep its row but have file_id cleared")
	require.Empty(t, content)
}

func bytesCompareUUID(a, b uuid.UUID) int {
	for i := range a {
		if a[i] != b[i] {
			if a[i] < b[i] {
				return -1
			}
			return 1
		}
	}
	return 0
}

// TestDeleteMessageForMe_LiveDBInterleavedAckRace pins post-UPDATE RETURNING behavior:
// if delivered_to_recipient_primary flips TRUE after GetMessagesForDeleteForMeBatch reads
// FALSE and before MarkMessagesDeletedBySenderBatch commits, relay cleanup must still strip the message.
func TestDeleteMessageForMe_LiveDBInterleavedAckRace(t *testing.T) {
	ctx, pool := newLivePool(t, 60*time.Second)

	u1, u2 := insertLiveUsers(t, ctx, pool, "DelRace", "delrace-")
	chatID := uuid.New()
	_, err := pool.Exec(ctx, `
		INSERT INTO chats (id, participant_1_id, participant_2_id, created_at, updated_at)
		VALUES ($1, $2, $3, now(), now())`, chatID, u1, u2)
	require.NoError(t, err)

	defer func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM message_sync_actions WHERE user_id IN ($1, $2)`, u1, u2)
		_, _ = pool.Exec(context.Background(), `DELETE FROM messages WHERE chat_id = $1`, chatID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM chats WHERE id = $1`, chatID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id IN ($1, $2)`, u1, u2)
		_, _ = pool.Exec(context.Background(), `DELETE FROM auth_users WHERE id IN ($1, $2)`, u1, u2)
	}()

	msgID := uuid.New()
	_, err = pool.Exec(ctx, `
		INSERT INTO messages (
			id, chat_id, sender_id, recipient_id, content, message_type,
			sender_session_id,
			delivered_to_recipient, delivered_to_recipient_primary, synced_to_sender_primary,
			deleted_by_sender, deleted_by_recipient,
			expires_at, created_at, updated_at
		) VALUES (
			$1, $2, $3, $4, 'interleaved-secret', 'text',
			$5,
			FALSE, FALSE, FALSE,
			FALSE, FALSE,
			now() + interval '1 day', now(), now()
		)`, msgID, chatID, u1, u2, uuid.New())
	require.NoError(t, err)

	store := personal_chat_store.New(pool)
	svc := &chatService{
		Pool:               pool,
		PostgresQuerier:    store,
		PostgresQueries:    store,
		MaintenancePool:    pool,
		MaintenanceQuerier: store,
		MaintenanceQueries: store,
		PendingUploads:     &mockPendingUploadsChat{},
	}

	txHold, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer txHold.Rollback(ctx)

	var lockedID uuid.UUID
	require.NoError(t, txHold.QueryRow(ctx, `SELECT id FROM messages WHERE id = $1 FOR UPDATE`, msgID).Scan(&lockedID))

	delDone := make(chan error, 1)
	go func() {
		_, delErr := svc.DeleteMessageForMe(ctx, []uuid.UUID{msgID}, kit.UserId{UuidUserId: u1, StringUserId: u1.String()}, uuid.New())
		delDone <- delErr
	}()

	require.Eventually(t, func() bool {
		var waiting int
		_ = pool.QueryRow(ctx, `
			SELECT count(*) FROM pg_stat_activity
			WHERE state = 'active' AND wait_event_type = 'Lock' AND query LIKE '%deleted_by_sender%'`).Scan(&waiting)
		return waiting > 0
	}, 10*time.Second, 20*time.Millisecond, "DeleteMessageForMe must block on row lock after upfront SELECT")

	_, err = txHold.Exec(ctx, `
		UPDATE messages
		SET delivered_to_recipient = TRUE, delivered_to_recipient_primary = TRUE
		WHERE id = $1`, msgID)
	require.NoError(t, err)
	require.NoError(t, txHold.Commit(ctx))

	require.NoError(t, <-delDone)

	require.Eventually(t, func() bool {
		var content string
		var delivP, syncP bool
		if qErr := pool.QueryRow(ctx, `SELECT delivered_to_recipient_primary, synced_to_sender_primary, content FROM messages WHERE id = $1`, msgID).Scan(&delivP, &syncP, &content); qErr != nil {
			return false
		}
		return delivP && syncP && content == ""
	}, 5*time.Second, 50*time.Millisecond, "interleaved primary ACK must still result in payload strip")
}

// TestDeleteMessageForMe_LiveDBInterleavedReadAckRace pins that if read_acked_by_sender
// becomes TRUE while MarkMessagesDeletedBySenderBatch waits for the row lock,
// post-UPDATE RETURNING sees both read flags TRUE and hard-deletes the row.
func TestDeleteMessageForMe_LiveDBInterleavedReadAckRace(t *testing.T) {
	ctx, pool := newLivePool(t, 60*time.Second)

	u1, u2 := insertLiveUsers(t, ctx, pool, "ReadRace", "readrace-")
	chatID := uuid.New()
	_, err := pool.Exec(ctx, `
		INSERT INTO chats (id, participant_1_id, participant_2_id, created_at, updated_at)
		VALUES ($1, $2, $3, now(), now())`, chatID, u1, u2)
	require.NoError(t, err)

	defer func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM message_sync_actions WHERE user_id IN ($1, $2)`, u1, u2)
		_, _ = pool.Exec(context.Background(), `DELETE FROM messages WHERE chat_id = $1`, chatID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM chats WHERE id = $1`, chatID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id IN ($1, $2)`, u1, u2)
		_, _ = pool.Exec(context.Background(), `DELETE FROM auth_users WHERE id IN ($1, $2)`, u1, u2)
	}()

	msgID := uuid.New()
	_, err = pool.Exec(ctx, `
		INSERT INTO messages (
			id, chat_id, sender_id, recipient_id, content, message_type,
			sender_session_id,
			delivered_to_recipient, delivered_to_recipient_primary, synced_to_sender_primary,
			read_by_recipient, read_acked_by_sender, read_at,
			deleted_by_sender, deleted_by_recipient,
			expires_at, created_at, updated_at
		) VALUES (
			$1, $2, $3, $4, 'interleaved-read-secret', 'text',
			$5,
			TRUE, TRUE, FALSE,
			TRUE, FALSE, now(),
			FALSE, FALSE,
			now() + interval '1 day', now(), now()
		)`, msgID, chatID, u1, u2, uuid.New())
	require.NoError(t, err)

	store := personal_chat_store.New(pool)
	svc := &chatService{
		Pool:               pool,
		PostgresQuerier:    store,
		PostgresQueries:    store,
		MaintenancePool:    pool,
		MaintenanceQuerier: store,
		MaintenanceQueries: store,
		PendingUploads:     &mockPendingUploadsChat{},
	}

	txHold, err := pool.Begin(ctx)
	require.NoError(t, err)
	defer txHold.Rollback(ctx)

	var lockedID uuid.UUID
	require.NoError(t, txHold.QueryRow(ctx, `SELECT id FROM messages WHERE id = $1 FOR UPDATE`, msgID).Scan(&lockedID))

	delDone := make(chan error, 1)
	go func() {
		_, delErr := svc.DeleteMessageForMe(ctx, []uuid.UUID{msgID}, kit.UserId{UuidUserId: u1, StringUserId: u1.String()}, uuid.New())
		delDone <- delErr
	}()

	require.Eventually(t, func() bool {
		var waiting int
		_ = pool.QueryRow(ctx, `
			SELECT count(*) FROM pg_stat_activity
			WHERE state = 'active' AND wait_event_type = 'Lock' AND query LIKE '%deleted_by_sender%'`).Scan(&waiting)
		return waiting > 0
	}, 10*time.Second, 20*time.Millisecond, "DeleteMessageForMe must block on row lock after upfront SELECT")

	_, err = txHold.Exec(ctx, `UPDATE messages SET read_acked_by_sender = TRUE WHERE id = $1`, msgID)
	require.NoError(t, err)
	require.NoError(t, txHold.Commit(ctx))

	require.NoError(t, <-delDone)

	require.Eventually(t, func() bool {
		var count int
		if qErr := pool.QueryRow(ctx, `SELECT count(*) FROM messages WHERE id = $1`, msgID).Scan(&count); qErr != nil {
			return false
		}
		return count == 0
	}, 5*time.Second, 50*time.Millisecond, "interleaved read_acked_by_sender=TRUE must hard-delete message row")
}

// TestDeleteMessageForMe_LiveDBConcurrentAckVsDeleteForMe runs concurrent
// AcknowledgeDeliveryBatch and DeleteMessageForMe pairs and verifies zero unstripped leftovers.
func TestDeleteMessageForMe_LiveDBConcurrentAckVsDeleteForMe(t *testing.T) {
	ctx, pool := newLivePool(t, 120*time.Second)

	u1, u2 := insertLiveUsers(t, ctx, pool, "ConcRace", "concrace-")
	chatID := uuid.New()
	_, err := pool.Exec(ctx, `
		INSERT INTO chats (id, participant_1_id, participant_2_id, created_at, updated_at)
		VALUES ($1, $2, $3, now(), now())`, chatID, u1, u2)
	require.NoError(t, err)

	defer func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM message_sync_actions WHERE user_id IN ($1, $2)`, u1, u2)
		_, _ = pool.Exec(context.Background(), `DELETE FROM messages WHERE chat_id = $1`, chatID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM chats WHERE id = $1`, chatID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id IN ($1, $2)`, u1, u2)
		_, _ = pool.Exec(context.Background(), `DELETE FROM auth_users WHERE id IN ($1, $2)`, u1, u2)
	}()

	store := personal_chat_store.New(pool)
	svc := &chatService{
		Pool:               pool,
		PostgresQuerier:    store,
		PostgresQueries:    store,
		MaintenancePool:    pool,
		MaintenanceQuerier: store,
		MaintenanceQueries: store,
		PendingUploads:     &mockPendingUploadsChat{},
	}

	const trials = 10
	msgIDs := make([]uuid.UUID, trials)
	for i := 0; i < trials; i++ {
		msgIDs[i] = uuid.New()
		_, err = pool.Exec(ctx, `
			INSERT INTO messages (
				id, chat_id, sender_id, recipient_id, content, message_type,
				sender_session_id,
				delivered_to_recipient, delivered_to_recipient_primary, synced_to_sender_primary,
				deleted_by_sender, deleted_by_recipient,
				expires_at, created_at, updated_at
			) VALUES (
				$1, $2, $3, $4, 'conc-race-secret', 'text',
				$5,
				FALSE, FALSE, FALSE,
				FALSE, FALSE,
				now() + interval '1 day', now(), now()
			)`, msgIDs[i], chatID, u1, u2, uuid.New())
		require.NoError(t, err)

		var wg sync.WaitGroup
		start := make(chan struct{})
		errCh := make(chan error, 2)
		wg.Add(2)
		go func(id uuid.UUID) {
			defer wg.Done()
			<-start
			if _, ackErr := svc.AcknowledgeDeliveryBatch(ctx, []string{id.String()}, "recipient", true, kit.UserId{UuidUserId: u2, StringUserId: u2.String()}); ackErr != nil {
				errCh <- fmt.Errorf("ack delivery for %s: %w", id, ackErr)
			}
		}(msgIDs[i])
		go func(id uuid.UUID) {
			defer wg.Done()
			<-start
			if _, delErr := svc.DeleteMessageForMe(ctx, []uuid.UUID{id}, kit.UserId{UuidUserId: u1, StringUserId: u1.String()}, uuid.New()); delErr != nil {
				errCh <- fmt.Errorf("delete for me %s: %w", id, delErr)
			}
		}(msgIDs[i])
		close(start)
		wg.Wait()
		close(errCh)
		for err := range errCh {
			require.NoError(t, err)
		}
	}

	require.Eventually(t, func() bool {
		var bothTrueUnstripped int
		if qErr := pool.QueryRow(ctx, `
			SELECT count(*) FROM messages
			WHERE id = ANY($1)
			  AND delivered_to_recipient_primary = TRUE
			  AND synced_to_sender_primary = TRUE
			  AND content != ''`, msgIDs).Scan(&bothTrueUnstripped); qErr != nil {
			return false
		}
		return bothTrueUnstripped == 0
	}, 10*time.Second, 100*time.Millisecond, "all concurrently acked+deleted messages must be stripped")
}

// TestSyncActions_LiveDBMultiDeviceFanoutAndPerSessionAck verifies end-to-end on
// real PostgreSQL that:
//  1. Deleting on Primary fans out delete_for_me sync actions to all other active
//     sessions (Secondary A & Secondary B) and excludes Primary + expired sessions.
//  2. Secondary A acknowledging its sync action deletes ONLY Secondary A's row.
//  3. Secondary B still receives and acknowledges its own row independently.
func TestSyncActions_LiveDBMultiDeviceFanoutAndPerSessionAck(t *testing.T) {
	ctx, pool := newLivePool(t, 60*time.Second)

	u1, u2 := insertLiveUsers(t, ctx, pool, "MultiSync", "multisync-")
	chatID := uuid.New()
	_, err := pool.Exec(ctx, `
		INSERT INTO chats (id, participant_1_id, participant_2_id, created_at, updated_at)
		VALUES ($1, $2, $3, now(), now())`, chatID, u1, u2)
	require.NoError(t, err)

	primarySess := insertLiveSession(t, ctx, pool, u1, true)
	secondarySessA := insertLiveSession(t, ctx, pool, u1, false)
	secondarySessB := insertLiveSession(t, ctx, pool, u1, false)
	expiredSess := uuid.New()
	_, err = pool.Exec(ctx, `
		INSERT INTO sessions (id, auth_user_id, token_hash, is_central, expires_at, created_at, updated_at)
		VALUES ($1, $2, $3, false, now() - interval '1 hour', now() - interval '2 hours', now())`,
		expiredSess, u1, fmt.Sprintf("live-expired-token-%s", expiredSess))
	require.NoError(t, err)

	defer func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM message_sync_actions WHERE user_id IN ($1, $2)`, u1, u2)
		_, _ = pool.Exec(context.Background(), `DELETE FROM messages WHERE chat_id = $1`, chatID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM chats WHERE id = $1`, chatID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM sessions WHERE auth_user_id IN ($1, $2)`, u1, u2)
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id IN ($1, $2)`, u1, u2)
		_, _ = pool.Exec(context.Background(), `DELETE FROM auth_users WHERE id IN ($1, $2)`, u1, u2)
	}()

	msgID := uuid.New()
	_, err = pool.Exec(ctx, `
		INSERT INTO messages (
			id, chat_id, sender_id, recipient_id, content, message_type,
			sender_session_id,
			delivered_to_recipient, delivered_to_recipient_primary, synced_to_sender_primary,
			deleted_by_sender, deleted_by_recipient,
			expires_at, created_at, updated_at
		) VALUES (
			$1, $2, $3, $4, 'multi-device-msg', 'text',
			$5,
			FALSE, FALSE, TRUE,
			FALSE, FALSE,
			now() + interval '1 day', now(), now()
		)`, msgID, chatID, u1, u2, primarySess)
	require.NoError(t, err)

	store := personal_chat_store.New(pool)
	svc := &chatService{
		Pool:            pool,
		PostgresQuerier: store,
		PostgresQueries: store,
		PendingUploads:  &mockPendingUploadsChat{},
	}

	u1ID := kit.UserId{UuidUserId: u1, StringUserId: u1.String()}
	_, err = svc.DeleteMessageForMe(ctx, []uuid.UUID{msgID}, u1ID, primarySess)
	require.NoError(t, err)

	primaryActions, err := svc.GetSyncActionsHandler(ctx, &GetSyncActionsPayload{Limit: 10}, u1ID, primarySess)
	require.NoError(t, err)
	require.Empty(t, primaryActions.Actions, "caller primary session must not receive its own sync action")

	var expiredActionCount int
	require.NoError(t, pool.QueryRow(ctx, `
		SELECT count(*) FROM message_sync_actions WHERE target_session_id = $1`, expiredSess).Scan(&expiredActionCount))
	require.Equal(t, 0, expiredActionCount, "expired session must not receive a sync action")

	secAActions, err := svc.GetSyncActionsHandler(ctx, &GetSyncActionsPayload{Limit: 10}, u1ID, secondarySessA)
	require.NoError(t, err)
	require.Len(t, secAActions.Actions, 1)

	secBActions, err := svc.GetSyncActionsHandler(ctx, &GetSyncActionsPayload{Limit: 10}, u1ID, secondarySessB)
	require.NoError(t, err)
	require.Len(t, secBActions.Actions, 1)
	require.NotEqual(t, secAActions.Actions[0].Id, secBActions.Actions[0].Id, "each session must receive its own distinct sync action row")

	// Cross-session ACK attempt must NOT delete Secondary B's action.
	require.NoError(t, svc.AcknowledgeSyncActionHandler(ctx, &AcknowledgeSyncActionPayload{ActionID: secBActions.Actions[0].Id}, u1ID, secondarySessA))
	secBStillPending, err := svc.GetSyncActionsHandler(ctx, &GetSyncActionsPayload{Limit: 10}, u1ID, secondarySessB)
	require.NoError(t, err)
	require.Len(t, secBStillPending.Actions, 1)

	// Secondary A ACKs its own action; Secondary B retains its own until Secondary B ACKs.
	require.NoError(t, svc.AcknowledgeSyncActionHandler(ctx, &AcknowledgeSyncActionPayload{ActionID: secAActions.Actions[0].Id}, u1ID, secondarySessA))
	secAAfterAck, err := svc.GetSyncActionsHandler(ctx, &GetSyncActionsPayload{Limit: 10}, u1ID, secondarySessA)
	require.NoError(t, err)
	require.Empty(t, secAAfterAck.Actions)

	require.NoError(t, svc.AcknowledgeSyncActionHandler(ctx, &AcknowledgeSyncActionPayload{ActionID: secBActions.Actions[0].Id}, u1ID, secondarySessB))
	secBAfterAck, err := svc.GetSyncActionsHandler(ctx, &GetSyncActionsPayload{Limit: 10}, u1ID, secondarySessB)
	require.NoError(t, err)
	require.Empty(t, secBAfterAck.Actions)
}

// TestSyncActions_LiveDBExecRowsCounts verifies on real PostgreSQL that
// sqlc :execrows returns exact queued row counts (0 for single/zero-session targets,
// N for N other active sessions, M*N for batched cross-join) without erroring on 0 rows.
func TestSyncActions_LiveDBExecRowsCounts(t *testing.T) {
	ctx, pool := newLivePool(t, 60*time.Second)

	u1, u2 := insertLiveUsers(t, ctx, pool, "ExecRows", "execrows-")
	u1Pri := insertLiveSession(t, ctx, pool, u1, true)
	defer func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM message_sync_actions WHERE user_id IN ($1, $2)`, u1, u2)
		_, _ = pool.Exec(context.Background(), `DELETE FROM sessions WHERE auth_user_id IN ($1, $2)`, u1, u2)
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id IN ($1, $2)`, u1, u2)
		_, _ = pool.Exec(context.Background(), `DELETE FROM auth_users WHERE id IN ($1, $2)`, u1, u2)
	}()

	store := personal_chat_store.New(pool)
	chatID := uuid.New()
	payload := fmt.Appendf(nil, `{"messageIds":["%s"],"chatId":"%s"}`, uuid.New(), chatID)

	// 1. Single-device u1 excluding self + zero-session u2 -> 0 rows, nil error.
	n0Batch, err := store.CreateDeleteForMeSyncActions(ctx, personal_chat_store.CreateDeleteForMeSyncActionsParams{
		Payloads:         []string{string(payload)},
		UserID:           u1,
		ExcludeSessionID: u1Pri,
	})
	require.NoError(t, err)
	require.Equal(t, int64(0), n0Batch)

	n0Recip, err := store.CreateUnsendSyncActions(ctx, personal_chat_store.CreateUnsendSyncActionsParams{
		UserID:           u2,
		ActionType:       "unsend",
		Payload:          payload,
		ExcludeSessionID: nil,
	})
	require.NoError(t, err)
	require.Equal(t, int64(0), n0Recip)

	// 2. Add 2 active other sessions to u1 + 1 expired -> CreateUnsendSyncActions returns 2, batch of 2 payloads returns 4.
	_ = insertLiveSession(t, ctx, pool, u1, false)
	_ = insertLiveSession(t, ctx, pool, u1, false)
	expiredID := uuid.New()
	_, err = pool.Exec(ctx, `
		INSERT INTO sessions (id, auth_user_id, token_hash, is_central, expires_at, created_at, updated_at)
		VALUES ($1, $2, $3, false, now() - interval '1 hour', now() - interval '2 hours', now())`,
		expiredID, u1, fmt.Sprintf("live-expired-%s", expiredID))
	require.NoError(t, err)

	n2, err := store.CreateUnsendSyncActions(ctx, personal_chat_store.CreateUnsendSyncActionsParams{
		UserID:           u1,
		ActionType:       "unsend",
		Payload:          payload,
		ExcludeSessionID: &u1Pri,
	})
	require.NoError(t, err)
	require.Equal(t, int64(2), n2)

	payload2 := fmt.Sprintf(`{"messageIds":["%s"]}`, uuid.New())
	n4, err := store.CreateDeleteForMeSyncActions(ctx, personal_chat_store.CreateDeleteForMeSyncActionsParams{
		Payloads:         []string{string(payload), payload2},
		UserID:           u1,
		ExcludeSessionID: u1Pri,
	})
	require.NoError(t, err)
	require.Equal(t, int64(4), n4)
}

// TestSyncActions_LiveDBLogoutCascade verifies on real PostgreSQL that deleting
// sessions cascades to their per-session sync actions. Both logout paths reduce
// to plain DELETEs on sessions: single-session logout uses DeleteSessionByToken
// (session id/token scoped) and all-sessions logout uses DeleteAllUserSessions
// (auth_user_id scoped). The migration's target_session_id FK must remove only
// the matching session's rows and leave every other session's rows intact.
func TestSyncActions_LiveDBLogoutCascade(t *testing.T) {
	ctx, pool := newLivePool(t, 60*time.Second)

	u1, u2 := insertLiveUsers(t, ctx, pool, "LogoutCascade", "logoutcascade-")
	primarySess := insertLiveSession(t, ctx, pool, u1, true)
	secondarySessA := insertLiveSession(t, ctx, pool, u1, false)
	secondarySessB := insertLiveSession(t, ctx, pool, u1, false)

	chatID := uuid.New()
	_, err := pool.Exec(ctx, `
		INSERT INTO chats (id, participant_1_id, participant_2_id, created_at, updated_at)
		VALUES ($1, $2, $3, now(), now())`, chatID, u1, u2)
	require.NoError(t, err)

	msgID := uuid.New()
	_, err = pool.Exec(ctx, `
		INSERT INTO messages (
			id, chat_id, sender_id, recipient_id, content, message_type,
			sender_session_id,
			delivered_to_recipient, delivered_to_recipient_primary, synced_to_sender_primary,
			deleted_by_sender, deleted_by_recipient,
			expires_at, created_at, updated_at
		) VALUES (
			$1, $2, $3, $4, 'logout-cascade-msg', 'text',
			$5,
			FALSE, FALSE, FALSE,
			FALSE, FALSE,
			now() + interval '1 day', now(), now()
		)`, msgID, chatID, u2, u1, primarySess)
	require.NoError(t, err)

	defer func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM message_sync_actions WHERE user_id IN ($1, $2)`, u1, u2)
		_, _ = pool.Exec(context.Background(), `DELETE FROM messages WHERE chat_id = $1`, chatID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM chats WHERE id = $1`, chatID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM sessions WHERE auth_user_id IN ($1, $2)`, u1, u2)
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id IN ($1, $2)`, u1, u2)
		_, _ = pool.Exec(context.Background(), `DELETE FROM auth_users WHERE id IN ($1, $2)`, u1, u2)
	}()

	store := personal_chat_store.New(pool)
	svc := &chatService{
		Pool:            pool,
		PostgresQuerier: store,
		PostgresQueries: store,
		PendingUploads:  &mockPendingUploadsChat{},
	}

	// The caller (primary) deletes for me: rows fan out to the two secondaries.
	_, err = svc.DeleteMessageForMe(ctx, []uuid.UUID{msgID}, kit.UserId{UuidUserId: u1, StringUserId: u1.String()}, primarySess)
	require.NoError(t, err)

	countForSession := func(sessionID uuid.UUID) int {
		var count int
		require.NoError(t, pool.QueryRow(ctx,
			`SELECT count(*) FROM message_sync_actions WHERE target_session_id = $1`, sessionID).Scan(&count))
		return count
	}
	require.Equal(t, 1, countForSession(secondarySessA))
	require.Equal(t, 1, countForSession(secondarySessB))

	// Single-session logout: DeleteSessionByToken is a plain DELETE on sessions.
	_, err = pool.Exec(ctx, `DELETE FROM sessions WHERE id = $1`, secondarySessA)
	require.NoError(t, err)
	require.Equal(t, 0, countForSession(secondarySessA), "single-session logout must cascade its own sync action")
	require.Equal(t, 1, countForSession(secondarySessB), "other sessions must keep their own sync action")

	// All-sessions logout: DeleteAllUserSessions is a plain DELETE scoped to auth_user_id.
	_, err = pool.Exec(ctx, `DELETE FROM sessions WHERE auth_user_id = $1`, u1)
	require.NoError(t, err)
	require.Equal(t, 0, countForSession(secondarySessB), "all-sessions logout must cascade every remaining sync action")
}

// TestSyncActions_LiveDBBlockCleanupPerSessionRows verifies on real PostgreSQL
// that the blocked-user cleanup removes every per-session delete_for_me row
// whose payload chatId belongs to a blocked pair, while rows for other chats
// survive. The cleanup query is chat-scoped (not target-session-scoped), so it
// must sweep all session targets for the blocked chat in one batch.
func TestSyncActions_LiveDBBlockCleanupPerSessionRows(t *testing.T) {
	ctx, pool := newLivePool(t, 60*time.Second)

	u1, u2 := insertLiveUsers(t, ctx, pool, "BlockSync", "blocksync-")
	u3, u4 := insertLiveUsers(t, ctx, pool, "BlockSyncPeer", "blocksyncpeer-")

	primarySess := insertLiveSession(t, ctx, pool, u1, true)
	_ = insertLiveSession(t, ctx, pool, u1, false)
	_ = insertLiveSession(t, ctx, pool, u1, false)

	blockedChatID := uuid.New()
	_, err := pool.Exec(ctx, `
		INSERT INTO chats (id, participant_1_id, participant_2_id, created_at, updated_at)
		VALUES ($1, $2, $3, now(), now())`, blockedChatID, u1, u2)
	require.NoError(t, err)

	otherP1, otherP2 := u1, u3
	if bytesCompareUUID(otherP1, otherP2) > 0 {
		otherP1, otherP2 = otherP2, otherP1
	}
	otherChatID := uuid.New()
	_, err = pool.Exec(ctx, `
		INSERT INTO chats (id, participant_1_id, participant_2_id, created_at, updated_at)
		VALUES ($1, $2, $3, now(), now())`, otherChatID, otherP1, otherP2)
	require.NoError(t, err)

	_, err = pool.Exec(ctx, `
		INSERT INTO user_blocks (id, blocker_user_id, blocked_user_id, created_at, updated_at)
		VALUES ($1, $2, $3, now(), now())`, uuid.New(), u1, u2)
	require.NoError(t, err)

	defer func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM message_sync_actions WHERE user_id IN ($1, $2, $3, $4)`, u1, u2, u3, u4)
		_, _ = pool.Exec(context.Background(), `DELETE FROM user_blocks WHERE blocker_user_id = $1 AND blocked_user_id = $2`, u1, u2)
		_, _ = pool.Exec(context.Background(), `DELETE FROM chats WHERE id IN ($1, $2)`, blockedChatID, otherChatID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM sessions WHERE auth_user_id IN ($1, $2, $3, $4)`, u1, u2, u3, u4)
		_, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id IN ($1, $2, $3, $4)`, u1, u2, u3, u4)
		_, _ = pool.Exec(context.Background(), `DELETE FROM auth_users WHERE id IN ($1, $2, $3, $4)`, u1, u2, u3, u4)
	}()

	store := personal_chat_store.New(pool)
	blockedPayload := fmt.Sprintf(`{"messageIds":["%s"],"chatId":"%s"}`, uuid.New(), blockedChatID)
	otherPayload := fmt.Sprintf(`{"messageIds":["%s"],"chatId":"%s"}`, uuid.New(), otherChatID)
	created, err := store.CreateDeleteForMeSyncActions(ctx, personal_chat_store.CreateDeleteForMeSyncActionsParams{
		Payloads:         []string{blockedPayload, otherPayload},
		UserID:           u1,
		ExcludeSessionID: primarySess,
	})
	require.NoError(t, err)
	require.Equal(t, int64(4), created, "2 payloads x 2 non-caller active sessions")

	actionIDsForChat := func(chatID uuid.UUID) []uuid.UUID {
		rows, err := pool.Query(ctx,
			`SELECT id FROM message_sync_actions WHERE user_id = $1 AND payload->>'chatId' = $2`,
			u1, chatID.String())
		require.NoError(t, err)
		defer rows.Close()
		var ids []uuid.UUID
		for rows.Next() {
			var id uuid.UUID
			require.NoError(t, rows.Scan(&id))
			ids = append(ids, id)
		}
		require.NoError(t, rows.Err())
		return ids
	}

	blockedIDs := actionIDsForChat(blockedChatID)
	otherIDs := actionIDsForChat(otherChatID)
	require.Len(t, blockedIDs, 2, "both non-caller sessions must have a row for the blocked chat")
	require.Len(t, otherIDs, 2, "both non-caller sessions must have a row for the non-blocked chat")

	deleted, err := store.CleanupSyncActionsForBlockedUsersBatch(ctx, 100)
	require.NoError(t, err)
	require.GreaterOrEqual(t, deleted, int64(2))

	var remainingBlocked, remainingOther int
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*) FROM message_sync_actions WHERE id = ANY($1::uuid[])`, blockedIDs).Scan(&remainingBlocked))
	require.NoError(t, pool.QueryRow(ctx,
		`SELECT count(*) FROM message_sync_actions WHERE id = ANY($1::uuid[])`, otherIDs).Scan(&remainingOther))
	require.Equal(t, 0, remainingBlocked, "blocked-chat cleanup must remove every per-session row")
	require.Equal(t, 2, remainingOther, "non-blocked-chat rows must survive cleanup")
}
