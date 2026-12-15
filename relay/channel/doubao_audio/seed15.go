package doubao_audio

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path"
	"strings"

	"github.com/QuantumNous/new-api/common"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/service"
)

// ErrSeed15OutcomeUnknown means Ark may have processed and billed the request.
var ErrSeed15OutcomeUnknown = errors.New("Ark audio outcome unknown")

const seed15Path = "/api/v3/contents/generations"

type Reference struct {
	Type string `json:"type"`
	URL  string `json:"url"`
}

type Seed15Request struct {
	// Set only by the speech route. Omitted for existing asynchronous request hashes.
	OutputFormat   string      `json:"output_format,omitempty"`
	Model          string      `json:"model"`
	Operation      string      `json:"operation"`
	Input          string      `json:"input"`
	References     []Reference `json:"references,omitempty"`
	TargetLanguage string      `json:"target_language,omitempty"`
}

type Artifact struct {
	Type   string `json:"type"`
	URL    string `json:"url"`
	Format string `json:"format"`
	Label  string `json:"label,omitempty"`
}

func publicURL(raw string) bool {
	u, err := url.ParseRequestURI(raw)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Hostname() == "" || u.Fragment != "" {
		return false
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsGlobalUnicast() && !ip.IsPrivate()
	}
	return strings.Contains(host, ".") && !strings.HasSuffix(host, ".localhost") && !strings.HasSuffix(host, ".local")
}

func (r Seed15Request) MaxBillableSeconds() int {
	if r.Operation == "separation" {
		return 6 * 360
	}
	return 360
}

func (r Seed15Request) format() string {
	if r.OutputFormat == "" {
		return "wav"
	}
	return r.OutputFormat
}

func (r Seed15Request) Payload(model string) ([]byte, error) {
	if strings.TrimSpace(r.Model) == "" {
		return nil, errors.New("model is required")
	}
	if len(r.References) > 7 {
		return nil, errors.New("too many media references")
	}

	var content []any
	if r.Operation != "dubbing" {
		if strings.TrimSpace(r.Input) == "" || r.TargetLanguage != "" {
			return nil, errors.New("this operation requires input and does not accept target_language")
		}
		content = append(content, map[string]string{"type": "text", "text": r.Input})
	}
	payload := map[string]any{"model": model, "output_format": r.format()}
	counts := map[string]int{}
	for _, ref := range r.References {
		switch ref.Type {
		case "audio", "video", "image":
		default:
			return nil, errors.New("unsupported reference type")
		}
		if !publicURL(ref.URL) {
			return nil, errors.New("reference requires a public HTTPS URL")
		}
		role := "reference_" + ref.Type
		switch r.Operation {
		case "separation":
			role = "separate_audio"
		case "dubbing":
			role = "dubbing_video"
		}
		counts[ref.Type]++
		field := ref.Type + "_url"
		content = append(content, map[string]any{"type": field, "role": role, field: map[string]string{"url": ref.URL}})
	}
	subtitles := []string{"subtitles.srt", "subtitles.jsonl"}
	switch r.Operation {
	case "generation":
		if counts["audio"] > 6 || counts["video"] > 0 || counts["image"] > 0 && len(r.References) != 1 {
			return nil, errors.New("generation accepts up to six reference audios or a single reference image")
		}
		payload["include"] = subtitles
	case "video":
		if counts["video"] != 1 || counts["image"] != 0 {
			return nil, errors.New("video requires one video with up to six reference audios")
		}
		payload["include"] = append(subtitles, "video_url")
	case "separation":
		if len(r.References) != 1 || counts["audio"] != 1 {
			return nil, errors.New("separation requires exactly one audio")
		}
	case "dubbing":
		if r.Input != "" || len(r.References) != 1 || counts["video"] != 1 {
			return nil, errors.New("dubbing requires exactly one video and does not accept input")
		}
		switch r.TargetLanguage {
		case "zh", "en", "ja", "ko", "de", "fr", "pt-BR", "th", "id", "vi", "ms", "fil", "it", "ru", "nl", "pl", "tr", "sv", "es-ES", "es-MX", "ar", "pt-PT", "fi", "da", "no", "cs", "hu", "el", "ro", "hi":
		default:
			return nil, errors.New("unsupported dubbing target_language")
		}
		payload["dubbing_config"] = map[string]string{"target_language": r.TargetLanguage}
		payload["include"] = append(subtitles, "video_url", "subtitles_source.srt", "subtitles_source.jsonl")
	default:
		return nil, errors.New("unsupported audio task operation")
	}
	payload["content"] = content
	return common.Marshal(payload)
}

func (r Seed15Request) Generate(ctx context.Context, info *relaycommon.RelayInfo, payload []byte) ([]Artifact, int, error) {
	base := strings.TrimRight(info.ChannelBaseUrl, "/")
	if base == "" || base == "https://openspeech.bytedance.com" {
		base = "https://ark.cn-beijing.volces.com"
	}
	base = strings.TrimSuffix(strings.TrimSuffix(base, seed15Path), "/api/v3")
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+seed15Path, bytes.NewReader(payload))
	if err != nil {
		return nil, 0, errors.New("invalid Ark channel address")
	}
	req.Header.Set("Authorization", "Bearer "+info.ApiKey)
	req.Header.Set("Content-Type", "application/json")
	client, err := service.GetHttpClientWithProxySettings(info.ChannelSetting.Proxy, info.ChannelSetting)
	if err != nil {
		return nil, 0, errors.New("invalid Ark channel transport")
	}
	transport := *client
	transport.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := transport.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("%w: request could not be completed", ErrSeed15OutcomeUnknown)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		var failure struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = common.DecodeJson(io.LimitReader(resp.Body, 1<<16), &failure)
		// Only expose provider codes, not messages that may echo signed reference URLs.
		message := fmt.Sprintf("Ark audio HTTP %d", resp.StatusCode)
		if len(failure.Error.Code) > 0 && len(failure.Error.Code) <= 100 && strings.Trim(failure.Error.Code, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_.-") == "" {
			message += " (" + failure.Error.Code + ")"
		}
		switch resp.StatusCode {
		case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusUnprocessableEntity, http.StatusTooManyRequests:
			return nil, 0, errors.New(message)
		default:
			return nil, 0, fmt.Errorf("%w: %s", ErrSeed15OutcomeUnknown, message)
		}
	}
	artifacts, ms, err := r.decodeResult(resp.Body)
	if err != nil {
		return nil, 0, fmt.Errorf("%w: %v", ErrSeed15OutcomeUnknown, err)
	}
	return artifacts, ms, nil
}

func (r Seed15Request) decodeResult(body io.Reader) ([]Artifact, int, error) {
	type subtitle struct{ URL, Format string }
	var out struct {
		Content struct {
			Audios []struct {
				URL         string `json:"url"`
				Format      string `json:"format"`
				Description string `json:"description"`
				Type        string `json:"type"`
			} `json:"audios"`
			VideoURL        string     `json:"video_url"`
			Subtitles       []subtitle `json:"subtitles"`
			SourceSubtitles []subtitle `json:"subtitles_source"`
		} `json:"content"`
		Usage struct {
			DurationMS int64 `json:"duration_ms"`
		} `json:"usage"`
	}
	if err := common.DecodeJson(io.LimitReader(body, 2<<20), &out); err != nil || len(out.Content.Audios) == 0 || len(out.Content.Audios) > 6 || (r.Operation != "separation" && len(out.Content.Audios) != 1) {
		return nil, 0, errors.New("invalid Ark audio result")
	}
	if out.Usage.DurationMS <= 0 || out.Usage.DurationMS > int64(r.MaxBillableSeconds()*1000) {
		return nil, 0, errors.New("invalid Ark audio usage.duration_ms")
	}
	var results []Artifact
	for _, track := range out.Content.Audios {
		if !publicURL(track.URL) {
			return nil, 0, errors.New("invalid Ark audio URL")
		}
		label := track.Description
		if label == "" {
			label = track.Type
		}
		format := strings.ToLower(strings.TrimSpace(track.Format))
		if format == "" {
			u, _ := url.ParseRequestURI(track.URL) // validated by publicURL above
			switch ext := strings.ToLower(path.Ext(u.Path)); ext {
			case ".wav", ".mp3", ".pcm", ".ogg", ".opus", ".ogg_opus":
				format = ext[1:]
			default:
				format = r.format()
			}
		}
		if format == "opus" || (format == "ogg" && r.format() == "ogg_opus") {
			format = "ogg_opus"
		}
		results = append(results, Artifact{Type: "audio", URL: track.URL, Format: format, Label: label})
	}
	if raw := out.Content.VideoURL; raw != "" {
		if !publicURL(raw) {
			return nil, 0, errors.New("invalid Ark video URL")
		}
		// Ark preserves the reference video's container even when the result URL is opaque.
		candidates := []string{raw}
		for _, ref := range r.References {
			if ref.Type == "video" {
				candidates = append(candidates, ref.URL)
			}
		}
		format := ""
		for _, candidate := range candidates {
			u, _ := url.Parse(candidate)
			ext := strings.ToLower(path.Ext(u.Path))
			if ext == ".mov" || ext == ".mp4" {
				format = ext[1:]
				break
			}
		}
		if format == "" {
			return nil, 0, errors.New("unknown Ark video format")
		}
		results = append(results, Artifact{Type: "video", URL: raw, Format: format})
	}
	targetLabel := ""
	if r.Operation == "dubbing" {
		targetLabel = "subtitles"
	}
	for _, group := range []struct {
		label     string
		subtitles []subtitle
	}{
		{targetLabel, out.Content.Subtitles}, {"subtitles_source", out.Content.SourceSubtitles},
	} {
		for _, sub := range group.subtitles {
			if !publicURL(sub.URL) || (sub.Format != "srt" && sub.Format != "jsonl") {
				return nil, 0, errors.New("invalid Ark subtitle result")
			}
			results = append(results, Artifact{Type: "subtitle", URL: sub.URL, Format: sub.Format, Label: group.label})
		}
	}
	return results, int(out.Usage.DurationMS), nil
}
