package controller

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	ark "github.com/QuantumNous/new-api/relay/channel/doubao_audio"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/bytedance/gopkg/util/gopool"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

const arkAudioTimeout = 15 * time.Minute

var audioWorkers sync.WaitGroup

// DrainAudioTasks is called after HTTP handlers have drained, so no new workers can start.
func DrainAudioTasks(ctx context.Context) {
	done := make(chan struct{})
	go func() { audioWorkers.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
		common.SysError("audio task shutdown deadline exceeded")
	}
}

func audioTaskError(c *gin.Context, status int, msg string) {
	c.JSON(status, gin.H{"error": gin.H{"message": msg}})
}

func parseSeed15Request(body []byte) (ark.Seed15Request, error) {
	var r ark.Seed15Request
	var fields map[string]json.RawMessage
	if err := common.Unmarshal(body, &fields); err != nil {
		return r, errors.New("expected a JSON object")
	}
	for k, v := range fields {
		switch k {
		case "model", "operation", "input", "references", "target_language":
		default:
			return r, errors.New("unsupported audio task field")
		}
		if string(v) == "null" {
			return r, errors.New("null audio task field")
		}
	}
	if v, ok := fields["references"]; ok {
		var refs []map[string]json.RawMessage
		if common.Unmarshal(v, &refs) != nil {
			return r, errors.New("invalid references")
		}
		for _, ref := range refs {
			if len(ref) != 2 || ref["type"] == nil || ref["url"] == nil {
				return r, errors.New("reference requires type and url only")
			}
		}
	}
	if common.Unmarshal(body, &r) != nil {
		return r, errors.New("invalid audio task request")
	}
	if r.Operation == "dubbing" && fields["input"] != nil {
		return r, errors.New("dubbing does not accept input")
	}
	if r.Operation != "dubbing" && fields["target_language"] != nil {
		return r, errors.New("target_language is only supported for dubbing")
	}
	return r, nil
}

func audioDurationInput(operation string, ms int) *billingexpr.RequestInput {
	b, _ := common.Marshal(map[string]any{"operation": operation, "duration_ms": ms, "duration": float64(ms) / 1000})
	return &billingexpr.RequestInput{Body: b}
}

func CreateAudioTask(c *gin.Context) {
	storage, err := common.GetBodyStorage(c)
	if err != nil {
		audioTaskError(c, 400, "unable to read request")
		return
	}
	raw, err := storage.Bytes()
	if err != nil {
		audioTaskError(c, 400, "unable to read request")
		return
	}
	r, err := parseSeed15Request(raw)
	if err != nil {
		audioTaskError(c, 400, err.Error())
		return
	}
	info := relaycommon.GenRelayInfoOpenAIAudio(c, nil)
	info.InitChannelMeta(c)
	if info.ChannelType != constant.ChannelTypeDoubaoAudio {
		audioTaskError(c, 400, "channel does not support audio tasks")
		return
	}
	if err := helper.ModelMappedHelper(c, info, nil); err != nil {
		audioTaskError(c, 400, "invalid model mapping")
		return
	}
	submitAudioCreation(c, info, r)
}

func submitAudioCreation(c *gin.Context, info *relaycommon.RelayInfo, r ark.Seed15Request) {
	upstream := info.UpstreamModelName
	if upstream == "seed-audio-1.5" {
		upstream = constant.SeedAudio15Model
	}
	if upstream != constant.SeedAudio15Model && !(constant.IsSeedAudio15Model(r.Model) && strings.HasPrefix(upstream, "ep-")) {
		audioTaskError(c, 400, "unsupported audio task model")
		return
	}
	payload, err := r.Payload(upstream)
	if err != nil {
		audioTaskError(c, 400, err.Error())
		return
	}
	key := strings.TrimSpace(c.GetHeader("Idempotency-Key"))
	id := model.GenerateTaskID()
	if key != "" {
		id = fmt.Sprintf("task_%x", sha256.Sum256([]byte(fmt.Sprintf("%d:%d:%s", info.UserId, info.TokenId, key))))
	}
	normalized, _ := common.Marshal(r)
	fingerprint := fmt.Sprintf("%x", sha256.Sum256(normalized))
	task := model.AudioCreation{ID: id, UserID: info.UserId, TokenID: info.TokenId, ChannelID: info.ChannelId, RequestID: info.RequestId, RequestHash: fingerprint, Status: "queued"}
	claimed, err := task.Claim()
	if err != nil {
		audioTaskError(c, 500, "unable to store audio task")
		return
	}
	if !claimed {
		if task.RequestHash != fingerprint {
			audioTaskError(c, 409, "Idempotency-Key already used with different input")
			return
		}
		if r.OutputFormat != "" {
			waitForSpeech(c, id, r.OutputFormat, nil)
			return
		}
		writeAudioCreation(c, &task)
		return
	}
	c.Set("seed_audio_creation", true)
	maxSeconds := r.MaxBillableSeconds()
	info.BillingRequestInput = audioDurationInput(r.Operation, maxSeconds*1000)
	price, err := helper.ModelPriceHelper(c, info, 0, &types.TokenCountMeta{MaxTokens: maxSeconds})
	if err != nil {
		failAudioCreation(&task, "queued", "audio model price is not configured")
		audioTaskError(c, 400, "audio model price is not configured")
		return
	}
	if !price.FreeModel {
		info.ForcePreConsume = true
		info.DurablePreConsume = true
		if e := service.PreConsumeBilling(c, price.QuotaToPreConsume, info); e != nil {
			failAudioCreation(&task, "queued", "audio task reservation failed")
			audioTaskError(c, e.StatusCode, e.Error())
			return
		}
	}
	task.ReservedQuota, task.SubscriptionID = info.FinalPreConsumedQuota, info.SubscriptionId
	task.BillingStatus = "reserved"
	if err := task.Transition("queued", "running", "", ""); err != nil {
		if info.Billing != nil {
			info.Billing.Refund(c)
		}
		audioTaskError(c, http.StatusServiceUnavailable, "unable to start audio task")
		return
	}
	worker := c.Copy()
	worker.Request = c.Request.Clone(context.WithoutCancel(c.Request.Context()))
	worker.Request.Body = http.NoBody
	worker.Set(common.KeyBodyStorage, nil)
	done := make(chan struct{})
	audioWorkers.Add(1)
	gopool.Go(func() {
		defer audioWorkers.Done()
		defer close(done)
		ctx, cancel := context.WithTimeout(worker.Request.Context(), arkAudioTimeout)
		defer cancel()
		worker.Request = worker.Request.WithContext(ctx)
		results, ms, err := r.Generate(ctx, info, payload)
		if err != nil {
			status := "failed"
			task.BillingStatus = "pending"
			if errors.Is(err, ark.ErrSeed15OutcomeUnknown) {
				status, task.BillingStatus = "unknown", "manual_review"
			}
			if saveErr := task.Transition("running", status, "", err.Error()); saveErr != nil {
				common.SysError("persist audio task " + task.ID + ": " + saveErr.Error())
				return
			}
			if status == "unknown" {
				return
			}
		} else {
			info.BillingRequestInput = audioDurationInput(r.Operation, ms)
			if err := service.PriceArkAudioReceipt(worker, info, &task, ms); err != nil {
				common.SysError("prepare audio receipt " + task.ID + ": " + err.Error())
				return
			}
			b, _ := common.Marshal(results)
			task.BillingStatus = "pending"
			if err := task.Transition("running", "succeeded", string(b), ""); err != nil {
				common.SysError("unable to persist audio result for " + task.ID)
				return
			}
		}
		if err := model.SettleAudioCreation(task.ID); err != nil {
			common.SysError("pending audio settlement " + task.ID + ": " + err.Error())
		}
	})
	if r.OutputFormat != "" {
		waitForSpeech(c, id, r.OutputFormat, done)
		return
	}
	c.JSON(200, gin.H{"id": id, "status": "queued"})
}

func failAudioCreation(task *model.AudioCreation, from, message string) {
	if err := task.Transition(from, "failed", "", message); err != nil {
		common.SysError("unable to persist audio failure for " + task.ID)
	}
}

func GetAudioTask(c *gin.Context) {
	if t := loadAudioCreation(c, c.Param("id")); t != nil {
		writeAudioCreation(c, t)
	}
}

func loadAudioCreation(c *gin.Context, id string) *model.AudioCreation {
	t, err := model.GetAudioCreation(id, common.GetContextKeyInt(c, constant.ContextKeyUserId), common.GetContextKeyInt(c, constant.ContextKeyTokenId))
	if errors.Is(err, gorm.ErrRecordNotFound) {
		audioTaskError(c, 404, "audio task not found")
		return nil
	}
	if err != nil {
		audioTaskError(c, 500, "unable to load audio task")
		return nil
	}
	return t
}

func writeAudioCreation(c *gin.Context, t *model.AudioCreation) {
	if t.Status == "unknown" {
		c.JSON(http.StatusServiceUnavailable, gin.H{"id": t.ID, "error": gin.H{"code": "submission_unknown", "message": "audio task requires reconciliation"}})
		return
	}
	out := gin.H{"id": t.ID, "status": t.Status}
	if (t.Status == "queued" || t.Status == "running") && time.Since(t.CreatedAt) > 2*arkAudioTimeout {
		out["status"] = "expired"
		out["error"] = gin.H{"message": "audio worker deadline exceeded"}
	}
	if t.Status == "failed" {
		out["error"] = gin.H{"message": t.Failure}
	}
	if t.Status == "succeeded" {
		out["results"] = json.RawMessage(t.Results)
	}
	c.JSON(200, out)
}
