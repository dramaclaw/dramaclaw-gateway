package model

import (
	"errors"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// AudioCreation persists the public async handle for a synchronous Ark request.
// A scoped, deterministic primary key serializes idempotent submissions across instances.
type AudioCreation struct {
	ID              string `gorm:"primaryKey;size:80"`
	UserID          int
	TokenID         int
	ChannelID       int
	RequestID       string `gorm:"size:128"`
	RequestHash     string `gorm:"size:64"`
	Status          string `gorm:"size:16"`
	Results         string `gorm:"type:text"`
	Failure         string
	CreatedAt       time.Time
	ReservedQuota   int
	ActualQuota     int
	SubscriptionID  int
	BillingStatus   string `gorm:"size:20;index:idx_audio_billing_due,priority:1"`
	BillingAttempts int
	BillingRetryAt  int64  `gorm:"index:idx_audio_billing_due,priority:2"`
	BillingLog      string `gorm:"type:text"`
}

func (t *AudioCreation) Claim() (bool, error) {
	err := DB.Create(t).Error
	if err == nil {
		return true, nil
	}
	previous, lookupErr := GetAudioCreation(t.ID, t.UserID, t.TokenID)
	if lookupErr != nil {
		return false, err
	}
	*t = *previous
	return false, nil
}

func GetAudioCreation(id string, user, token int) (*AudioCreation, error) {
	var t AudioCreation
	err := DB.Where("id = ? AND user_id = ? AND token_id = ?", id, user, token).Take(&t).Error
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func (t *AudioCreation) Transition(from, to, results, failure string) error {
	// A result can contain signed URLs. Exclude parameters from SQL logging even in debug mode.
	fields := map[string]any{"status": to, "results": results, "failure": failure,
		"reserved_quota": t.ReservedQuota, "actual_quota": t.ActualQuota, "subscription_id": t.SubscriptionID,
		"billing_status": t.BillingStatus, "billing_log": t.BillingLog, "billing_retry_at": t.BillingRetryAt}
	res := DB.Session(&gorm.Session{Logger: logger.Discard}).Model(&AudioCreation{}).Where("id = ? AND status = ?", t.ID, from).Updates(fields)
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected != 1 {
		return errors.New("audio task state changed")
	}
	return nil
}
