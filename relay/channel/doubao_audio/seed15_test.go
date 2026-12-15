package doubao_audio

import (
	"fmt"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/constant"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestSeed15ReferenceContract(t *testing.T) {
	audio := Reference{"audio", "https://cdn.example/a.wav"}
	video := Reference{"video", "https://cdn.example/v.mp4"}
	image := Reference{"image", "https://cdn.example/i.jpg"}
	six := []Reference{audio, audio, audio, audio, audio, audio}
	for _, tc := range []struct {
		op    string
		refs  []Reference
		valid bool
	}{
		{"generation", nil, true}, {"generation", []Reference{image}, true}, {"generation", six, true}, {"video", append([]Reference{video}, six...), true},
		{"generation", append([]Reference{audio}, six...), false}, {"generation", []Reference{audio, image}, false}, {"generation", []Reference{video}, false}, {"video", nil, false}, {"video", []Reference{video, video}, false}, {"video", []Reference{video, image}, false}, {"video", []Reference{video, {"audio", "http://cdn.example/a.wav"}}, false}, {"separation", []Reference{audio, audio}, false}, {"dubbing", []Reference{video}, false},
	} {
		r := Seed15Request{Model: constant.SeedAudio15Model, Input: "旁白 @音频1", Operation: tc.op, References: tc.refs}
		b, err := r.Payload(r.Model)
		if !tc.valid {
			require.Error(t, err)
			continue
		}
		require.NoError(t, err)
		parts := gjson.GetBytes(b, "content").Array()
		require.Len(t, parts, 1+len(tc.refs))
		require.Equal(t, r.Input, parts[0].Get("text").String())
		for i, ref := range tc.refs {
			part := parts[i+1]
			require.Equal(t, "reference_"+ref.Type, part.Get("role").String())
			require.Equal(t, ref.URL, part.Get(ref.Type+"_url.url").String())
		}
	}
}

func TestSeed15DubbingAndSeparationPayload(t *testing.T) {
	const model = "doubao-seed-audio-1-5-261128"
	audio := []Reference{{"audio", "https://cdn.example/mix.wav"}}
	video := []Reference{{"video", "https://cdn.example/source.mp4"}}
	sep := Seed15Request{Model: model, Operation: "separation", Input: "分离出人声", References: audio}
	dub := Seed15Request{Model: model, Operation: "dubbing", TargetLanguage: "pt-BR", References: video}
	payload, err := sep.Payload(model)
	require.NoError(t, err)
	require.JSONEq(t, `{"model":"doubao-seed-audio-1-5-261128","content":[{"type":"text","text":"分离出人声"},{"type":"audio_url","role":"separate_audio","audio_url":{"url":"https://cdn.example/mix.wav"}}],"output_format":"wav"}`, string(payload))
	payload, err = dub.Payload(model)
	require.NoError(t, err)
	require.JSONEq(t, `{"model":"doubao-seed-audio-1-5-261128","content":[{"type":"video_url","role":"dubbing_video","video_url":{"url":"https://cdn.example/source.mp4"}}],"output_format":"wav","dubbing_config":{"target_language":"pt-BR"},"include":["subtitles.srt","subtitles.jsonl","video_url","subtitles_source.srt","subtitles_source.jsonl"]}`, string(payload))
	for _, r := range []Seed15Request{
		{Operation: "separation", Input: "分轨", References: video},
		{Operation: "separation", References: audio},
		{Operation: "separation", Input: "分轨", References: audio, TargetLanguage: "fr"},
		{Operation: "dubbing", References: video},
		{Operation: "dubbing", TargetLanguage: "en-US", References: video},
		{Operation: "dubbing", TargetLanguage: "fil", References: audio},
		{Operation: "dubbing", TargetLanguage: "fil", References: append(video, audio...)},
	} {
		r.Model = model
		_, err := r.Payload(model)
		require.Error(t, err)
	}
}

func TestSeed15TrackAndUsageBounds(t *testing.T) {
	for _, tc := range []struct {
		op         string
		tracks, ms int
		ok         bool
	}{
		{"separation", 6, 2160000, true}, {"separation", 6, 2160001, false}, {"separation", 7, 5000, false}, {"separation", 0, 5000, false},
		{"dubbing", 1, 360000, true}, {"dubbing", 1, 360001, false}, {"dubbing", 2, 5000, false}, {"generation", 2, 5000, false}, {"video", 1, 0, false},
	} {
		tracks := make([]string, tc.tracks)
		for i := range tracks {
			tracks[i] = fmt.Sprintf(`{"url":"https://cdn.example/track%d.wav"}`, i)
		}
		body := fmt.Sprintf(`{"content":{"audios":[%s]},"usage":{"duration_ms":%d}}`, strings.Join(tracks, ","), tc.ms)
		results, ms, err := (Seed15Request{Operation: tc.op}).decodeResult(strings.NewReader(body))
		if !tc.ok {
			require.Error(t, err)
			continue
		}
		require.NoError(t, err)
		require.Equal(t, tc.ms, ms)
		require.Len(t, results, tc.tracks)
		for i, track := range results {
			require.Equal(t, fmt.Sprintf("https://cdn.example/track%d.wav", i), track.URL)
		}
	}
}

func TestSeed15AudioResultFormat(t *testing.T) {
	for _, tc := range []struct{ url, explicit, requested, want string }{
		{"file.mp3", " WAV ", "mp3", "wav"},
		{"track.WAV?signature=a.mp3", "", "mp3", "wav"},
		{"signed", "", "mp3", "mp3"},
		{"signed.bin", "", "", "wav"},
		{"track.ogg", "", "ogg_opus", "ogg_opus"},
	} {
		body := fmt.Sprintf(`{"content":{"audios":[{"url":"https://cdn.example/%s","format":"%s"}]},"usage":{"duration_ms":1000}}`, tc.url, tc.explicit)
		results, _, err := (Seed15Request{Operation: "generation", OutputFormat: tc.requested}).decodeResult(strings.NewReader(body))
		require.NoError(t, err)
		require.Len(t, results, 1)
		require.Equal(t, tc.want, results[0].Format, tc.url)
	}
}
