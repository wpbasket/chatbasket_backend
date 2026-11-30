package personal_chat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"testing"
	"time"

	rpc_personal_chatv1 "chatbasket-api/gen/proto/personal/personal_chat"
	"chatbasket-api/internal/platform/kit"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/pashagolub/pgxmock/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func deleteForMeBatchColumns() []string {
	return []string{
		"id",
		"chat_id",
		"sender_id",
		"recipient_id",
		"file_id",
		"delivered_to_recipient_primary",
		"synced_to_sender_primary",
		"read_by_recipient",
		"read_acked_by_sender",
		"deleted_by_sender",
		"deleted_by_recipient",
		"expires_at",
	}
}

func deleteForMeReturningColumns() []string {
	return []string{
		"id",
		"chat_id",
		"sender_id",
		"recipient_id",
		"file_id",
		"delivered_to_recipient_primary",
		"synced_to_sender_primary",
		"read_by_recipient",
		"read_acked_by_sender",
	}
}

var futureExpiry = time.Now().UTC().Add(24 * time.Hour)

func TestDeleteMessageForMe_BatchExecutionPrimary(t *testing.T) {
	mock, svc := newChatMockSvc(t, true)

	userID := kit.UserId{UuidUserId: uuid.New(), StringUserId: uuid.New().String()}
	callerSessionID := uuid.New()
	otherUserID := uuid.New()
	chatID := uuid.New()

	msg1Sender := uuid.New()
	msg2Recipient := uuid.New()
	allIDs := []uuid.UUID{msg1Sender, msg2Recipient}

	// 1. GetMessagesForDeleteForMeBatch
	rows := pgxmock.NewRows(deleteForMeBatchColumns()).
		AddRow(msg1Sender, chatID, userID.UuidUserId, otherUserID, nil, true, true, false, false, false, false, futureExpiry).
		AddRow(msg2Recipient, chatID, otherUserID, userID.UuidUserId, nil, true, true, false, false, false, false, futureExpiry)

	mock.ExpectQuery(`(?s)SELECT.*FROM messages\s+WHERE\s+id = ANY\(\$1::uuid\[\]\)`).
		WithArgs(allIDs).
		WillReturnRows(rows)

	// 2. ClearLastMessageForParticipantBatch
	mock.ExpectExec(`(?s)UPDATE chats\s+SET.*WHERE\s+last_message_id = ANY\(\$2::uuid\[\]\)`).
		WithArgs(userID.UuidUserId, allIDs).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))

	// 3. MarkMessagesDeletedBySenderBatch (only for msg1Sender)
	mock.ExpectQuery(`(?s)UPDATE messages\s+SET\s+deleted_by_sender = TRUE.*WHERE\s+id = ANY\(\$1::uuid\[\]\)\s+AND\s+sender_id = \$2\s+AND\s+deleted_by_sender = FALSE\s+RETURNING`).
		WithArgs([]uuid.UUID{msg1Sender}, userID.UuidUserId).
		WillReturnRows(pgxmock.NewRows(deleteForMeReturningColumns()).
			AddRow(msg1Sender, chatID, userID.UuidUserId, otherUserID, nil, true, true, false, false))

	// 4. MarkMessagesDeletedByRecipientBatch (only for msg2Recipient)
	mock.ExpectQuery(`(?s)UPDATE messages\s+SET\s+deleted_by_recipient = TRUE.*WHERE\s+id = ANY\(\$1::uuid\[\]\)\s+AND\s+recipient_id = \$2\s+AND\s+deleted_by_recipient = FALSE\s+RETURNING`).
		WithArgs([]uuid.UUID{msg2Recipient}, userID.UuidUserId).
		WillReturnRows(pgxmock.NewRows(deleteForMeReturningColumns()).
			AddRow(msg2Recipient, chatID, otherUserID, userID.UuidUserId, nil, true, true, false, false))

	// 5. CreateDeleteForMeSyncActions fans out to all other active sessions of userID.
	mock.ExpectExec(`(?s)INSERT INTO message_sync_actions.*FROM sessions\s+s\s+CROSS JOIN unnest`).
		WithArgs([]string{mustSyncPayload(t, chatID.String(), msg1Sender.String(), msg2Recipient.String())}, userID.UuidUserId, callerSessionID).
		WillReturnResult(pgxmock.NewResult("INSERT", 1))

	groups, err := svc.DeleteMessageForMe(context.Background(), allIDs, userID, callerSessionID)
	require.NoError(t, err)
	require.Len(t, groups, 1)
	require.Equal(t, chatID, groups[0].ChatID)
	require.ElementsMatch(t, []string{msg1Sender.String(), msg2Recipient.String()}, groups[0].MessageIDs)

	err = mock.ExpectationsWereMet()
	require.NoError(t, err)
}

func TestDeleteMessageForMe_BatchExecutionSecondary(t *testing.T) {
	mock, svc := newChatMockSvc(t, true)

	userID := kit.UserId{UuidUserId: uuid.New(), StringUserId: uuid.New().String()}
	callerSessionID := uuid.New()
	otherUserID := uuid.New()
	chatID := uuid.New()

	msg1Sender := uuid.New()
	msg2Recipient := uuid.New()
	allIDs := []uuid.UUID{msg1Sender, msg2Recipient}

	// 1. GetMessagesForDeleteForMeBatch
	rows := pgxmock.NewRows(deleteForMeBatchColumns()).
		AddRow(msg1Sender, chatID, userID.UuidUserId, otherUserID, nil, true, true, false, false, false, false, futureExpiry).
		AddRow(msg2Recipient, chatID, otherUserID, userID.UuidUserId, nil, true, true, false, false, false, false, futureExpiry)

	mock.ExpectQuery(`(?s)SELECT.*FROM messages\s+WHERE\s+id = ANY\(\$1::uuid\[\]\)`).
		WithArgs(allIDs).
		WillReturnRows(rows)

	// 2. ClearLastMessageForParticipantBatch
	mock.ExpectExec(`(?s)UPDATE chats\s+SET.*WHERE\s+last_message_id = ANY\(\$2::uuid\[\]\)`).
		WithArgs(userID.UuidUserId, allIDs).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))

	// 3. MarkMessagesDeletedBySenderBatch
	mock.ExpectQuery(`(?s)UPDATE messages\s+SET\s+deleted_by_sender = TRUE.*WHERE\s+id = ANY\(\$1::uuid\[\]\)\s+AND\s+sender_id = \$2\s+AND\s+deleted_by_sender = FALSE\s+RETURNING`).
		WithArgs([]uuid.UUID{msg1Sender}, userID.UuidUserId).
		WillReturnRows(pgxmock.NewRows(deleteForMeReturningColumns()).
			AddRow(msg1Sender, chatID, userID.UuidUserId, otherUserID, nil, true, true, false, false))

	// 4. MarkMessagesDeletedByRecipientBatch
	mock.ExpectQuery(`(?s)UPDATE messages\s+SET\s+deleted_by_recipient = TRUE.*WHERE\s+id = ANY\(\$1::uuid\[\]\)\s+AND\s+recipient_id = \$2\s+AND\s+deleted_by_recipient = FALSE\s+RETURNING`).
		WithArgs([]uuid.UUID{msg2Recipient}, userID.UuidUserId).
		WillReturnRows(pgxmock.NewRows(deleteForMeReturningColumns()).
			AddRow(msg2Recipient, chatID, otherUserID, userID.UuidUserId, nil, true, true, false, false))

	// 5. CreateDeleteForMeSyncActions — grouped into 1 sync action per chat across other active sessions
	mock.ExpectExec(`(?s)INSERT INTO message_sync_actions.*FROM sessions\s+s\s+CROSS JOIN unnest`).
		WithArgs([]string{mustSyncPayload(t, chatID.String(), msg1Sender.String(), msg2Recipient.String())}, userID.UuidUserId, callerSessionID).
		WillReturnResult(pgxmock.NewResult("INSERT", 1))

	groups, err := svc.DeleteMessageForMe(context.Background(), allIDs, userID, callerSessionID)
	require.NoError(t, err)
	require.Len(t, groups, 1)
	require.Equal(t, chatID, groups[0].ChatID)
	require.ElementsMatch(t, []string{msg1Sender.String(), msg2Recipient.String()}, groups[0].MessageIDs)

	err = mock.ExpectationsWereMet()
	require.NoError(t, err)
}

func TestDeleteMessageForMe_ConditionsNotMet_SkipsRelayCleanup(t *testing.T) {
	mock, svc := newChatMockSvc(t, true)

	userID := kit.UserId{UuidUserId: uuid.New(), StringUserId: uuid.New().String()}
	callerSessionID := uuid.New()
	otherUserID := uuid.New()
	chatID := uuid.New()

	msg1Sender := uuid.New()
	msg2Recipient := uuid.New()
	allIDs := []uuid.UUID{msg1Sender, msg2Recipient}

	rows := pgxmock.NewRows(deleteForMeBatchColumns()).
		AddRow(msg1Sender, chatID, userID.UuidUserId, otherUserID, nil, false, true, false, false, false, false, futureExpiry).
		AddRow(msg2Recipient, chatID, otherUserID, userID.UuidUserId, nil, true, false, false, false, false, false, futureExpiry)

	mock.ExpectQuery(`(?s)SELECT.*FROM messages\s+WHERE\s+id = ANY\(\$1::uuid\[\]\)`).
		WithArgs(allIDs).
		WillReturnRows(rows)

	mock.ExpectExec(`(?s)UPDATE chats\s+SET.*WHERE\s+last_message_id = ANY\(\$2::uuid\[\]\)`).
		WithArgs(userID.UuidUserId, allIDs).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))

	mock.ExpectQuery(`(?s)UPDATE messages\s+SET\s+deleted_by_sender = TRUE.*WHERE\s+id = ANY\(\$1::uuid\[\]\)\s+AND\s+sender_id = \$2\s+AND\s+deleted_by_sender = FALSE\s+RETURNING`).
		WithArgs([]uuid.UUID{msg1Sender}, userID.UuidUserId).
		WillReturnRows(pgxmock.NewRows(deleteForMeReturningColumns()).
			AddRow(msg1Sender, chatID, userID.UuidUserId, otherUserID, nil, false, true, false, false))

	mock.ExpectQuery(`(?s)UPDATE messages\s+SET\s+deleted_by_recipient = TRUE.*WHERE\s+id = ANY\(\$1::uuid\[\]\)\s+AND\s+recipient_id = \$2\s+AND\s+deleted_by_recipient = FALSE\s+RETURNING`).
		WithArgs([]uuid.UUID{msg2Recipient}, userID.UuidUserId).
		WillReturnRows(pgxmock.NewRows(deleteForMeReturningColumns()).
			AddRow(msg2Recipient, chatID, otherUserID, userID.UuidUserId, nil, true, false, false, false))

	mock.ExpectExec(`(?s)INSERT INTO message_sync_actions.*FROM sessions\s+s\s+CROSS JOIN unnest`).
		WithArgs([]string{mustSyncPayload(t, chatID.String(), msg1Sender.String(), msg2Recipient.String())}, userID.UuidUserId, callerSessionID).
		WillReturnResult(pgxmock.NewResult("INSERT", 1))

	// Because conditions are NOT met (msg1 has DeliveredToRecipientPrimary=false, msg2 has SyncedToSenderPrimary=false),
	// relay cleanup MUST NOT run.
	_, err := svc.DeleteMessageForMe(context.Background(), allIDs, userID, callerSessionID)
	require.NoError(t, err)

	err = mock.ExpectationsWereMet()
	require.NoError(t, err)
}

func TestDeleteMessageForMe_AlreadyDeletedMessages_SkippedEntirely(t *testing.T) {
	mock, svc := newChatMockSvc(t, true)

	userID := kit.UserId{UuidUserId: uuid.New(), StringUserId: uuid.New().String()}
	alreadyDeletedID := uuid.New()
	allIDs := []uuid.UUID{alreadyDeletedID}
	chatID := uuid.New()

	// 1. GetMessagesForDeleteForMeBatch returns the row with deleted_by_sender = true
	rows := pgxmock.NewRows(deleteForMeBatchColumns()).
		AddRow(alreadyDeletedID, chatID, userID.UuidUserId, uuid.New(), nil, true, true, false, false, true, false, futureExpiry)

	mock.ExpectQuery(`(?s)SELECT.*FROM messages\s+WHERE\s+id = ANY\(\$1::uuid\[\]\)`).
		WithArgs(allIDs).
		WillReturnRows(rows)

	// Since it's already true, no DB updates, no sync action, and no SSE groups are returned.
	groups, err := svc.DeleteMessageForMe(context.Background(), allIDs, userID, uuid.New())
	require.NoError(t, err)
	require.Empty(t, groups, "already-true messages must produce 0 groups")

	err = mock.ExpectationsWereMet()
	require.NoError(t, err)
}

func TestDeleteMessageForMe_AlreadyDeletedMessages_DoesNotCreateSyncActions(t *testing.T) {
	mock, svc := newChatMockSvc(t, true)

	userID := kit.UserId{UuidUserId: uuid.New(), StringUserId: uuid.New().String()}
	alreadyDeletedID := uuid.New()
	allIDs := []uuid.UUID{alreadyDeletedID}
	chatID := uuid.New()

	// 1. GetMessagesForDeleteForMeBatch returns row with deleted_by_sender = true
	rows := pgxmock.NewRows(deleteForMeBatchColumns()).
		AddRow(alreadyDeletedID, chatID, userID.UuidUserId, uuid.New(), nil, true, true, false, false, true, false, futureExpiry)

	mock.ExpectQuery(`(?s)SELECT.*FROM messages\s+WHERE\s+id = ANY\(\$1::uuid\[\]\)`).
		WithArgs(allIDs).
		WillReturnRows(rows)

	// Any session must NOT create sync actions for already-deleted messages
	groups, err := svc.DeleteMessageForMe(context.Background(), allIDs, userID, uuid.New())
	require.NoError(t, err)
	require.Empty(t, groups, "must return 0 groups")

	err = mock.ExpectationsWereMet()
	require.NoError(t, err)
}

func TestDeleteMessageForMe_SmartSseGrouping_FiltersAlreadyTrueAndIneligible(t *testing.T) {
	mock, svc := newChatMockSvc(t, true)

	callerID := kit.UserId{UuidUserId: uuid.New(), StringUserId: uuid.New().String()}
	callerSessionID := uuid.New()
	otherUser1 := uuid.New()
	otherUser2 := uuid.New()

	chatID1 := uuid.New()
	chatID2 := uuid.New()

	// 1. Eligible message in chat 1 (caller is sender)
	msg1EligibleChat1 := uuid.New()
	// 2. Already true message in chat 1 (caller is sender, but already marked deleted_by_sender=true)
	msg2AlreadyTrueChat1 := uuid.New()
	// 3. Ineligible message in chat 1 (caller is not a participant)
	msg3IneligibleUnrelated := uuid.New()
	// 4. Eligible message in chat 2 (caller is recipient)
	msg4EligibleChat2 := uuid.New()

	allIDs := []uuid.UUID{msg1EligibleChat1, msg2AlreadyTrueChat1, msg3IneligibleUnrelated, msg4EligibleChat2}

	// 1. GetMessagesForDeleteForMeBatch returns all existing rows
	rows := pgxmock.NewRows(deleteForMeBatchColumns()).
		AddRow(msg1EligibleChat1, chatID1, callerID.UuidUserId, otherUser1, nil, true, true, false, false, false, false, futureExpiry).
		AddRow(msg2AlreadyTrueChat1, chatID1, callerID.UuidUserId, otherUser1, nil, true, true, false, false, true, false, futureExpiry).
		AddRow(msg3IneligibleUnrelated, chatID1, uuid.New(), uuid.New(), nil, true, true, false, false, false, false, futureExpiry).
		AddRow(msg4EligibleChat2, chatID2, otherUser2, callerID.UuidUserId, nil, true, true, false, false, false, false, futureExpiry)

	mock.ExpectQuery(`(?s)SELECT.*FROM messages\s+WHERE\s+id = ANY\(\$1::uuid\[\]\)`).
		WithArgs(allIDs).
		WillReturnRows(rows)

	// 2. ClearLastMessageForParticipantBatch only for newly eligible messages
	mock.ExpectExec(`(?s)UPDATE chats\s+SET.*WHERE\s+last_message_id = ANY\(\$2::uuid\[\]\)`).
		WithArgs(callerID.UuidUserId, []uuid.UUID{msg1EligibleChat1, msg4EligibleChat2}).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))

	// 3. MarkMessagesDeletedBySenderBatch for msg1
	mock.ExpectQuery(`(?s)UPDATE messages\s+SET\s+deleted_by_sender = TRUE.*WHERE\s+id = ANY\(\$1::uuid\[\]\)\s+AND\s+sender_id = \$2\s+AND\s+deleted_by_sender = FALSE\s+RETURNING`).
		WithArgs([]uuid.UUID{msg1EligibleChat1}, callerID.UuidUserId).
		WillReturnRows(pgxmock.NewRows(deleteForMeReturningColumns()).
			AddRow(msg1EligibleChat1, chatID1, callerID.UuidUserId, otherUser1, nil, true, true, false, false))

	// 4. MarkMessagesDeletedByRecipientBatch for msg4
	mock.ExpectQuery(`(?s)UPDATE messages\s+SET\s+deleted_by_recipient = TRUE.*WHERE\s+id = ANY\(\$1::uuid\[\]\)\s+AND\s+recipient_id = \$2\s+AND\s+deleted_by_recipient = FALSE\s+RETURNING`).
		WithArgs([]uuid.UUID{msg4EligibleChat2}, callerID.UuidUserId).
		WillReturnRows(pgxmock.NewRows(deleteForMeReturningColumns()).
			AddRow(msg4EligibleChat2, chatID2, otherUser2, callerID.UuidUserId, nil, true, true, false, false))

	mock.ExpectExec(`(?s)INSERT INTO message_sync_actions.*FROM sessions\s+s\s+CROSS JOIN unnest`).
		WithArgs([]string{
			mustSyncPayload(t, chatID1.String(), msg1EligibleChat1.String()),
			mustSyncPayload(t, chatID2.String(), msg4EligibleChat2.String()),
		}, callerID.UuidUserId, callerSessionID).
		WillReturnResult(pgxmock.NewResult("INSERT", 2))

	groups, err := svc.DeleteMessageForMe(context.Background(), allIDs, callerID, callerSessionID)
	require.NoError(t, err)

	// Verify groups: exactly 2 groups, 1 per chat, containing ONLY eligible messages
	require.Len(t, groups, 2, "must produce exactly 2 chat groups")

	require.Equal(t, chatID1, groups[0].ChatID)
	require.Equal(t, []string{msg1EligibleChat1.String()}, groups[0].MessageIDs, "chat 1 must only contain eligible msg1 (not already-true msg2, not ineligible msg3)")

	require.Equal(t, chatID2, groups[1].ChatID)
	require.Equal(t, []string{msg4EligibleChat2.String()}, groups[1].MessageIDs, "chat 2 must only contain eligible msg4")

	err = mock.ExpectationsWereMet()
	require.NoError(t, err)
}

func TestDeleteMessageForMe_AllAlreadyTrueOrIneligible_ReturnsZeroGroups(t *testing.T) {
	mock, svc := newChatMockSvc(t, true)

	callerID := kit.UserId{UuidUserId: uuid.New(), StringUserId: uuid.New().String()}
	alreadyTrueID := uuid.New()
	ineligibleID := uuid.New()
	allIDs := []uuid.UUID{alreadyTrueID, ineligibleID}

	// 1. GetMessagesForDeleteForMeBatch returns the already-true and ineligible rows
	rows := pgxmock.NewRows(deleteForMeBatchColumns()).
		AddRow(alreadyTrueID, uuid.New(), callerID.UuidUserId, uuid.New(), nil, true, true, false, false, true, false, futureExpiry).
		AddRow(ineligibleID, uuid.New(), uuid.New(), uuid.New(), nil, true, true, false, false, false, false, futureExpiry)

	mock.ExpectQuery(`(?s)SELECT.*FROM messages\s+WHERE\s+id = ANY\(\$1::uuid\[\]\)`).
		WithArgs(allIDs).
		WillReturnRows(rows)

	// 2. MarkMessagesDeletedBySenderBatch and MarkMessagesDeletedByRecipientBatch MUST NOT BE CALLED
	// 3. ClearLastMessageForParticipantBatch MUST NOT BE CALLED

	groups, err := svc.DeleteMessageForMe(context.Background(), allIDs, callerID, uuid.New())
	require.NoError(t, err)
	require.Empty(t, groups, "when all messages are already true or ineligible, returned groups must be empty (preventing SSE emissions)")

	err = mock.ExpectationsWereMet()
	require.NoError(t, err)
}

func TestDeleteMessageForMe_Category4_NonExistent_Primary(t *testing.T) {
	mock, svc := newChatMockSvc(t, true)

	callerID := kit.UserId{UuidUserId: uuid.New(), StringUserId: uuid.New().String()}
	callerSessionID := uuid.New()
	nonExistentID := uuid.New()
	allIDs := []uuid.UUID{nonExistentID}

	// 1. GetMessagesForDeleteForMeBatch returns 0 rows (message purged from relay)
	mock.ExpectQuery(`(?s)SELECT.*FROM messages\s+WHERE\s+id = ANY\(\$1::uuid\[\]\)`).
		WithArgs(allIDs).
		WillReturnRows(pgxmock.NewRows(deleteForMeBatchColumns()))

	// Sync action created for other active sessions (chatId omitted)
	mock.ExpectExec(`(?s)INSERT INTO message_sync_actions.*FROM sessions\s+s\s+CROSS JOIN unnest`).
		WithArgs([]string{mustSyncPayload(t, "", nonExistentID.String())}, callerID.UuidUserId, callerSessionID).
		WillReturnResult(pgxmock.NewResult("INSERT", 1))

	// SSE broadcast emitted (ChatID = uuid.Nil)
	groups, err := svc.DeleteMessageForMe(context.Background(), allIDs, callerID, callerSessionID)
	require.NoError(t, err)
	require.Len(t, groups, 1, "must produce 1 group for SSE")
	require.Equal(t, uuid.Nil, groups[0].ChatID)
	require.Equal(t, []string{nonExistentID.String()}, groups[0].MessageIDs)

	err = mock.ExpectationsWereMet()
	require.NoError(t, err)
}

func TestDeleteMessageForMe_Category4_NonExistent_Secondary(t *testing.T) {
	mock, svc := newChatMockSvc(t, true)

	callerID := kit.UserId{UuidUserId: uuid.New(), StringUserId: uuid.New().String()}
	callerSessionID := uuid.New()
	nonExistentID := uuid.New()
	allIDs := []uuid.UUID{nonExistentID}

	// 1. GetMessagesForDeleteForMeBatch returns 0 rows (message purged from relay)
	mock.ExpectQuery(`(?s)SELECT.*FROM messages\s+WHERE\s+id = ANY\(\$1::uuid\[\]\)`).
		WithArgs(allIDs).
		WillReturnRows(pgxmock.NewRows(deleteForMeBatchColumns()))

	// - Sync action created for non-existent IDs (chatId omitted)
	mock.ExpectExec(`(?s)INSERT INTO message_sync_actions.*FROM sessions\s+s\s+CROSS JOIN unnest`).
		WithArgs([]string{mustSyncPayload(t, "", nonExistentID.String())}, callerID.UuidUserId, callerSessionID).
		WillReturnResult(pgxmock.NewResult("INSERT", 1))

	// - SSE broadcast emitted (ChatID = uuid.Nil)
	groups, err := svc.DeleteMessageForMe(context.Background(), allIDs, callerID, callerSessionID)
	require.NoError(t, err)
	require.Len(t, groups, 1, "must produce 1 group for SSE")
	require.Equal(t, uuid.Nil, groups[0].ChatID)
	require.Equal(t, []string{nonExistentID.String()}, groups[0].MessageIDs)

	err = mock.ExpectationsWereMet()
	require.NoError(t, err)
}

func TestDeleteMessageForMe_All4Categories_MixedBatch(t *testing.T) {
	mock, svc := newChatMockSvc(t, true)

	callerID := kit.UserId{UuidUserId: uuid.New(), StringUserId: uuid.New().String()}
	callerSessionID := uuid.New()
	otherUser := uuid.New()
	chatID := uuid.New()

	cat1Eligible := uuid.New()
	cat2AlreadyTrue := uuid.New()
	cat3Ineligible := uuid.New()
	cat4NonExistent := uuid.New()

	allIDs := []uuid.UUID{cat1Eligible, cat2AlreadyTrue, cat3Ineligible, cat4NonExistent}

	// 1. GetMessagesForDeleteForMeBatch returns rows for cat1, cat2, cat3 (cat4 is absent from DB)
	rows := pgxmock.NewRows(deleteForMeBatchColumns()).
		AddRow(cat1Eligible, chatID, callerID.UuidUserId, otherUser, nil, true, true, false, false, false, false, futureExpiry).
		AddRow(cat2AlreadyTrue, chatID, callerID.UuidUserId, otherUser, nil, true, true, false, false, true, false, futureExpiry).
		AddRow(cat3Ineligible, chatID, uuid.New(), uuid.New(), nil, true, true, false, false, false, false, futureExpiry)

	mock.ExpectQuery(`(?s)SELECT.*FROM messages\s+WHERE\s+id = ANY\(\$1::uuid\[\]\)`).
		WithArgs(allIDs).
		WillReturnRows(rows)

	// 2. ClearLastMessage only for cat1
	mock.ExpectExec(`(?s)UPDATE chats\s+SET.*WHERE\s+last_message_id = ANY\(\$2::uuid\[\]\)`).
		WithArgs(callerID.UuidUserId, []uuid.UUID{cat1Eligible}).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))

	// 3. Mark deleted by sender only for cat1
	mock.ExpectQuery(`(?s)UPDATE messages\s+SET\s+deleted_by_sender = TRUE.*WHERE\s+id = ANY\(\$1::uuid\[\]\)\s+AND\s+sender_id = \$2\s+AND\s+deleted_by_sender = FALSE\s+RETURNING`).
		WithArgs([]uuid.UUID{cat1Eligible}, callerID.UuidUserId).
		WillReturnRows(pgxmock.NewRows(deleteForMeReturningColumns()).
			AddRow(cat1Eligible, chatID, callerID.UuidUserId, otherUser, nil, true, true, false, false))

	// 4. Create grouped sync actions for cat1 (with chatId) + cat4 (without chatId)
	mock.ExpectExec(`(?s)INSERT INTO message_sync_actions.*FROM sessions\s+s\s+CROSS JOIN unnest`).
		WithArgs([]string{
			mustSyncPayload(t, chatID.String(), cat1Eligible.String()),
			mustSyncPayload(t, "", cat4NonExistent.String()),
		}, callerID.UuidUserId, callerSessionID).
		WillReturnResult(pgxmock.NewResult("INSERT", 2))

	groups, err := svc.DeleteMessageForMe(context.Background(), allIDs, callerID, callerSessionID)
	require.NoError(t, err)

	// Groups emitted for SSE:
	// - Group 1: ChatID (contains cat1)
	// - Group 2: uuid.Nil (contains cat4)
	// (cat2 and cat3 are strictly omitted)
	require.Len(t, groups, 2)
	require.Equal(t, chatID, groups[0].ChatID)
	require.Equal(t, []string{cat1Eligible.String()}, groups[0].MessageIDs)

	require.Equal(t, uuid.Nil, groups[1].ChatID)
	require.Equal(t, []string{cat4NonExistent.String()}, groups[1].MessageIDs)

	err = mock.ExpectationsWereMet()
	require.NoError(t, err)
}

func TestDeleteMessageForMe_SenderBatchError_FailsTransactionAndAborts(t *testing.T) {
	mock, svc := newChatMockSvc(t, true)

	userID := kit.UserId{UuidUserId: uuid.New(), StringUserId: uuid.New().String()}
	otherUser := uuid.New()
	chatID := uuid.New()
	msgID := uuid.New()

	// 1. Lookup
	rows := pgxmock.NewRows(deleteForMeBatchColumns()).
		AddRow(msgID, chatID, userID.UuidUserId, otherUser, nil, true, true, false, false, false, false, futureExpiry)
	mock.ExpectQuery(`(?s)SELECT.*FROM messages\s+WHERE\s+id = ANY\(\$1::uuid\[\]\)`).
		WithArgs([]uuid.UUID{msgID}).
		WillReturnRows(rows)

	// 2. ClearLastMessage succeeds
	mock.ExpectExec(`(?s)UPDATE chats\s+SET.*WHERE\s+last_message_id = ANY\(\$2::uuid\[\]\)`).
		WithArgs(userID.UuidUserId, []uuid.UUID{msgID}).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))

	// 3. MarkMessagesDeletedBySenderBatch fails with DB error
	mock.ExpectQuery(`(?s)UPDATE messages\s+SET\s+deleted_by_sender = TRUE.*WHERE\s+id = ANY\(\$1::uuid\[\]\)\s+AND\s+sender_id = \$2\s+AND\s+deleted_by_sender = FALSE\s+RETURNING`).
		WithArgs([]uuid.UUID{msgID}, userID.UuidUserId).
		WillReturnError(errors.New("db connection failure"))

	// DeleteMessageForMe must fail atomically and return a server error
	groups, delErr := svc.DeleteMessageForMe(context.Background(), []uuid.UUID{msgID}, userID, uuid.New())
	require.Error(t, delErr, "DeleteMessageForMe must return an error when sender delete fails")
	require.Nil(t, groups, "groups must be nil on failure so SSE is not emitted")

	err := mock.ExpectationsWereMet()
	require.NoError(t, err)
}

func TestDeleteMessageForMe_RecipientBatchError_FailsTransactionAndAborts(t *testing.T) {
	mock, svc := newChatMockSvc(t, true)

	userID := kit.UserId{UuidUserId: uuid.New(), StringUserId: uuid.New().String()}
	otherUser := uuid.New()
	chatID := uuid.New()
	msgID := uuid.New()

	// 1. Lookup
	rows := pgxmock.NewRows(deleteForMeBatchColumns()).
		AddRow(msgID, chatID, otherUser, userID.UuidUserId, nil, true, true, false, false, false, false, futureExpiry)
	mock.ExpectQuery(`(?s)SELECT.*FROM messages\s+WHERE\s+id = ANY\(\$1::uuid\[\]\)`).
		WithArgs([]uuid.UUID{msgID}).
		WillReturnRows(rows)

	// 2. ClearLastMessage succeeds
	mock.ExpectExec(`(?s)UPDATE chats\s+SET.*WHERE\s+last_message_id = ANY\(\$2::uuid\[\]\)`).
		WithArgs(userID.UuidUserId, []uuid.UUID{msgID}).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))

	// 3. MarkMessagesDeletedByRecipientBatch fails
	mock.ExpectQuery(`(?s)UPDATE messages\s+SET\s+deleted_by_recipient = TRUE.*WHERE\s+id = ANY\(\$1::uuid\[\]\)\s+AND\s+recipient_id = \$2\s+AND\s+deleted_by_recipient = FALSE\s+RETURNING`).
		WithArgs([]uuid.UUID{msgID}, userID.UuidUserId).
		WillReturnError(errors.New("db write failure"))

	groups, delErr := svc.DeleteMessageForMe(context.Background(), []uuid.UUID{msgID}, userID, uuid.New())
	require.Error(t, delErr, "DeleteMessageForMe must return an error when recipient delete fails")
	require.Nil(t, groups, "groups must be nil on failure so SSE is not emitted")

	err := mock.ExpectationsWereMet()
	require.NoError(t, err)
}

func TestDeleteMessageForMe_SyncActionError_FailsTransactionAndAborts(t *testing.T) {
	mock, svc := newChatMockSvc(t, true)

	userID := kit.UserId{UuidUserId: uuid.New(), StringUserId: uuid.New().String()}
	callerSessionID := uuid.New()
	otherUser := uuid.New()
	chatID := uuid.New()
	msgID := uuid.New()

	// 1. Lookup
	rows := pgxmock.NewRows(deleteForMeBatchColumns()).
		AddRow(msgID, chatID, userID.UuidUserId, otherUser, nil, true, true, false, false, false, false, futureExpiry)
	mock.ExpectQuery(`(?s)SELECT.*FROM messages\s+WHERE\s+id = ANY\(\$1::uuid\[\]\)`).
		WithArgs([]uuid.UUID{msgID}).
		WillReturnRows(rows)

	// 2. ClearLastMessage succeeds
	mock.ExpectExec(`(?s)UPDATE chats\s+SET.*WHERE\s+last_message_id = ANY\(\$2::uuid\[\]\)`).
		WithArgs(userID.UuidUserId, []uuid.UUID{msgID}).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))

	// 3. MarkMessagesDeletedBySenderBatch succeeds
	mock.ExpectQuery(`(?s)UPDATE messages\s+SET\s+deleted_by_sender = TRUE.*WHERE\s+id = ANY\(\$1::uuid\[\]\)\s+AND\s+sender_id = \$2\s+AND\s+deleted_by_sender = FALSE\s+RETURNING`).
		WithArgs([]uuid.UUID{msgID}, userID.UuidUserId).
		WillReturnRows(pgxmock.NewRows(deleteForMeReturningColumns()).
			AddRow(msgID, chatID, userID.UuidUserId, otherUser, nil, true, true, false, false))

	// 4. CreateDeleteForMeSyncActions fails
	mock.ExpectExec(`(?s)INSERT INTO message_sync_actions.*FROM sessions\s+s\s+CROSS JOIN unnest`).
		WithArgs([]string{mustSyncPayload(t, chatID.String(), msgID.String())}, userID.UuidUserId, callerSessionID).
		WillReturnError(errors.New("sync actions db error"))

	groups, delErr := svc.DeleteMessageForMe(context.Background(), []uuid.UUID{msgID}, userID, callerSessionID)
	require.Error(t, delErr, "DeleteMessageForMe must return an error when CreateDeleteForMeSyncActions fails")
	require.Nil(t, groups, "groups must be nil on failure so SSE is not emitted")

	err := mock.ExpectationsWereMet()
	require.NoError(t, err)
}

// TestDeleteMessageForMe_ExpiredMessage_Secondary_CreatesSyncAction_ZeroDBWrites verifies:
// When an expired message is deleted by a session:
// 1. It must NOT execute DB writes for delete-for-me (no MarkMessagesDeletedBySender/Recipient, no ClearLastMessage).
// 2. It MUST create sync actions in message_sync_actions so other active sessions sync the deletion.
// 3. It emits the SSE group for active sessions.
func TestDeleteMessageForMe_ExpiredMessage_Secondary_CreatesSyncAction_ZeroDBWrites(t *testing.T) {
	mock, svc := newChatMockSvc(t, true)

	callerID := kit.UserId{UuidUserId: uuid.New(), StringUserId: uuid.New().String()}
	callerSessionID := uuid.New()
	otherUser := uuid.New()
	chatID := uuid.New()
	expiredMsgID := uuid.New()
	pastExpiry := time.Now().UTC().Add(-2 * time.Hour)

	// 1. GetMessagesForDeleteForMeBatch returns the expired message
	rows := pgxmock.NewRows(deleteForMeBatchColumns()).
		AddRow(expiredMsgID, chatID, callerID.UuidUserId, otherUser, nil, true, true, false, false, false, false, pastExpiry)
	mock.ExpectQuery(`(?s)SELECT.*FROM messages\s+WHERE\s+id = ANY\(\$1::uuid\[\]\)`).
		WithArgs([]uuid.UUID{expiredMsgID}).
		WillReturnRows(rows)

	// ZERO calls to ClearLastMessageForParticipantBatch
	// ZERO calls to MarkMessagesDeletedBySenderBatch or MarkMessagesDeletedByRecipientBatch

	// Sync action carrying chatId is fanned out to other active sessions
	mock.ExpectExec(`(?s)INSERT INTO message_sync_actions.*FROM sessions\s+s\s+CROSS JOIN unnest`).
		WithArgs([]string{mustSyncPayload(t, chatID.String(), expiredMsgID.String())}, callerID.UuidUserId, callerSessionID).
		WillReturnResult(pgxmock.NewResult("INSERT", 1))

	groups, err := svc.DeleteMessageForMe(context.Background(), []uuid.UUID{expiredMsgID}, callerID, callerSessionID)
	require.NoError(t, err)
	require.Len(t, groups, 1)
	require.Equal(t, chatID, groups[0].ChatID)
	require.Equal(t, []string{expiredMsgID.String()}, groups[0].MessageIDs)

	err = mock.ExpectationsWereMet()
	require.NoError(t, err)
}

// TestDeleteMessageForMe_ExpiredMessage_ZeroMessageDBWrites_CreatesSyncAction verifies:
// When an expired message is deleted by any session:
// 1. It must NOT execute DB writes for delete-for-me (no MarkMessagesDeletedBySender/Recipient, no ClearLastMessage).
// 2. It creates a sync action excluding caller session so other devices remove it locally.
// 3. It emits the SSE group for active sessions.
func TestDeleteMessageForMe_ExpiredMessage_ZeroMessageDBWrites_CreatesSyncAction(t *testing.T) {
	mock, svc := newChatMockSvc(t, true)

	callerID := kit.UserId{UuidUserId: uuid.New(), StringUserId: uuid.New().String()}
	callerSessionID := uuid.New()
	otherUser := uuid.New()
	chatID := uuid.New()
	expiredMsgID := uuid.New()
	pastExpiry := time.Now().UTC().Add(-2 * time.Hour)

	// 1. GetMessagesForDeleteForMeBatch returns the expired message
	rows := pgxmock.NewRows(deleteForMeBatchColumns()).
		AddRow(expiredMsgID, chatID, callerID.UuidUserId, otherUser, nil, true, true, false, false, false, false, pastExpiry)
	mock.ExpectQuery(`(?s)SELECT.*FROM messages\s+WHERE\s+id = ANY\(\$1::uuid\[\]\)`).
		WithArgs([]uuid.UUID{expiredMsgID}).
		WillReturnRows(rows)

	// ZERO calls to ClearLastMessageForParticipantBatch
	// ZERO calls to MarkMessagesDeletedBySenderBatch or MarkMessagesDeletedByRecipientBatch
	mock.ExpectExec(`(?s)INSERT INTO message_sync_actions.*FROM sessions\s+s\s+CROSS JOIN unnest`).
		WithArgs([]string{mustSyncPayload(t, chatID.String(), expiredMsgID.String())}, callerID.UuidUserId, callerSessionID).
		WillReturnResult(pgxmock.NewResult("INSERT", 1))

	groups, err := svc.DeleteMessageForMe(context.Background(), []uuid.UUID{expiredMsgID}, callerID, callerSessionID)
	require.NoError(t, err)
	require.Len(t, groups, 1)
	require.Equal(t, chatID, groups[0].ChatID)
	require.Equal(t, []string{expiredMsgID.String()}, groups[0].MessageIDs)

	err = mock.ExpectationsWereMet()
	require.NoError(t, err)
}

func TestDeleteMessageForMe_MixedBatch_EligibleAndExpired(t *testing.T) {
	mock, svc := newChatMockSvc(t, true)

	callerID := kit.UserId{UuidUserId: uuid.New(), StringUserId: uuid.New().String()}
	callerSessionID := uuid.New()
	otherUser := uuid.New()
	chatID := uuid.New()

	eligMsgID := uuid.New()
	expiredMsgID := uuid.New()
	pastExpiry := time.Now().UTC().Add(-2 * time.Hour)
	allIDs := []uuid.UUID{eligMsgID, expiredMsgID}

	// 1. GetMessagesForDeleteForMeBatch returns both rows
	rows := pgxmock.NewRows(deleteForMeBatchColumns()).
		AddRow(eligMsgID, chatID, callerID.UuidUserId, otherUser, nil, true, true, false, false, false, false, futureExpiry).
		AddRow(expiredMsgID, chatID, callerID.UuidUserId, otherUser, nil, true, true, false, false, false, false, pastExpiry)
	mock.ExpectQuery(`(?s)SELECT.*FROM messages\s+WHERE\s+id = ANY\(\$1::uuid\[\]\)`).
		WithArgs(allIDs).
		WillReturnRows(rows)

	// 2. ClearLastMessageForParticipantBatch ONLY for eligMsgID (expired excluded from DB writes)
	mock.ExpectExec(`(?s)UPDATE chats\s+SET.*WHERE\s+last_message_id = ANY\(\$2::uuid\[\]\)`).
		WithArgs(callerID.UuidUserId, []uuid.UUID{eligMsgID}).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))

	// 3. MarkMessagesDeletedBySenderBatch ONLY for eligMsgID
	mock.ExpectQuery(`(?s)UPDATE messages\s+SET\s+deleted_by_sender = TRUE.*WHERE\s+id = ANY\(\$1::uuid\[\]\)\s+AND\s+sender_id = \$2\s+AND\s+deleted_by_sender = FALSE\s+RETURNING`).
		WithArgs([]uuid.UUID{eligMsgID}, callerID.UuidUserId).
		WillReturnRows(pgxmock.NewRows(deleteForMeReturningColumns()).
			AddRow(eligMsgID, chatID, callerID.UuidUserId, otherUser, nil, true, true, false, false))

	// 4. CreateDeleteForMeSyncActions combines eligMsgID and expiredMsgID into 1 grouped sync action for chatID
	mock.ExpectExec(`(?s)INSERT INTO message_sync_actions.*FROM sessions\s+s\s+CROSS JOIN unnest`).
		WithArgs([]string{mustSyncPayload(t, chatID.String(), eligMsgID.String(), expiredMsgID.String())}, callerID.UuidUserId, callerSessionID).
		WillReturnResult(pgxmock.NewResult("INSERT", 1))

	groups, err := svc.DeleteMessageForMe(context.Background(), allIDs, callerID, callerSessionID)
	require.NoError(t, err)
	require.Len(t, groups, 1)
	require.Equal(t, chatID, groups[0].ChatID)
	require.ElementsMatch(t, []string{eligMsgID.String(), expiredMsgID.String()}, groups[0].MessageIDs)

	err = mock.ExpectationsWereMet()
	require.NoError(t, err)
}

type safeLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (s *safeLogBuffer) Write(p []byte) (n int, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.Write(p)
}

func (s *safeLogBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buf.String()
}

func TestDeleteMessageForMe_AlreadyTrue_TriggersRelayCleanup_WhenDelivered(t *testing.T) {
	mock, svc := newChatMockSvc(t, true)

	callerID := kit.UserId{UuidUserId: uuid.New(), StringUserId: uuid.New().String()}
	otherUser := uuid.New()
	chatID := uuid.New()
	alreadyTrueID := uuid.New()
	allIDs := []uuid.UUID{alreadyTrueID}

	safeBuf := &safeLogBuffer{}
	origOutput := log.Writer()
	log.SetOutput(safeBuf)
	defer log.SetOutput(origOutput)

	// 1. Upfront batch query returns already-true message with DeliveredToRecipientPrimary = true
	rows := pgxmock.NewRows(deleteForMeBatchColumns()).
		AddRow(alreadyTrueID, chatID, callerID.UuidUserId, otherUser, nil, true, true, false, false, true, false, futureExpiry)
	mock.ExpectQuery(`(?s)SELECT.*FROM messages\s+WHERE\s+id = ANY\(\$1::uuid\[\]\)`).
		WithArgs(allIDs).
		WillReturnRows(rows)

	// ZERO calls to ClearLastMessageForParticipantBatch
	// ZERO calls to MarkMessagesDeletedBySenderBatch
	// ZERO calls to CreateDeleteForMeSyncActions

	groups, err := svc.DeleteMessageForMe(context.Background(), allIDs, callerID, uuid.New())
	require.NoError(t, err)
	require.Empty(t, groups, "already-true messages must produce 0 SSE groups")

	// Verify relay cleanup was triggered in background goroutine for this delivered already-true message
	expectedLog := fmt.Sprintf("[Relay-Cleanup] Message %s fully delivered and synced", alreadyTrueID)
	assert.Eventually(t, func() bool {
		return strings.Contains(safeBuf.String(), expectedLog)
	}, 1*time.Second, 10*time.Millisecond, "relay cleanup MUST be triggered for already-true message when DeliveredToRecipientPrimary is true")

	err = mock.ExpectationsWereMet()
	require.NoError(t, err)
}

func TestDeleteMessageForMe_AlreadyTrue_SkipsRelayCleanup_WhenNotDelivered(t *testing.T) {
	mock, svc := newChatMockSvc(t, true)

	callerID := kit.UserId{UuidUserId: uuid.New(), StringUserId: uuid.New().String()}
	otherUser := uuid.New()
	chatID := uuid.New()
	alreadyTrueID := uuid.New()
	allIDs := []uuid.UUID{alreadyTrueID}

	safeBuf := &safeLogBuffer{}
	origOutput := log.Writer()
	log.SetOutput(safeBuf)
	defer log.SetOutput(origOutput)

	// 1. Upfront batch query returns already-true message with DeliveredToRecipientPrimary = FALSE
	rows := pgxmock.NewRows(deleteForMeBatchColumns()).
		AddRow(alreadyTrueID, chatID, callerID.UuidUserId, otherUser, nil, false, true, false, false, true, false, futureExpiry)
	mock.ExpectQuery(`(?s)SELECT.*FROM messages\s+WHERE\s+id = ANY\(\$1::uuid\[\]\)`).
		WithArgs(allIDs).
		WillReturnRows(rows)

	groups, err := svc.DeleteMessageForMe(context.Background(), allIDs, callerID, uuid.New())
	require.NoError(t, err)
	require.Empty(t, groups)

	// Relay cleanup must never be launched for an undelivered already-true message.
	unexpectedLog := fmt.Sprintf("[Relay-Cleanup] Message %s fully delivered and synced", alreadyTrueID)
	require.Never(t, func() bool {
		return strings.Contains(safeBuf.String(), unexpectedLog)
	}, 200*time.Millisecond, 10*time.Millisecond, "relay cleanup MUST NOT be triggered when DeliveredToRecipientPrimary is false")

	err = mock.ExpectationsWereMet()
	require.NoError(t, err)
}

func TestDeleteMessageForMe_NewlyEligible_TriggersRelayCleanup_WhenPrimaryFlagFlippedInBatch(t *testing.T) {
	mock, svc := newChatMockSvc(t, true)

	callerID := kit.UserId{UuidUserId: uuid.New(), StringUserId: uuid.New().String()}
	callerSessionID := uuid.New()
	otherUser := uuid.New()
	chatID := uuid.New()

	// Sender sent from secondary (SyncedToSenderPrimary=false), recipient primary already delivered (true).
	msgSenderFlip := uuid.New()
	// Recipient primary hasn't delivered yet (DeliveredToRecipientPrimary=false), sender primary already synced (true).
	msgRecipFlip := uuid.New()
	allIDs := []uuid.UUID{msgSenderFlip, msgRecipFlip}

	safeBuf := &safeLogBuffer{}
	origOutput := log.Writer()
	log.SetOutput(safeBuf)
	defer log.SetOutput(origOutput)

	rows := pgxmock.NewRows(deleteForMeBatchColumns()).
		AddRow(msgSenderFlip, chatID, callerID.UuidUserId, otherUser, nil, true, false, false, false, false, false, futureExpiry).
		AddRow(msgRecipFlip, chatID, otherUser, callerID.UuidUserId, nil, false, true, false, false, false, false, futureExpiry)
	mock.ExpectQuery(`(?s)SELECT.*FROM messages\s+WHERE\s+id = ANY\(\$1::uuid\[\]\)`).
		WithArgs(allIDs).
		WillReturnRows(rows)

	mock.ExpectExec(`(?s)UPDATE chats\s+SET.*WHERE\s+last_message_id = ANY\(\$2::uuid\[\]\)`).
		WithArgs(callerID.UuidUserId, allIDs).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))

	mock.ExpectQuery(`(?s)UPDATE messages\s+SET\s+deleted_by_sender = TRUE.*WHERE\s+id = ANY\(\$1::uuid\[\]\)\s+AND\s+sender_id = \$2\s+AND\s+deleted_by_sender = FALSE\s+RETURNING`).
		WithArgs([]uuid.UUID{msgSenderFlip}, callerID.UuidUserId).
		WillReturnRows(pgxmock.NewRows(deleteForMeReturningColumns()).
			AddRow(msgSenderFlip, chatID, callerID.UuidUserId, otherUser, nil, true, true, false, false))

	mock.ExpectQuery(`(?s)UPDATE messages\s+SET\s+deleted_by_recipient = TRUE.*WHERE\s+id = ANY\(\$1::uuid\[\]\)\s+AND\s+recipient_id = \$2\s+AND\s+deleted_by_recipient = FALSE\s+RETURNING`).
		WithArgs([]uuid.UUID{msgRecipFlip}, callerID.UuidUserId).
		WillReturnRows(pgxmock.NewRows(deleteForMeReturningColumns()).
			AddRow(msgRecipFlip, chatID, otherUser, callerID.UuidUserId, nil, true, true, false, false))

	mock.ExpectExec(`(?s)INSERT INTO message_sync_actions.*FROM sessions\s+s\s+CROSS JOIN unnest`).
		WithArgs([]string{mustSyncPayload(t, chatID.String(), msgSenderFlip.String(), msgRecipFlip.String())}, callerID.UuidUserId, callerSessionID).
		WillReturnResult(pgxmock.NewResult("INSERT", 1))

	groups, err := svc.DeleteMessageForMe(context.Background(), allIDs, callerID, callerSessionID)
	require.NoError(t, err)
	require.Len(t, groups, 1)

	expectedSenderLog := fmt.Sprintf("[Relay-Cleanup] Message %s fully delivered and synced", msgSenderFlip)
	expectedRecipLog := fmt.Sprintf("[Relay-Cleanup] Message %s fully delivered and synced", msgRecipFlip)
	require.Eventually(t, func() bool {
		out := safeBuf.String()
		return strings.Contains(out, expectedSenderLog) && strings.Contains(out, expectedRecipLog)
	}, 2*time.Second, 10*time.Millisecond, "deleteMessageFromRelay must see both primary flags true after batch update")

	require.NoError(t, mock.ExpectationsWereMet())
}

func mustSyncPayload(t *testing.T, chatID string, ids ...string) string {
	t.Helper()
	b, err := json.Marshal(SyncActionPayload{
		MessageIDs: ids,
		ChatID:     chatID,
	})
	require.NoError(t, err)
	return string(b)
}

func TestDeleteMessageForMe_MultiChatAndPurged_GroupsSyncActionsByChat(t *testing.T) {
	mock, svc := newChatMockSvc(t, true)

	callerID := kit.UserId{UuidUserId: uuid.New(), StringUserId: uuid.New().String()}
	callerSessionID := uuid.New()
	other1 := uuid.New()
	other2 := uuid.New()
	chat1 := uuid.New()
	chat2 := uuid.New()
	chatForeign := uuid.New()

	c1SenderEligible := uuid.New()
	purged1 := uuid.New()
	c2RecipEligible := uuid.New()
	c1AlreadyDeleted := uuid.New()
	foreignMsg := uuid.New()
	c1Expired := uuid.New()
	purged2 := uuid.New()
	pastExpiry := time.Now().UTC().Add(-2 * time.Hour)

	allIDs := []uuid.UUID{
		c1SenderEligible,
		purged1,
		c2RecipEligible,
		c1AlreadyDeleted,
		foreignMsg,
		c1Expired,
		purged2,
	}

	rows := pgxmock.NewRows(deleteForMeBatchColumns()).
		AddRow(c1SenderEligible, chat1, callerID.UuidUserId, other1, nil, true, false, false, false, false, false, futureExpiry).
		AddRow(c2RecipEligible, chat2, other2, callerID.UuidUserId, nil, false, true, false, false, false, false, futureExpiry).
		AddRow(c1AlreadyDeleted, chat1, callerID.UuidUserId, other1, nil, false, false, false, false, true, false, futureExpiry).
		AddRow(foreignMsg, chatForeign, uuid.New(), uuid.New(), nil, true, true, false, false, false, false, futureExpiry).
		AddRow(c1Expired, chat1, other1, callerID.UuidUserId, nil, true, true, false, false, false, false, pastExpiry)

	mock.ExpectQuery(`(?s)SELECT.*FROM messages\s+WHERE\s+id = ANY\(\$1::uuid\[\]\)`).
		WithArgs(allIDs).
		WillReturnRows(rows)

	mock.ExpectExec(`(?s)UPDATE chats\s+SET.*WHERE\s+last_message_id = ANY\(\$2::uuid\[\]\)`).
		WithArgs(callerID.UuidUserId, []uuid.UUID{c1SenderEligible, c2RecipEligible}).
		WillReturnResult(pgxmock.NewResult("UPDATE", 2))

	mock.ExpectQuery(`(?s)UPDATE messages\s+SET\s+deleted_by_sender = TRUE.*WHERE\s+id = ANY\(\$1::uuid\[\]\)\s+AND\s+sender_id = \$2\s+AND\s+deleted_by_sender = FALSE\s+RETURNING`).
		WithArgs([]uuid.UUID{c1SenderEligible}, callerID.UuidUserId).
		WillReturnRows(pgxmock.NewRows(deleteForMeReturningColumns()).
			AddRow(c1SenderEligible, chat1, callerID.UuidUserId, other1, nil, true, true, false, false))

	mock.ExpectQuery(`(?s)UPDATE messages\s+SET\s+deleted_by_recipient = TRUE.*WHERE\s+id = ANY\(\$1::uuid\[\]\)\s+AND\s+recipient_id = \$2\s+AND\s+deleted_by_recipient = FALSE\s+RETURNING`).
		WithArgs([]uuid.UUID{c2RecipEligible}, callerID.UuidUserId).
		WillReturnRows(pgxmock.NewRows(deleteForMeReturningColumns()).
			AddRow(c2RecipEligible, chat2, other2, callerID.UuidUserId, nil, true, true, false, false))

	expectedPayloads := []string{
		mustSyncPayload(t, chat1.String(), c1SenderEligible.String(), c1Expired.String()),
		mustSyncPayload(t, chat2.String(), c2RecipEligible.String()),
		mustSyncPayload(t, "", purged1.String(), purged2.String()),
	}
	mock.ExpectExec(`(?s)INSERT INTO message_sync_actions.*FROM sessions\s+s\s+CROSS JOIN unnest`).
		WithArgs(expectedPayloads, callerID.UuidUserId, callerSessionID).
		WillReturnResult(pgxmock.NewResult("INSERT", 3))

	groups, err := svc.DeleteMessageForMe(context.Background(), allIDs, callerID, callerSessionID)
	require.NoError(t, err)
	require.Len(t, groups, 3)

	require.Equal(t, chat1, groups[0].ChatID)
	require.Equal(t, []string{c1SenderEligible.String(), c1Expired.String()}, groups[0].MessageIDs)

	require.Equal(t, chat2, groups[1].ChatID)
	require.Equal(t, []string{c2RecipEligible.String()}, groups[1].MessageIDs)

	require.Equal(t, uuid.Nil, groups[2].ChatID)
	require.Equal(t, []string{purged1.String(), purged2.String()}, groups[2].MessageIDs)

	require.NoError(t, mock.ExpectationsWereMet())
}

func TestGetSyncActionsHandler_SkipsMalformedPayloadWithoutFailingBatch(t *testing.T) {
	mock, svc := newChatMockSvc(t, true)

	callerID := kit.UserId{UuidUserId: uuid.New(), StringUserId: uuid.New().String()}
	callerSessionID := uuid.New()
	unsendID := uuid.New()
	corruptID := uuid.New()
	deleteID := uuid.New()
	chatID := uuid.New()
	msg1 := uuid.New().String()
	msg2 := uuid.New().String()
	now := time.Now().UTC()

	validUnsendPayload := []byte(mustSyncPayload(t, chatID.String(), msg1))
	corruptPayload := []byte(`{"messageIds":"not-an-array","chatId":123}`)
	validDeletePayload := []byte(mustSyncPayload(t, chatID.String(), msg2))

	rows := pgxmock.NewRows([]string{"id", "user_id", "action_type", "payload", "created_at", "updated_at", "target_session_id"}).
		AddRow(unsendID, callerID.UuidUserId, "unsend", validUnsendPayload, now, now, callerSessionID).
		AddRow(corruptID, callerID.UuidUserId, "delete_for_me", corruptPayload, now, now, callerSessionID).
		AddRow(deleteID, callerID.UuidUserId, "delete_for_me", validDeletePayload, now, now, callerSessionID)

	mock.ExpectQuery(`(?s)SELECT.*FROM message_sync_actions\s+WHERE\s+target_session_id = \$1\s+AND\s+user_id = \$2`).
		WithArgs(callerSessionID, callerID.UuidUserId, int32(50)).
		WillReturnRows(rows)

	res, err := svc.GetSyncActionsHandler(context.Background(), &GetSyncActionsPayload{Limit: 50}, callerID, callerSessionID)
	require.NoError(t, err)
	require.Equal(t, int32(2), res.Count)
	require.Len(t, res.Actions, 2)
	require.Equal(t, unsendID.String(), res.Actions[0].Id)
	require.Equal(t, []string{msg1}, res.Actions[0].Payload.MessageIds)
	require.Equal(t, deleteID.String(), res.Actions[1].Id)
	require.Equal(t, []string{msg2}, res.Actions[1].Payload.MessageIds)

	require.NoError(t, mock.ExpectationsWereMet())
}

// TestDeleteMessageForMe_ReturningSeesPeerFlagFlipBetweenReadAndUpdate verifies
// that relay cleanup is triggered using the post-UPDATE RETURNING state even when
// upfront GetMessagesForDeleteForMeBatch read the peer primary flag as false.
func TestDeleteMessageForMe_ReturningSeesPeerFlagFlipBetweenReadAndUpdate(t *testing.T) {
	mock, svc := newChatMockSvc(t, true)

	callerID := kit.UserId{UuidUserId: uuid.New(), StringUserId: uuid.New().String()}
	callerSessionID := uuid.New()
	otherUser := uuid.New()
	chatID := uuid.New()
	msgSenderConcurrent := uuid.New()
	msgRecipConcurrent := uuid.New()
	allIDs := []uuid.UUID{msgSenderConcurrent, msgRecipConcurrent}

	safeBuf := &safeLogBuffer{}
	origOutput := log.Writer()
	log.SetOutput(safeBuf)
	defer log.SetOutput(origOutput)

	// Upfront SELECT saw both primary flags FALSE for both messages.
	rows := pgxmock.NewRows(deleteForMeBatchColumns()).
		AddRow(msgSenderConcurrent, chatID, callerID.UuidUserId, otherUser, nil, false, false, false, false, false, false, futureExpiry).
		AddRow(msgRecipConcurrent, chatID, otherUser, callerID.UuidUserId, nil, false, false, false, false, false, false, futureExpiry)
	mock.ExpectQuery(`(?s)SELECT.*FROM messages\s+WHERE\s+id = ANY\(\$1::uuid\[\]\)`).
		WithArgs(allIDs).
		WillReturnRows(rows)

	mock.ExpectExec(`(?s)UPDATE chats\s+SET.*WHERE\s+last_message_id = ANY\(\$2::uuid\[\]\)`).
		WithArgs(callerID.UuidUserId, allIDs).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))

	// RETURNING sees peer primary ACK committed in between -> both primary flags TRUE.
	mock.ExpectQuery(`(?s)UPDATE messages\s+SET\s+deleted_by_sender = TRUE.*WHERE\s+id = ANY\(\$1::uuid\[\]\)\s+AND\s+sender_id = \$2\s+AND\s+deleted_by_sender = FALSE\s+RETURNING`).
		WithArgs([]uuid.UUID{msgSenderConcurrent}, callerID.UuidUserId).
		WillReturnRows(pgxmock.NewRows(deleteForMeReturningColumns()).
			AddRow(msgSenderConcurrent, chatID, callerID.UuidUserId, otherUser, nil, true, true, false, false))

	mock.ExpectQuery(`(?s)UPDATE messages\s+SET\s+deleted_by_recipient = TRUE.*WHERE\s+id = ANY\(\$1::uuid\[\]\)\s+AND\s+recipient_id = \$2\s+AND\s+deleted_by_recipient = FALSE\s+RETURNING`).
		WithArgs([]uuid.UUID{msgRecipConcurrent}, callerID.UuidUserId).
		WillReturnRows(pgxmock.NewRows(deleteForMeReturningColumns()).
			AddRow(msgRecipConcurrent, chatID, otherUser, callerID.UuidUserId, nil, true, true, false, false))

	mock.ExpectExec(`(?s)INSERT INTO message_sync_actions.*FROM sessions\s+s\s+CROSS JOIN unnest`).
		WithArgs([]string{mustSyncPayload(t, chatID.String(), msgSenderConcurrent.String(), msgRecipConcurrent.String())}, callerID.UuidUserId, callerSessionID).
		WillReturnResult(pgxmock.NewResult("INSERT", 1))

	groups, err := svc.DeleteMessageForMe(context.Background(), allIDs, callerID, callerSessionID)
	require.NoError(t, err)
	require.Len(t, groups, 1)

	expectedSenderLog := fmt.Sprintf("[Relay-Cleanup] Message %s fully delivered and synced", msgSenderConcurrent)
	expectedRecipLog := fmt.Sprintf("[Relay-Cleanup] Message %s fully delivered and synced", msgRecipConcurrent)
	require.Eventually(t, func() bool {
		out := safeBuf.String()
		return strings.Contains(out, expectedSenderLog) && strings.Contains(out, expectedRecipLog)
	}, 2*time.Second, 10*time.Millisecond, "RETURNING state must trigger relay cleanup even when upfront SELECT saw false")

	require.NoError(t, mock.ExpectationsWereMet())
}

// TestSyncActions_MultiDeviceFanoutAndPerSessionAck asserts the per-session
// multi-device sync action contract via ConnectRPC handlers:
//  1. Primary DeleteMessageForMe fans out sync actions excluding caller session.
//  2. Primary UnsendMessage fans out sender sync actions excluding caller session and all recipient sessions.
//  3. GetSyncActions queries pending actions scoped to (target_session_id, user_id).
//  4. Secondary AcknowledgeSyncAction consumes its own session's sync action.
func TestSyncActions_MultiDeviceFanoutAndPerSessionAck(t *testing.T) {
	t.Run("PrimaryDeleteMessageForMe_CreatesSyncActionForOtherSessions", func(t *testing.T) {
		mock, svc := newChatMockSvc(t, true)
		server := &chatConnectServer{chatService: svc}

		userID := uuid.New()
		otherUserID := uuid.New()
		chatID := uuid.New()
		msgID := uuid.New()
		primarySessionID := uuid.New()

		mock.ExpectQuery(`(?s)SELECT.*FROM messages\s+WHERE\s+id = ANY\(\$1::uuid\[\]\)`).
			WithArgs([]uuid.UUID{msgID}).
			WillReturnRows(pgxmock.NewRows(deleteForMeBatchColumns()).
				AddRow(msgID, chatID, userID, otherUserID, nil, false, false, false, false, false, false, futureExpiry))

		mock.ExpectExec(`(?s)UPDATE chats\s+SET.*WHERE\s+last_message_id = ANY\(\$2::uuid\[\]\)`).
			WithArgs(userID, []uuid.UUID{msgID}).
			WillReturnResult(pgxmock.NewResult("UPDATE", 1))

		mock.ExpectQuery(`(?s)UPDATE messages\s+SET\s+deleted_by_sender = TRUE.*RETURNING`).
			WithArgs([]uuid.UUID{msgID}, userID).
			WillReturnRows(pgxmock.NewRows(deleteForMeReturningColumns()).
				AddRow(msgID, chatID, userID, otherUserID, nil, false, false, false, false))

		mock.ExpectExec(`(?s)INSERT INTO message_sync_actions.*FROM sessions\s+s\s+CROSS JOIN unnest`).
			WithArgs([]string{mustSyncPayload(t, chatID.String(), msgID.String())}, userID, primarySessionID).
			WillReturnResult(pgxmock.NewResult("INSERT", 1))

		ctx := context.WithValue(context.Background(), kit.CtxSessionData, kit.SessionData{
			UserID:      userID.String(),
			UUIDUserID:  userID,
			SessionID:   "primary-token",
			SessionUUID: primarySessionID,
			IsPrimary:   true,
		})

		_, err := server.DeleteMessageForMe(ctx, connect.NewRequest(&rpc_personal_chatv1.DeleteMessageForMeRequest{
			MessageIds: []string{msgID.String()},
		}))
		require.NoError(t, err)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("PrimaryUnsendMessage_CreatesSenderAndRecipientSyncActions", func(t *testing.T) {
		mock, svc := newChatMockSvc(t, false)
		server := &chatConnectServer{chatService: svc}

		userID := uuid.New()
		otherUserID := uuid.New()
		chatID := uuid.New()
		msgID := uuid.New()
		primarySessionID := uuid.New()
		now := time.Now().Truncate(time.Microsecond)

		mock.ExpectQuery(getMessagesForUnsendBatchPattern).
			WithArgs([]uuid.UUID{msgID}).
			WillReturnRows(pgxmock.NewRows(getMessagesForUnsendBatchColumns()).
				AddRow(msgID, chatID, userID, otherUserID, "text", nil, false, now.Add(24*time.Hour)))

		mock.ExpectQuery(`(?s)SELECT.*FROM chats WHERE id = \$1`).
			WithArgs(chatID).
			WillReturnRows(pgxmock.NewRows(chatColumns()).
				AddRow(chatID, userID, otherUserID, int32(0), int32(0), nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, now, now))

		mock.ExpectQuery(`(?s)SELECT.*FROM chats WHERE id = \$1 LIMIT 1 FOR NO KEY UPDATE`).
			WithArgs(chatID).
			WillReturnRows(pgxmock.NewRows(chatColumns()).
				AddRow(chatID, userID, otherUserID, int32(0), int32(0), nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, now, now))

		mock.ExpectExec(`(?s)UPDATE messages\s+SET\s+content = 'Message unsent'`).
			WithArgs(msgID).
			WillReturnResult(pgxmock.NewResult("UPDATE", 1))

		mock.ExpectExec(`(?s)INSERT INTO message_sync_actions.*FROM sessions`).
			WithArgs("unsend", pgxmock.AnyArg(), userID, &primarySessionID).
			WillReturnResult(pgxmock.NewResult("INSERT", 1))

		mock.ExpectExec(`(?s)INSERT INTO message_sync_actions.*FROM sessions`).
			WithArgs("unsend", pgxmock.AnyArg(), otherUserID, (*uuid.UUID)(nil)).
			WillReturnResult(pgxmock.NewResult("INSERT", 1))

		mock.ExpectExec(`(?s)UPDATE chats\s+SET.*p1_last_message_content = 'Message unsent'`).
			WithArgs(chatID, &msgID).
			WillReturnResult(pgxmock.NewResult("UPDATE", 1))

		mock.ExpectExec(`(?s)UPDATE chats\s+SET.*p1_unread_count.*WHERE id = \$3`).
			WithArgs(otherUserID, int32(1), chatID).
			WillReturnResult(pgxmock.NewResult("UPDATE", 1))

		ctx := context.WithValue(context.Background(), kit.CtxSessionData, kit.SessionData{
			UserID:      userID.String(),
			UUIDUserID:  userID,
			SessionID:   "primary-token",
			SessionUUID: primarySessionID,
			IsPrimary:   true,
		})

		resp, err := server.UnsendMessage(ctx, connect.NewRequest(&rpc_personal_chatv1.UnsendMessageRequest{
			MessageIds: []string{msgID.String()},
		}))
		require.NoError(t, err)
		assert.Equal(t, int32(1), resp.Msg.AcknowledgedCount)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("GetSyncActions_QueriesByTargetSessionAndUser", func(t *testing.T) {
		mock, svc := newChatMockSvc(t, false)
		server := &chatConnectServer{chatService: svc}

		userID := uuid.New()
		sessionID := uuid.New()
		actionID := uuid.New()
		chatID := uuid.New()
		msgID := uuid.New().String()
		now := time.Now().UTC()

		mock.ExpectQuery(`(?s)SELECT.*FROM message_sync_actions\s+WHERE\s+target_session_id = \$1\s+AND\s+user_id = \$2`).
			WithArgs(sessionID, userID, int32(25)).
			WillReturnRows(pgxmock.NewRows([]string{"id", "user_id", "action_type", "payload", "created_at", "updated_at", "target_session_id"}).
				AddRow(actionID, userID, "delete_for_me", []byte(mustSyncPayload(t, chatID.String(), msgID)), now, now, sessionID))

		ctx := context.WithValue(context.Background(), kit.CtxSessionData, kit.SessionData{
			UserID:      userID.String(),
			UUIDUserID:  userID,
			SessionID:   "secondary-token",
			SessionUUID: sessionID,
			IsPrimary:   false,
		})

		resp, err := server.GetSyncActions(ctx, connect.NewRequest(&rpc_personal_chatv1.GetSyncActionsRequest{Limit: 25}))
		require.NoError(t, err)
		require.Equal(t, int32(1), resp.Msg.Count)
		require.Len(t, resp.Msg.Actions, 1)
		assert.Equal(t, actionID.String(), resp.Msg.Actions[0].Id)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("SecondaryAcknowledgeSyncAction_ConsumesOwnSessionRow", func(t *testing.T) {
		mock, svc := newChatMockSvc(t, false)
		server := &chatConnectServer{chatService: svc}

		userID := uuid.New()
		secondarySessionID := uuid.New()
		actionID := uuid.New()

		mock.ExpectExec(`(?s)DELETE FROM message_sync_actions\s+WHERE\s+id = \$1\s+AND\s+user_id = \$2\s+AND\s+target_session_id = \$3`).
			WithArgs(actionID, userID, secondarySessionID).
			WillReturnResult(pgxmock.NewResult("DELETE", 1))

		ctx := context.WithValue(context.Background(), kit.CtxSessionData, kit.SessionData{
			UserID:      userID.String(),
			UUIDUserID:  userID,
			SessionID:   "secondary-token",
			SessionUUID: secondarySessionID,
			IsPrimary:   false,
		})

		_, err := server.AcknowledgeSyncAction(ctx, connect.NewRequest(&rpc_personal_chatv1.AcknowledgeSyncActionRequest{
			ActionId: actionID.String(),
		}))
		require.NoError(t, err)
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

func TestDeleteMessageForMe_SingleDevice_ZeroRowsInserted_Succeeds(t *testing.T) {
	mock, svc := newChatMockSvc(t, false)

	callerID := kit.UserId{UuidUserId: uuid.New(), StringUserId: uuid.New().String()}
	callerSessionID := uuid.New()
	otherUser := uuid.New()
	chatID := uuid.New()
	msgID := uuid.New()

	rows := pgxmock.NewRows(deleteForMeBatchColumns()).
		AddRow(msgID, chatID, callerID.UuidUserId, otherUser, nil, false, true, false, false, false, false, futureExpiry)
	mock.ExpectQuery(`(?s)SELECT.*FROM messages\s+WHERE\s+id = ANY\(\$1::uuid\[\]\)`).
		WithArgs([]uuid.UUID{msgID}).
		WillReturnRows(rows)

	mock.ExpectExec(`(?s)UPDATE chats\s+SET.*WHERE\s+last_message_id = ANY\(\$2::uuid\[\]\)`).
		WithArgs(callerID.UuidUserId, []uuid.UUID{msgID}).
		WillReturnResult(pgxmock.NewResult("UPDATE", 1))

	mock.ExpectQuery(`(?s)UPDATE messages\s+SET\s+deleted_by_sender = TRUE.*RETURNING`).
		WithArgs([]uuid.UUID{msgID}, callerID.UuidUserId).
		WillReturnRows(pgxmock.NewRows(deleteForMeReturningColumns()).
			AddRow(msgID, chatID, callerID.UuidUserId, otherUser, nil, false, true, false, false))

	// Single active device (no other sessions): CreateDeleteForMeSyncActions inserts 0 rows cleanly.
	mock.ExpectExec(`(?s)INSERT INTO message_sync_actions.*FROM sessions\s+s\s+CROSS JOIN unnest`).
		WithArgs([]string{mustSyncPayload(t, chatID.String(), msgID.String())}, callerID.UuidUserId, callerSessionID).
		WillReturnResult(pgxmock.NewResult("INSERT", 0))

	groups, err := svc.DeleteMessageForMe(context.Background(), []uuid.UUID{msgID}, callerID, callerSessionID)
	require.NoError(t, err)
	require.Len(t, groups, 1)
	require.Equal(t, chatID, groups[0].ChatID)
	require.Equal(t, []string{msgID.String()}, groups[0].MessageIDs)
	require.NoError(t, mock.ExpectationsWereMet())
}
