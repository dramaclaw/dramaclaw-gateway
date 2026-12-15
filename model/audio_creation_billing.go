package model

import (
	"errors"
	"fmt"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

func dueAudioBilling() *gorm.DB {
	return DB.Model(&AudioCreation{}).Where("billing_status = ? AND billing_retry_at <= ?", "pending", time.Now().Unix())
}

func PendingAudioBillingIDs(limit int) ([]string, error) {
	var ids []string
	err := dueAudioBilling().Order("billing_retry_at, id").Limit(limit).Pluck("id", &ids).Error
	return ids, err
}

// SettleAudioCreation uses the persisted receipt for both the initial attempt and retries.
// The status transition and both balance adjustments commit or roll back together.
func SettleAudioCreation(id string) error {
	var task AudioCreation
	var token Token
	var delta int
	var won bool
	err := DB.Transaction(func(tx *gorm.DB) error {
		err := lockForUpdate(tx).Omit("results").Where("id = ? AND billing_status = ?", id, "pending").Take(&task).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if task.BillingRetryAt > time.Now().Unix() {
			return nil
		}
		if task.ActualQuota < 0 || task.ReservedQuota < 0 || (task.Status != "succeeded" && task.Status != "failed") {
			return errors.New("invalid audio billing receipt")
		}
		status := "settled"
		if task.Status == "failed" {
			status = "refunded"
		}
		claim := tx.Model(&task).Where("billing_status = ?", "pending").Updates(map[string]any{"billing_status": status, "billing_retry_at": 0})
		if claim.Error != nil || claim.RowsAffected == 0 {
			return claim.Error
		}
		delta = task.ActualQuota - task.ReservedQuota
		if delta != 0 {
			if task.SubscriptionID > 0 {
				if err := applySubscriptionQuotaDelta(tx, task.SubscriptionID, int64(delta)); err != nil {
					return err
				}
				if status == "refunded" {
					if err := tx.Model(&SubscriptionPreConsumeRecord{}).Where("request_id = ? AND user_subscription_id = ?", task.RequestID, task.SubscriptionID).Update("status", "refunded").Error; err != nil {
						return err
					}
				}
			} else {
				wallet := tx.Model(&User{}).Where("id = ?", task.UserID)
				if delta > 0 {
					wallet = wallet.Where("quota >= ?", delta)
				}
				result := wallet.Update("quota", gorm.Expr("quota - ?", delta))
				if result.Error != nil {
					return result.Error
				}
				if result.RowsAffected == 0 {
					return errors.New("insufficient audio task wallet balance or missing user")
				}
			}
			if task.TokenID > 0 {
				if err := tx.Select("id", "key").First(&token, task.TokenID).Error; err != nil {
					return err
				}
				funding := tx.Model(&token)
				if delta > 0 {
					funding = funding.Where("unlimited_quota = ? OR remain_quota >= ?", true, delta)
				}
				result := funding.Updates(map[string]any{"remain_quota": gorm.Expr("remain_quota - ?", delta), "used_quota": gorm.Expr("used_quota + ?", delta)})
				if result.Error != nil {
					return result.Error
				}
				if result.RowsAffected == 0 {
					return errors.New("insufficient audio task token balance")
				}
			}
		}
		if status == "settled" {
			if err := tx.Model(&User{}).Where("id = ?", task.UserID).Updates(map[string]any{"used_quota": gorm.Expr("used_quota + ?", task.ActualQuota), "request_count": gorm.Expr("request_count + 1")}).Error; err != nil {
				return err
			}
			if err := tx.Model(&Channel{}).Where("id = ?", task.ChannelID).Update("used_quota", gorm.Expr("used_quota + ?", task.ActualQuota)).Error; err != nil {
				return err
			}
		}
		won = true
		return nil
	})
	if err != nil {
		if task.ID != "" {
			attempt := task.BillingAttempts + 1
			fields := map[string]any{"billing_attempts": attempt, "billing_retry_at": time.Now().Unix() + min(int64(30)<<min(attempt-1, 6), 1800)}
			if attempt >= 12 {
				fields["billing_status"] = "manual_review"
			}
			if retryErr := DB.Model(&AudioCreation{}).Where("id = ? AND billing_status = ? AND billing_attempts = ?", id, "pending", task.BillingAttempts).Updates(fields).Error; retryErr != nil {
				return fmt.Errorf("audio settlement: %v; schedule retry: %w", err, retryErr)
			}
		}
		return err
	}
	if !won {
		return nil
	}
	if delta != 0 {
		if task.SubscriptionID == 0 {
			if err := cacheIncrUserQuota(task.UserID, int64(-delta)); err != nil {
				common.SysError(err.Error())
			}
		}
		if common.RedisEnabled && token.Key != "" {
			if _, err := cacheApplyTokenQuotaDelta(task.TokenID, token.Key, int64(-delta)); err != nil {
				common.SysError(err.Error())
			}
		}
	}
	if task.Status == "succeeded" && task.BillingLog != "" {
		var log RecordTaskBillingLogParams
		if err := common.UnmarshalJsonStr(task.BillingLog, &log); err != nil {
			return err
		}
		RecordTaskBillingLog(log)
	}
	return nil
}
