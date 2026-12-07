package model

import (
	"github.com/stretchr/testify/require"
	"testing"
)

func TestRejectedArkAudioRefundsSubscriptionOnce(t *testing.T) {
	require.NoError(t, DB.AutoMigrate(&AudioCreation{}, &SubscriptionPreConsumeRecord{}))
	sub := UserSubscription{UserId: 6241, AmountTotal: 1000, AmountUsed: 350}
	require.NoError(t, DB.Create(&sub).Error)
	token := Token{UserId: sub.UserId, Key: "ark-refund-subscription", RemainQuota: 20, UsedQuota: 100}
	require.NoError(t, DB.Create(&token).Error)
	task := AudioCreation{ID: "ark-sub-refund", RequestID: "ark-rejected", UserID: sub.UserId, TokenID: token.Id, SubscriptionID: sub.Id, Status: "failed", BillingStatus: "pending", ReservedQuota: 100}
	record := SubscriptionPreConsumeRecord{RequestId: task.RequestID, UserId: task.UserID, UserSubscriptionId: sub.Id, PreConsumed: 100, Status: "consumed"}
	require.NoError(t, DB.Create(&record).Error)
	require.NoError(t, DB.Create(&task).Error)
	t.Cleanup(func() { DB.Delete(&record); DB.Delete(&task); DB.Delete(&token); DB.Delete(&sub) })
	require.NoError(t, SettleAudioCreation(task.ID))
	require.NoError(t, SettleAudioCreation(task.ID))
	require.NoError(t, DB.First(&sub, sub.Id).Error)
	require.EqualValues(t, 250, sub.AmountUsed)
	require.NoError(t, DB.First(&token, token.Id).Error)
	require.Equal(t, 120, token.RemainQuota)
	require.Zero(t, token.UsedQuota)
	require.NoError(t, DB.First(&record, record.Id).Error)
	require.Equal(t, "refunded", record.Status)
}
