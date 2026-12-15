package controller

import (
	"bufio"
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	ark "github.com/QuantumNous/new-api/relay/channel/doubao_audio"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	kit "github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/gin-gonic/gin"
)

// Dispatch before Relay so the task is the only owner of precharge and settlement.
func AudioSpeech(c *gin.Context) {
	channel := common.GetContextKeyInt(c, constant.ContextKeyChannelType)
	if channel == constant.ChannelTypeDoubaoAudio {
		info := relaycommon.GenRelayInfoOpenAIAudio(c, nil)
		info.InitChannelMeta(c)
		if err := helper.ModelMappedHelper(c, info, nil); err != nil {
			audioTaskError(c, 400, "invalid model mapping")
			return
		}
		if constant.IsSeedAudio15Model(info.UpstreamModelName) || constant.IsSeedAudio15Model(info.OriginModelName) {
			task, err := speechGeneration(c)
			if err != nil {
				audioTaskError(c, 400, err.Error())
				return
			}
			submitAudioCreation(c, info, *task)
			return
		}
	}
	Relay(c, types.RelayFormatOpenAIAudio)
}

var speechTypes = map[string]string{"mp3": "audio/mpeg", "wav": "audio/wav", "ogg_opus": "audio/ogg", "pcm": "audio/pcm"}

func speechGeneration(c *gin.Context) (*ark.Seed15Request, error) {
	var req struct {
		kit.AudioRequest
		Stream         bool            `json:"stream"`
		Operation      string          `json:"operation"`
		References     []ark.Reference `json:"references"`
		TargetLanguage *string         `json:"target_language"`
	}
	if err := common.UnmarshalBodyReusable(c, &req); err != nil {
		return nil, errors.New("invalid speech request")
	}
	if req.Operation != "" && req.Operation != "generation" || req.TargetLanguage != nil {
		return nil, errors.New("use /v1/audio/tasks for other audio operations")
	}
	if req.Stream || req.StreamFormat != "" && req.StreamFormat != "audio" {
		return nil, errors.New("Seed Audio 1.5 speech does not support streaming")
	}
	if strings.TrimSpace(req.Voice) != "" {
		return nil, errors.New("use metadata.audio_url instead of a voice ID for Seed Audio 1.5 speech")
	}
	if req.Speed != nil && *req.Speed != 1 {
		return nil, errors.New("Seed Audio 1.5 speech does not support speed overrides")
	}
	format := strings.ToLower(strings.TrimSpace(req.ResponseFormat))
	if format == "" {
		format = "mp3"
	}
	if format == "opus" {
		format = "ogg_opus"
	}
	if speechTypes[format] == "" {
		return nil, errors.New("response_format must be mp3, wav, opus or pcm")
	}
	var meta relaycommon.DCMediaAudioMetadata
	if len(req.Metadata) > 0 && common.Unmarshal(req.Metadata, &meta) != nil {
		return nil, errors.New("invalid speech metadata")
	}
	if meta.MusicLengthMS != nil || meta.ForceInstrumental != nil || meta.RespectSectionsDurations != nil || meta.OutputFormat != "" {
		return nil, errors.New("music metadata is unsupported for Seed Audio 1.5 speech")
	}
	if strings.TrimSpace(req.Input) == "" {
		return nil, errors.New("input is required")
	}
	prompt := req.Input
	if instruction := strings.TrimSpace(req.Instructions); instruction != "" {
		prompt = instruction + "\n" + prompt
	}
	if ref := strings.TrimSpace(meta.AudioURL); ref != "" {
		if len(req.References) > 0 {
			return nil, errors.New("choose metadata.audio_url or references")
		}
		req.References = []ark.Reference{{Type: "audio", URL: ref}}
	}
	if meta.ShouldUsePromptForEmotion == nil || *meta.ShouldUsePromptForEmotion {
		if emotion := strings.TrimSpace(meta.EmotionPrompt); emotion != "" {
			prompt = emotion + "\n" + prompt
		}
	}
	task := &ark.Seed15Request{Model: req.Model, Operation: "generation", Input: prompt, References: req.References, OutputFormat: format}
	return task, nil
}

// Cancellation only ends the synchronous wait. The durable job remains queryable.
func waitForSpeech(c *gin.Context, id, format string, done <-chan struct{}) {
	c.Header("X-Task-ID", id)
	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Minute)
	defer cancel()
	// Only replays need polling. The submitting process can wait on its worker.
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
		}
	}
	for ctx.Err() == nil {
		task := loadAudioCreation(c, id)
		if task == nil {
			return
		}
		switch task.Status {
		case "failed":
			audioTaskError(c, 502, task.Failure)
			return
		case "unknown":
			writeAudioCreation(c, task)
			return
		case "succeeded":
			var files []ark.Artifact
			if common.Unmarshal([]byte(task.Results), &files) == nil && len(files) > 0 && files[0].Type == "audio" && files[0].Format == format {
				if body := fetchSpeech(ctx, files[0].URL, format); body != nil {
					defer body.Close()
					c.DataFromReader(http.StatusOK, body.Size(), speechTypes[format], body, nil)
					return
				}
			}
			if ctx.Err() != nil {
				break
			}
			audioTaskError(c, 502, "unable to download audio; query /v1/audio/tasks/"+id)
			return
		}
		select {
		case <-time.After(time.Second):
		case <-ctx.Done():
		}
	}
	audioTaskError(c, 504, "query /v1/audio/tasks/"+id+" for the result")
}

func fetchSpeech(ctx context.Context, raw, format string) common.BodyStorage {
	if !strings.HasPrefix(raw, "https://") || service.ValidateSSRFProtectedFetchURL(raw) != nil {
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return nil
	}
	resp, err := service.GetSSRFProtectedHTTPClient().Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	mime := strings.ToLower(strings.TrimSpace(strings.Split(resp.Header.Get("Content-Type"), ";")[0]))
	if mime != "" && mime != "application/octet-stream" && mime != speechTypes[format] &&
		!(format == "mp3" && mime == "audio/mp3") && !(format == "wav" && mime == "audio/x-wav") && !(format == "ogg_opus" && mime == "audio/opus") {
		return nil
	}
	const limit = 80 << 20
	if resp.ContentLength > limit {
		return nil
	}
	reader := bufio.NewReader(resp.Body)
	// Some signed URLs serve application/octet-stream even on a format mismatch.
	header, err := reader.Peek(12)
	if err != nil {
		return nil
	}
	switch format {
	case "mp3":
		if string(header[:3]) != "ID3" && !(header[0] == 0xff && header[1]&0xe0 == 0xe0) {
			return nil
		}
	case "wav":
		if string(header[:4]) != "RIFF" || string(header[8:12]) != "WAVE" {
			return nil
		}
	case "ogg_opus":
		if string(header[:4]) != "OggS" {
			return nil
		}
	}
	body, err := common.CreateBodyStorageFromReader(reader, resp.ContentLength, limit)
	if err != nil {
		return nil
	}
	if body.Size() == 0 {
		body.Close()
		return nil
	}
	return body
}
