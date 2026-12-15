package router

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/controller"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestDoubaoAudioSeed15Lifecycle(t *testing.T) {
	setupRelayRouterTestDB(t)
	service.InitHttpClient()
	require.NoError(t, model.DB.AutoMigrate(&model.Channel{}, &model.AudioCreation{}, &model.Log{}, &model.UserSubscription{}, &model.QuotaData{}))
	oldCache, oldBatch, oldUnit := common.MemoryCacheEnabled, common.BatchUpdateEnabled, common.QuotaPerUnit
	common.MemoryCacheEnabled, common.BatchUpdateEnabled, common.QuotaPerUnit = false, false, 1000000
	t.Cleanup(func() {
		common.MemoryCacheEnabled, common.BatchUpdateEnabled, common.QuotaPerUnit = oldCache, oldBatch, oldUnit
	})
	settings := map[string]string{}
	require.NoError(t, config.GlobalConfig.SaveToDB(func(k, v string) error { settings[k] = v; return nil }))
	t.Cleanup(func() { require.NoError(t, config.GlobalConfig.LoadFromDB(settings)) })
	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{"billing_setting.billing_mode": `{"seed-audio-1.5":"tiered_expr","seed-audio-1.0":"tiered_expr"}`, "billing_setting.billing_expr": `{"seed-audio-1.5":"param(\"duration_ms\") * 1.0","seed-audio-1.0":"ao * 1.0"}`}))
	// Exercise the ordinary trusted-wallet threshold as well as task reservations.
	const initialQuota = 12000000
	var calls atomic.Int32
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		assert.Equal(t, "/api/v3/contents/generations", r.URL.Path)
		assert.Equal(t, "Bearer ark-key", r.Header.Get("Authorization"))
		assert.Empty(t, r.Header.Get("X-Api-Key"))
		data, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		assert.Equal(t, constant.SeedAudio15Model, gjson.GetBytes(data, "model").String())
		switch gjson.GetBytes(data, "content.0.text").String() {
		case "disconnect":
			panic(http.ErrAbortHandler) // The provider read the request but the gateway gets no response.
		case "timeout":
			w.WriteHeader(http.StatusGatewayTimeout)
			return
		case "client-deadline":
			select {
			case <-r.Context().Done():
			case <-time.After(4 * time.Second):
				t.Error("Ark request did not time out")
			}
			return
		case "incomplete-receipt":
			io.WriteString(w, `{"content":{`)
			return
		}
		if gjson.GetBytes(data, "content.0.text").String() == "reject" {
			w.WriteHeader(http.StatusBadRequest)
			io.WriteString(w, `{"error":{"code":"InvalidParameter","message":"bad reference https://cdn.example/private?secret=value"}}`)
			return
		}
		if gjson.GetBytes(data, "content.1.role").String() == "separate_audio" {
			var balance int
			assert.NoError(t, model.DB.Model(&model.User{}).Where("username = ?", "seed15").Select("quota").Scan(&balance).Error)
			assert.Equal(t, initialQuota-25080-2160000, balance)
			io.WriteString(w, `{"content":{"audios":[{"url":"https://cdn.example/dialog","description":"人声和音效","type":"composite"},{"url":"https://cdn.example/music","type":"bgm"}]},"usage":{"duration_ms":600080,"final_duration_ms":300000}}`)
			return
		}
		if gjson.GetBytes(data, "content.0.role").String() == "dubbing_video" {
			assert.Equal(t, "fr", gjson.GetBytes(data, "dubbing_config.target_language").String())
			assert.Equal(t, 1, len(gjson.GetBytes(data, "content").Array()))
			io.WriteString(w, `{"content":{"audios":[{"url":"https://cdn.example/dub"}],"video_url":"https://cdn.example/new-video","subtitles":[{"url":"https://cdn.example/translated","format":"srt"}],"subtitles_source":[{"url":"https://cdn.example/source","format":"jsonl"}]},"usage":{"duration_ms":18080}}`)
			return
		}
		assert.Equal(t, "reference_video", gjson.GetBytes(data, "content.1.role").String())
		assert.Equal(t, "reference_audio", gjson.GetBytes(data, "content.2.role").String())
		<-release
		io.WriteString(w, `{"content":{"audios":[{"url":"https://cdn.example/audio"}],"video_url":"https://cdn.example/output","subtitles":[{"url":"https://cdn.example/sub","format":"srt"}]},"usage":{"duration_ms":25080,"final_duration_ms":24990}}`)
	}))
	defer server.Close()
	var released bool
	defer func() {
		if !released {
			close(release)
		}
	}()
	user := model.User{Username: "seed15", Group: "default", Status: common.UserStatusEnabled, Quota: initialQuota}
	require.NoError(t, model.DB.Create(&user).Error)
	for _, key := range []string{"ceaudioone", "ceaudiotwo"} {
		require.NoError(t, model.DB.Create(&model.Token{UserId: user.Id, Key: key, ExpiredTime: -1, Status: common.TokenStatusEnabled, UnlimitedQuota: true}).Error)
	}
	base := server.URL + "/api/v3"
	ch := model.Channel{Type: constant.ChannelTypeDoubaoAudio, Group: "default", Models: "seed-audio-1.5", Key: "ark-key", Status: common.ChannelStatusEnabled, BaseURL: &base}
	require.NoError(t, model.DB.Create(&ch).Error)
	require.NoError(t, ch.AddAbilities(nil))
	higherPriority := int64(10)
	other := model.Channel{Type: constant.ChannelTypeOpenAI, Group: "default", Models: "seed-audio-1.5", Key: "unrelated", Status: common.ChannelStatusEnabled, Priority: &higherPriority}
	require.NoError(t, model.DB.Create(&other).Error)
	require.NoError(t, other.AddAbilities(nil))
	var speechCalls atomic.Int32
	speechServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		speechCalls.Add(1)
		assert.Equal(t, "/api/v3/tts/create", r.URL.Path)
		assert.Equal(t, "speech-key", r.Header.Get("X-Api-Key"))
		assert.Empty(t, r.Header.Get("Authorization"))
		data, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		assert.Equal(t, "seed-audio-1.0", gjson.GetBytes(data, "model").String())
		assert.Equal(t, "早上好", gjson.GetBytes(data, "text_prompt").String())
		io.WriteString(w, `{"code":0,"audio":"dGVzdA==","original_duration":3,"duration":3}`)
	}))
	defer speechServer.Close()
	speechChannel := model.Channel{Type: constant.ChannelTypeDoubaoAudio, Group: "default", Models: "seed-audio-1.0", Key: "speech-key", Status: common.ChannelStatusEnabled, BaseURL: &speechServer.URL}
	require.NoError(t, model.DB.Create(&speechChannel).Error)
	require.NoError(t, speechChannel.AddAbilities(nil))
	e := gin.New()
	e.Use(middleware.RequestId())
	SetRelayRouter(e)
	req := func(method, path, body, key string, idempotency ...string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+key)
		r.Header.Set("Content-Type", "application/json")
		if len(idempotency) > 0 {
			r.Header.Set("Idempotency-Key", idempotency[0])
		} else {
			r.Header.Set("Idempotency-Key", "op-1")
		}
		w := httptest.NewRecorder()
		e.ServeHTTP(w, r)
		return w
	}
	catalog := req("GET", "/v1/models/"+constant.SeedAudio15Model, "", "ceaudioone")
	require.Equal(t, "audio/tasks", gjson.Get(catalog.Body.String(), "request.endpoint").String())
	require.JSONEq(t, `["dc-media-audio-tasks","openai-audio-speech"]`, gjson.Get(catalog.Body.String(), "supported_endpoint_types").Raw)
	require.JSONEq(t, `["generation","video","dubbing","separation"]`, gjson.Get(catalog.Body.String(), "audioTaskOperations").Raw)
	const endpoint = "/v1/audio/tasks"
	const body = `{"model":"seed-audio-1.5","operation":"video","input":"说你好","references":[{"type":"video","url":"https://cdn.example/v.mov?sig=x"},{"type":"audio","url":"https://cdn.example/a.wav"}]}`
	res := req("POST", endpoint, body, "ceaudioone")
	require.Equal(t, 200, res.Code, res.Body.String())
	id := gjson.Get(res.Body.String(), "id").String()
	require.NotEmpty(t, id)
	require.Equal(t, "queued", gjson.Get(res.Body.String(), "status").String())
	replay := req("POST", endpoint, body, "ceaudioone")
	require.Equal(t, id, gjson.Get(replay.Body.String(), "id").String())
	require.Equal(t, 409, req("POST", endpoint, strings.Replace(body, "说你好", "换一句", 1), "ceaudioone").Code)
	require.Equal(t, 404, req("GET", endpoint+"/"+id, "", "ceaudiotwo").Code)
	close(release)
	released = true
	var out string
	require.Eventually(t, func() bool {
		out = req("GET", endpoint+"/"+id, "", "ceaudioone").Body.String()
		return gjson.Get(out, "status").String() == "succeeded"
	}, 4*time.Second, 20*time.Millisecond)
	require.JSONEq(t, `[{"type":"audio","url":"https://cdn.example/audio","format":"wav"},{"type":"video","url":"https://cdn.example/output","format":"mov"},{"type":"subtitle","url":"https://cdn.example/sub","format":"srt"}]`, gjson.Get(out, "results").Raw)
	controller.DrainAudioTasks(context.Background())
	require.EqualValues(t, 1, calls.Load())
	var balance int
	require.NoError(t, model.DB.Model(&user).Select("quota").Scan(&balance).Error)
	require.Equal(t, initialQuota-25080, balance)

	rejected := req("POST", endpoint, strings.Replace(body, "说你好", "reject", 1), "ceaudioone", "rejected-op")
	require.Equal(t, 200, rejected.Code, rejected.Body.String())
	rejectedID := gjson.Get(rejected.Body.String(), "id").String()
	require.Eventually(t, func() bool {
		out = req("GET", endpoint+"/"+rejectedID, "", "ceaudioone").Body.String()
		return gjson.Get(out, "status").String() == "failed"
	}, 4*time.Second, 20*time.Millisecond)
	require.Equal(t, "Ark audio HTTP 400 (InvalidParameter)", gjson.Get(out, "error.message").String())
	require.Eventually(t, func() bool {
		var afterRefund int
		return model.DB.Model(&user).Select("quota").Scan(&afterRefund).Error == nil && afterRefund == balance
	}, 4*time.Second, 20*time.Millisecond)
	require.EqualValues(t, 2, calls.Load())

	const sep = `{"model":"seed-audio-1.5","operation":"separation","input":"分离人声和音乐","references":[{"type":"audio","url":"https://cdn.example/mix.wav"}]}`
	const dub = `{"model":"seed-audio-1.5","operation":"dubbing","target_language":"fr","references":[{"type":"video","url":"https://cdn.example/in.mp4"}]}`
	for _, invalid := range []string{
		strings.Replace(dub, `"target_language"`, `"input":"","target_language"`, 1),
		strings.Replace(sep, `"input"`, `"target_language":"","input"`, 1),
	} {
		require.Equal(t, 400, req("POST", endpoint, invalid, "ceaudioone", "invalid").Code)
	}
	for _, tc := range []struct {
		name, body, results string
		charge              int
	}{
		{"separation", sep, `[{"type":"audio","url":"https://cdn.example/dialog","format":"wav","label":"人声和音效"},{"type":"audio","url":"https://cdn.example/music","format":"wav","label":"bgm"}]`, 600080},
		{"dubbing", dub, `[{"type":"audio","url":"https://cdn.example/dub","format":"wav"},{"type":"video","url":"https://cdn.example/new-video","format":"mp4"},{"type":"subtitle","url":"https://cdn.example/translated","format":"srt","label":"subtitles"},{"type":"subtitle","url":"https://cdn.example/source","format":"jsonl","label":"subtitles_source"}]`, 18080},
	} {
		t.Run(tc.name, func(t *testing.T) {
			res := req("POST", endpoint, tc.body, "ceaudioone", tc.name)
			require.Equal(t, 200, res.Code, res.Body.String())
			id := gjson.Get(res.Body.String(), "id").String()
			require.NotEmpty(t, id)
			require.Eventually(t, func() bool {
				out = req("GET", endpoint+"/"+id, "", "ceaudioone").Body.String()
				return gjson.Get(out, "status").String() == "succeeded"
			}, 4*time.Second, 20*time.Millisecond)
			require.JSONEq(t, tc.results, gjson.Get(out, "results").Raw)
			if tc.name == "dubbing" {
				require.Equal(t, 409, req("POST", endpoint, strings.Replace(dub, `"fr"`, `"de"`, 1), "ceaudioone", tc.name).Code)
			}
			controller.DrainAudioTasks(context.Background())
			var remaining int
			require.NoError(t, model.DB.Model(&user).Select("quota").Scan(&remaining).Error)
			require.Equal(t, balance-tc.charge, remaining)
			balance = remaining
		})
	}
	t.Run("existing speech channel", func(t *testing.T) {
		speech := req("POST", "/v1/audio/speech", `{"model":"seed-audio-1.0","input":"早上好","response_format":"mp3"}`, "ceaudioone")
		require.Equal(t, 200, speech.Code, speech.Body.String())
		require.Equal(t, "audio/mpeg", speech.Header().Get("Content-Type"))
		require.Equal(t, "test", speech.Body.String())
		require.Equal(t, 400, req("POST", endpoint, strings.Replace(sep, "seed-audio-1.5", "seed-audio-1.0", 1), "ceaudioone", "wrong-endpoint").Code)
		require.EqualValues(t, 1, speechCalls.Load())
	})
	require.EqualValues(t, 4, calls.Load())
	t.Run("fixed price settlement", func(t *testing.T) {
		oldPrices := ratio_setting.ModelPrice2JSONString()
		t.Cleanup(func() {
			require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(oldPrices))
			require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{"billing_setting.billing_mode": `{"seed-audio-1.5":"tiered_expr","seed-audio-1.0":"tiered_expr"}`}))
		})
		require.NoError(t, ratio_setting.UpdateModelPriceByJSONString(`{"seed-audio-1.5":0.125,"seed-audio-1.0":0.025}`))
		require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{"billing_setting.billing_mode": `{"seed-audio-1.5":"ratio","seed-audio-1.0":"ratio"}`}))
		var before, after int
		require.NoError(t, model.DB.Model(&user).Select("quota").Scan(&before).Error)
		res := req("POST", endpoint, body, "ceaudioone", "fixed-price")
		require.Equal(t, http.StatusOK, res.Code, res.Body.String())
		controller.DrainAudioTasks(context.Background())
		var job model.AudioCreation
		require.NoError(t, model.DB.First(&job, "id = ?", gjson.Get(res.Body.String(), "id").String()).Error)
		require.Equal(t, "settled", job.BillingStatus)
		require.Equal(t, 125000, job.ReservedQuota)
		require.Equal(t, 125000, job.ActualQuota)
		require.NoError(t, model.DB.Model(&user).Select("quota").Scan(&after).Error)
		require.Equal(t, before-125000, after)
		speech := req("POST", "/v1/audio/speech", `{"model":"seed-audio-1.0","input":"早上好","response_format":"mp3"}`, "ceaudioone")
		require.Equal(t, http.StatusOK, speech.Code, speech.Body.String())
		require.NoError(t, model.DB.Model(&user).Select("quota").Scan(&after).Error)
		require.Equal(t, before-125000-25000, after)
	})
	require.NoError(t, model.DB.Model(&user).Select("quota").Scan(&balance).Error)
	for _, outcome := range []string{"disconnect", "timeout", "client-deadline", "incomplete-receipt"} {
		t.Run(outcome, func(t *testing.T) {
			if outcome == "client-deadline" {
				client := service.GetHttpClient()
				previous := client.Timeout
				client.Timeout = time.Second
				t.Cleanup(func() { client.Timeout = previous })
			}
			input := strings.Replace(body, "说你好", outcome, 1)
			callsBefore := calls.Load()
			res := req("POST", endpoint, input, "ceaudioone", outcome)
			require.Equal(t, 200, res.Code)
			requestID := res.Header().Get(common.RequestIdKey)
			require.NotEmpty(t, requestID)
			controller.DrainAudioTasks(context.Background())
			id := gjson.Get(res.Body.String(), "id").String()
			result := req("GET", endpoint+"/"+id, "", "ceaudioone")
			require.Equal(t, 503, result.Code)
			require.Equal(t, "submission_unknown", gjson.Get(result.Body.String(), "error.code").String())
			res = req("POST", endpoint, input, "ceaudioone", outcome)
			require.Equal(t, id, gjson.Get(res.Body.String(), "id").String())
			service.RunTaskPollingOnce(context.Background(), nil)
			var job model.AudioCreation
			require.NoError(t, model.DB.First(&job, "id = ?", id).Error)
			require.Equal(t, "manual_review", job.BillingStatus)
			require.Equal(t, requestID, job.RequestID)
			require.NotEmpty(t, job.Failure)
			require.Equal(t, 360000, job.ReservedQuota)
			balance -= job.ReservedQuota
			var current int
			require.NoError(t, model.DB.Model(&user).Select("quota").Scan(&current).Error)
			require.Equal(t, balance, current)
			require.Equal(t, callsBefore+1, calls.Load())
		})
	}
	t.Run("delivered while collection is pending", func(t *testing.T) {
		// Reserve 100 units and charge 500 on receipt. A limited token prevents collection.
		require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{"billing_setting.billing_expr": `{"seed-audio-1.5":"param(\"duration_ms\") == 360000 ? 100 : 500"}`}))
		require.NoError(t, model.DB.Model(&model.Token{}).Where("key = ?", "ceaudioone").
			Updates(map[string]any{"unlimited_quota": false, "remain_quota": 101}).Error)
		callsBefore := calls.Load()
		res := req("POST", endpoint, body, "ceaudioone", "settlement-retry")
		require.Equal(t, 200, res.Code, res.Body.String())
		controller.DrainAudioTasks(context.Background())
		id := gjson.Get(res.Body.String(), "id").String()
		result := req("GET", endpoint+"/"+id, "", "ceaudioone")
		require.Equal(t, "succeeded", gjson.Get(result.Body.String(), "status").String(), result.Body.String())
		require.NotEmpty(t, gjson.Get(result.Body.String(), "results.0.url").String())
		var job model.AudioCreation
		require.NoError(t, model.DB.First(&job, "id = ?", id).Error)
		require.Equal(t, "pending", job.BillingStatus)
		require.Equal(t, 100, job.ReservedQuota)
		require.Equal(t, 500, job.ActualQuota)
		var current int
		require.NoError(t, model.DB.Model(&user).Select("quota").Scan(&current).Error)
		require.Equal(t, balance-100, current) // The failed token debit also rolled back the wallet debit.
		require.NoError(t, model.DB.Model(&model.Token{}).Where("key = ?", "ceaudioone").Update("remain_quota", 800).Error)
		require.NoError(t, model.DB.Model(&job).Update("billing_retry_at", 0).Error)
		service.RunTaskPollingOnce(context.Background(), nil)
		service.RunTaskPollingOnce(context.Background(), nil)
		require.NoError(t, model.DB.First(&job, "id = ?", job.ID).Error)
		require.Equal(t, "settled", job.BillingStatus)
		require.Equal(t, 500, job.ActualQuota)
		require.NoError(t, model.DB.Model(&user).Select("quota").Scan(&current).Error)
		require.Equal(t, balance-500, current)
		require.NoError(t, model.DB.Model(&model.Token{}).Where("key = ?", "ceaudioone").Select("remain_quota").Scan(&current).Error)
		require.Equal(t, 400, current)
		require.Equal(t, callsBefore+1, calls.Load())
	})
}

type speechTransport func(*http.Request) (*http.Response, error)

func (f speechTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestSeed15Speech(t *testing.T) {
	setupRelayRouterTestDB(t)
	service.InitHttpClient()
	require.NoError(t, model.DB.AutoMigrate(&model.Channel{}, &model.AudioCreation{}, &model.Log{}, &model.UserSubscription{}, &model.QuotaData{}))
	oldCache, oldBatch, oldUnit := common.MemoryCacheEnabled, common.BatchUpdateEnabled, common.QuotaPerUnit
	common.MemoryCacheEnabled, common.BatchUpdateEnabled, common.QuotaPerUnit = false, false, 1000000
	t.Cleanup(func() {
		common.MemoryCacheEnabled, common.BatchUpdateEnabled, common.QuotaPerUnit = oldCache, oldBatch, oldUnit
	})
	settings := map[string]string{}
	require.NoError(t, config.GlobalConfig.SaveToDB(func(k, v string) error { settings[k] = v; return nil }))
	t.Cleanup(func() { require.NoError(t, config.GlobalConfig.LoadFromDB(settings)) })

	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{"billing_setting.billing_mode": `{"public-audio":"tiered_expr"}`, "billing_setting.billing_expr": `{"public-audio":"ao * 1.0"}`}))
	var posts atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts.Add(1)
		assert.Equal(t, "/api/v3/contents/generations", r.URL.Path)
		assert.Equal(t, "Bearer ark-key", r.Header.Get("Authorization"))
		b, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		assert.Equal(t, constant.SeedAudio15Model, gjson.GetBytes(b, "model").String())
		switch gjson.GetBytes(b, "content.0.text").String() {
		case "你好":
			assert.Equal(t, "mp3", gjson.GetBytes(b, "output_format").String())
			assert.Equal(t, 1, len(gjson.GetBytes(b, "content").Array()))
		case "format mismatch":
			io.WriteString(w, `{"content":{"audios":[{"url":"https://8.8.8.8/file.mp3","format":"wav"}]},"usage":{"duration_ms":3000}}`)
			return
		case "轻声说\n欢迎回来":
			assert.Equal(t, "wav", gjson.GetBytes(b, "output_format").String())
			assert.JSONEq(t, `{"role":"reference_audio","type":"audio_url","audio_url":{"url":"https://example.org/ref.wav"}}`, gjson.GetBytes(b, "content.1").Raw)
			cancel() // Disconnect the caller after Ark has received the reference.
		default:
			t.Error("unexpected Ark request")
		}
		io.WriteString(w, `{"content":{"audios":[{"url":"https://8.8.8.8/signed"}]},"usage":{"duration_ms":3000}}`)
	}))
	defer server.Close()
	client := service.GetSSRFProtectedHTTPClient()
	old := client.Transport
	defer func() { client.Transport = old }()
	data := "ID3sample-audio"
	client.Transport = speechTransport(func(r *http.Request) (*http.Response, error) {
		assert.Empty(t, r.Header.Get("Authorization"))
		assert.Equal(t, "https://8.8.8.8/signed", r.URL.String())
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/octet-stream"}}, Body: io.NopCloser(strings.NewReader(data))}, nil
	})
	user := model.User{Username: "seed15speech", Group: "default", Status: common.UserStatusEnabled, Quota: 12000000}
	require.NoError(t, model.DB.Create(&user).Error)
	token := model.Token{UserId: user.Id, Key: "cespeechkey", ExpiredTime: -1, Status: common.TokenStatusEnabled, UnlimitedQuota: true}
	require.NoError(t, model.DB.Create(&token).Error)
	mapping := `{"public-audio":"internal-voice","internal-voice":"seed-audio-1.5"}`
	ch := model.Channel{Type: constant.ChannelTypeDoubaoAudio, Group: "default", Models: "public-audio", Key: "ark-key", Status: common.ChannelStatusEnabled, BaseURL: &server.URL, ModelMapping: &mapping}
	require.NoError(t, model.DB.Create(&ch).Error)
	require.NoError(t, ch.AddAbilities(nil))
	engine := gin.New()
	engine.Use(middleware.RequestId())
	SetRelayRouter(engine)
	deadline, stop := context.WithTimeout(context.Background(), 5*time.Second)
	defer stop()
	require.NoError(t, model.DB.AutoMigrate(&model.Model{}, &model.Vendor{}))
	other := model.Channel{Type: constant.ChannelTypeOpenAI, Group: "other", Models: "public-audio", Key: "other", Status: common.ChannelStatusEnabled}
	require.NoError(t, model.DB.Create(&other).Error)
	require.NoError(t, other.AddAbilities(nil))
	otherUser := model.User{Username: "otheralias", AffCode: "alias2", Group: "other", Status: common.UserStatusEnabled, Quota: 10000}
	require.NoError(t, model.DB.Create(&otherUser).Error)
	otherToken := model.Token{UserId: otherUser.Id, Key: "otheraliaskey", ExpiredTime: -1, Status: common.TokenStatusEnabled, UnlimitedQuota: true}
	require.NoError(t, model.DB.Create(&otherToken).Error)
	model.InvalidatePricingCache()
	t.Cleanup(model.InvalidatePricingCache)
	model.GetPricing()
	require.Contains(t, model.GetModelSupportEndpointTypes("public-audio"), constant.EndpointTypeAudioTasks)
	for _, path := range []string{"/v1/models", "/v1/models/public-audio"} {
		r := httptest.NewRequest("GET", path, nil)
		r.Header.Set("Authorization", "Bearer "+token.Key)
		catalog := httptest.NewRecorder()
		engine.ServeHTTP(catalog, r)
		require.Equal(t, 200, catalog.Code)
		item := gjson.Parse(catalog.Body.String())
		if path == "/v1/models" {
			item = item.Get("data.#(id==\"public-audio\")")
		}
		require.Equal(t, "public-audio", item.Get("id").String(), catalog.Body.String())
		require.Equal(t, "audio/tasks", item.Get("request.endpoint").String())
		require.JSONEq(t, `["dc-media-audio-tasks","openai-audio-speech"]`, item.Get("supported_endpoint_types").Raw)
		require.JSONEq(t, `["generation","video","dubbing","separation"]`, item.Get("audioTaskOperations").Raw)
		require.NotContains(t, item.Raw, "internal-voice")
		otherReq := httptest.NewRequest("GET", path, nil)
		otherReq.Header.Set("Authorization", "Bearer "+otherToken.Key)
		otherCatalog := httptest.NewRecorder()
		engine.ServeHTTP(otherCatalog, otherReq)
		require.Equal(t, 200, otherCatalog.Code)
		require.NotContains(t, otherCatalog.Body.String(), "dc-media-audio-tasks")
		require.NotContains(t, otherCatalog.Body.String(), "audioTaskOperations")
		if path == "/v1/models" {
			require.Contains(t, otherCatalog.Body.String(), "public-audio")
		} else {
			require.Equal(t, "model_not_found", gjson.Get(otherCatalog.Body.String(), "error.code").String())
		}
	}
	send := func(ctx context.Context, key, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/v1/audio/speech", strings.NewReader(body)).WithContext(ctx)
		r.Header.Set("Authorization", "Bearer "+token.Key)
		r.Header.Set("Content-Type", "application/json")
		r.Header.Set("Idempotency-Key", key)
		r.Header.Set("Origin", "https://client.example")
		out := httptest.NewRecorder()
		engine.ServeHTTP(out, r)
		return out
	}
	for _, field := range []string{`"operation":"separation"`, `"stream":true`, `"metadata":{"audio_url":"https://127.0.0.1/x"}`, `"voice":"preset"`} {
		require.Equal(t, 400, send(deadline, "invalid", `{"model":"public-audio","input":"你好",`+field+`}`).Code)
	}
	require.Zero(t, posts.Load())
	out := send(deadline, "plain", `{"model":"public-audio","input":"你好"}`)
	require.Equal(t, 200, out.Code, out.Body.String())
	require.Equal(t, "audio/mpeg", out.Header().Get("Content-Type"))
	require.Equal(t, data, out.Body.String())
	const clone = `{"model":"public-audio","instructions":"轻声说","input":"欢迎回来","metadata":{"audio_url":"https://example.org/ref.wav"},"response_format":"wav"}`
	interrupted := send(ctx, "clone", clone)
	controller.DrainAudioTasks(deadline)
	require.Equal(t, 504, interrupted.Code, interrupted.Body.String())
	id := interrupted.Header().Get("X-Task-ID")
	require.NotEmpty(t, id)
	failed := send(deadline, "clone", clone) // MP3 bytes cannot be delivered as WAV.
	require.Equal(t, 502, failed.Code)
	for _, res := range []*httptest.ResponseRecorder{interrupted, failed} {
		require.Equal(t, id, res.Result().Header.Get("X-Task-ID"))
		require.Contains(t, strings.ToLower(res.Result().Header.Get("Access-Control-Expose-Headers")), "x-task-id")
	}
	data = "RIFF1234WAVEdata"
	replay := send(deadline, "clone", clone)
	require.Equal(t, 200, replay.Code, replay.Body.String())
	require.Equal(t, id, replay.Header().Get("X-Task-ID"))
	require.Equal(t, "audio/wav", replay.Header().Get("Content-Type"))
	require.Equal(t, data, replay.Body.String())
	require.Equal(t, 409, send(deadline, "clone", strings.Replace(clone, `"wav"`, `"mp3"`, 1)).Code)
	require.EqualValues(t, 2, posts.Load())
	task, err := model.GetAudioCreation(id, user.Id, token.Id)
	require.NoError(t, err)
	require.Equal(t, 360, task.ReservedQuota)
	require.Equal(t, 3, task.ActualQuota)
	require.Equal(t, "wav", gjson.Get(task.Results, "0.format").String())

	mismatch := send(deadline, "mismatch", `{"model":"public-audio","input":"format mismatch","response_format":"mp3"}`)
	require.Equal(t, 502, mismatch.Code)
	taskID := mismatch.Result().Header.Get("X-Task-ID")
	require.NotEmpty(t, taskID)
	query := httptest.NewRequest("GET", "/v1/audio/tasks/"+taskID, nil)
	query.Header.Set("Authorization", "Bearer "+token.Key)
	result := httptest.NewRecorder()
	engine.ServeHTTP(result, query)
	require.Equal(t, 200, result.Code, result.Body.String())
	require.Equal(t, "wav", gjson.Get(result.Body.String(), "results.0.format").String())
}
