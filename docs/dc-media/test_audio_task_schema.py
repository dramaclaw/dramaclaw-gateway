"""Portable contract vectors: python -m pytest (requires jsonschema)."""
import json
from pathlib import Path

import pytest
from jsonschema import Draft202012Validator

validator = Draft202012Validator(
    json.loads(Path(__file__).with_name("audio-task.request.schema.json").read_text())
)
audio, video, image = (
    {"type": kind, "url": "https://media.example/ref"} for kind in ("audio", "video", "image")
)


@pytest.mark.parametrize(("fields", "valid"), [
    ({"operation": "generation", "input": "Hello"}, True),
    ({"operation": "generation", "input": "Hello", "references": [image]}, True),
    ({"operation": "generation", "input": "Hello", "references": [audio] * 6}, True),
    ({"operation": "generation", "input": "Hello", "references": [image, audio]}, False),
    ({"operation": "video", "input": "Hello", "references": [video, audio]}, True),
    ({"operation": "video", "input": "Hello", "references": [video, video]}, False),
    ({"operation": "video", "input": "Hello", "references": [video, image]}, False),
    ({"operation": "dubbing", "target_language": "pt-BR", "references": [video]}, True),
    ({"operation": "dubbing", "target_language": "en", "references": [video], "input": ""}, False),
    ({"operation": "separation", "input": "isolate vocals", "references": [audio]}, True),
    ({"operation": "separation", "input": "isolate vocals", "references": [audio, audio]}, False),
    ({"operation": "separation", "input": "v", "references": [{"type":"audio","url":"data:audio/wav;base64,..."}]}, False),
    ({"operation": "separation", "input": "v", "references": [audio], "speed": 0}, False),
])
def test_audio_extension(fields, valid):
    assert validator.is_valid({"model": "seed-audio-1.5", **fields}) is valid


@pytest.mark.parametrize(("url", "valid"), [
    ("https://", False),
    ("https:///voice.wav", False),
    ("https://:443/voice.wav", False),
    ("https://?signature=value", False),
    ("https://media.example:8443/voice.wav?expires=123&signature=a%2Fb", True),
    ("https://[2606:4700::1111]/voice.wav", True),
])
def test_reference_url_host(url, valid):
    request = {"model": "seed-audio-1.5", "operation": "generation", "input": "Hello",
               "references": [{"type": "audio", "url": url}]}
    assert validator.is_valid(request) is valid
