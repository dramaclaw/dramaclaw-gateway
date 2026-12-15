# DoubaoAudio 渠道的 Seed Audio 1.5

在渠道管理中选择 **DoubaoAudio（62）**，模型填写 `doubao-seed-audio-1-5-261128`，密钥填写已开通该模型的方舟 API Key，Base URL 可填 `https://ark.cn-beijing.volces.com`。渠道向方舟发送 `POST /api/v3/contents/generations`，采用 Bearer 鉴权。如果已有 Seed Audio 1.0 渠道使用 OpenSpeech 密钥，给 1.5 单建一个同类型的渠道配置，以便两个模型使用各自的密钥。定价配置使用客户调用的模型名。

## 支持的输入

| DC-Media 操作 | 输入 |
| --- | --- |
| `generation` | 提示词，另可选 1 张参考图或最多 6 段参考音频 |
| `video` | 配音台词、1 段参考视频，另可选最多 6 段参考音频 |
| `separation` | `input` 写分轨要求，另传 1 段待分轨音频（WAV 或 MP3，2–360 秒，最多 90 MB） |
| `dubbing` | 1 段待翻配视频和 `target_language`，例如 `fr` 或 `pt-BR`。省略 `input`，由模型翻译原对白并配音 |

参考素材通过公网 HTTPS URL 传递。生成任务的参考音频支持 WAV、MP3，每段 2–30 秒、最多 15 MB。参考视频时长 4–360 秒。图片须单独作为参考素材。提示词可以按各自类型的顺序引用素材，如 `@音频1`。翻配使用方舟文档列出的目标语言代码。

## 同步获取语音

普通配音或参考音频生成可用 `POST /v1/audio/speech` 直接获取音频。下例中的 `BASE_URL` 是网关地址，`GATEWAY_KEY` 是网关令牌。请替换参考音频地址，普通配音可省略 `metadata`。

```bash
curl -fsS "${BASE_URL%/}/v1/audio/speech" \
  -H "Authorization: Bearer ${GATEWAY_KEY}" \
  -H "Idempotency-Key: ${OPERATION_ID:?请为本次操作设置唯一的 OPERATION_ID}" \
  -H 'Content-Type: application/json' \
  --data-binary '{
    "model": "doubao-seed-audio-1-5-261128",
    "input": "用 @音频1 的音色说，欢迎回来。",
    "metadata": {"audio_url": "https://example.com/reference.wav"}
  }' -D speech.headers -o speech.mp3
```

- `response_format` 默认为 `mp3`，也支持 `wav`、`opus`、`pcm`。可用 `instructions` 描述语气。多段参考请改用 `references`，与 `metadata.audio_url` 二选一。
- 仅支持 `generation`。不支持流式输出、指定 `voice` ID 或调整 `speed`。视频参考配音、翻配和分轨请使用下方异步接口。
- 任务受理后同步等待最多 5 分钟。若等待超时或音频下载失败，可用响应头 `X-Task-ID` 查询 `GET /v1/audio/tasks/{id}`。连接断开时可用相同幂等键和请求体重试。已受理任务继续执行，沿用原任务的计费规则。

## 创建与查询

将 `BASE_URL` 设置为网关地址，将 `GATEWAY_KEY` 设置为客户的网关令牌。每次新的业务操作生成一个幂等键，同一次操作重试沿用原键和请求体。

```bash
TASK_ID=$(curl -fsS "${BASE_URL%/}/v1/audio/tasks" \
  -H "Authorization: Bearer ${GATEWAY_KEY}" \
  -H "Idempotency-Key: ${OPERATION_ID:?请为本次操作设置唯一的 OPERATION_ID}" \
  -H 'Content-Type: application/json' \
  --data-binary '{
    "model": "doubao-seed-audio-1-5-261128",
    "operation": "video",
    "input": "用 @音频1 的音色给 @视频1 配旁白，说：欢迎回来。",
    "references": [
      {"type":"video","url":"https://arkdocs.tos-cn-beijing.volces.com/videos/audio-generation/seed-audio-1-5-tav2a-reference-video.mp4"},
      {"type":"audio","url":"https://arkdocs.tos-cn-beijing.volces.com/files/audio-generation/seed-audio-1-5-tav2a-reference-audio.wav"}
    ]
  }' | jq -er '.id')

curl -fsS "${BASE_URL%/}/v1/audio/tasks/${TASK_ID}" \
  -H "Authorization: Bearer ${GATEWAY_KEY}"
```

分轨和翻配使用同一创建与查询接口。以下请求体可直接替换示例中的 JSON。

**音频分轨**

```json
{
  "model": "doubao-seed-audio-1-5-261128",
  "operation": "separation",
  "input": "请把人声、背景音乐和音效分别输出。",
  "references": [{"type":"audio","url":"https://arkdocs.tos-cn-beijing.volces.com/audio/audio-generation/seed-audio-1-5-separate-zh-ac47febb38b0-input.wav"}]
}
```

**自动翻配为法语**

```json
{
  "model": "doubao-seed-audio-1-5-261128",
  "operation": "dubbing",
  "target_language": "fr",
  "references": [{"type":"video","url":"https://arkdocs.tos-cn-beijing.volces.com/videos/audio-generation/seed-audio-1-5-dubbing-input-en.mp4"}]
}
```

分轨结果按上游顺序保留 1–6 条音轨，`label` 使用上游音轨说明，缺少说明时取音轨类型。翻配结果中的译文字幕标记为 `subtitles`，原文字幕标记为 `subtitles_source`；各自的文件格式见 `format`。

创建返回任务 ID；用创建时的令牌轮询。状态变为 `succeeded` 后，从 `results` 按 `type` 读取 WAV 音频、上游返回的视频和字幕。产物链接有效期为 24 小时。失败时读取 `error.message`。当前入口提供创建与查询。

## 结算与部署

按时长定价的表达式可以使用 `param("duration")`（秒，可含小数）或 `param("duration_ms")`。分轨按最多 6 条 360 秒音轨预估，总上限为 2,160 秒；其余操作按 360 秒预估。成功后按上游的 `usage.duration_ms` 结算一次，分轨直接使用该字段给出的合计时长。举例，若原始时长为 25,080 毫秒、后处理时长为 24,990 毫秒，则计费时长为 25.080 秒。

请求已发出后遇到断连、504 或无法解析的成功响应时，网关保留预扣，查询原任务会收到 HTTP 503 和 `submission_unknown`，可凭原请求 ID 核对。方舟明确拒绝的请求会退回预扣。取得产物后先保留结果和应收金额，补扣暂时失败时仍可查询产物。启用异步任务轮询（`UPDATE_TASK=true`，默认开启）后，后台按原金额重试，连续失败达到 12 次后转人工核对。

升级时网关自动创建或更新任务表 `audio_creations`，各实例需共享该数据库。方舟同步执行生成，发起调用的网关进程负责接收结果。滚动更新时，应用和编排层的退出宽限时间应覆盖最长 15 分钟的上游等待时间，并留出排空和写库余量。若该进程被强制终止，已有任务可查询，未写回的任务在创建 30 分钟后显示 `expired`。遇到这种情况应按任务对应的请求 ID 核对消费；网关不会自动重发可能已执行的请求。

2026-12-07 按火山方舟《音频生成 API》核对，本地使用模拟上游验证了创建、轮询、产物映射、任务归属、幂等与按毫秒结算。真实方舟账号的端到端调用待验证。[火山方舟文档索引](https://ark.volcengine.com/llms.txt)
