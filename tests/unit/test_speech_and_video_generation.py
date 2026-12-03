"""TTS（speechConfig）与 Veo（videoConfig）参数移植的回归测试。

移植自上游 DeconstructedCube/aistudio-api：generation_config 槽位 14（多态
输出模态）、15（speech_config）、24（video_config），以及裸 PCM → WAV 合并。
"""

import base64

from aistudio_api.api.schemas import GeminiGenerateContentRequest
from aistudio_api.application.chat_service import (
    encode_speech_config_to_wire,
    normalize_gemini_request,
)
from aistudio_api.domain.models import GeneratedImage
from aistudio_api.infrastructure.gateway.wire_codec import AistudioWireCodec
from aistudio_api.infrastructure.gateway.wire_parser import (
    merge_audio_images,
    pcm_to_wav,
)
from aistudio_api.infrastructure.gateway.wire_spec import GenerationConfigIndex
from aistudio_api.infrastructure.gateway.wire_types import AistudioImageOutputMode

TTS_MODEL = "gemini-3.8-flash-tts"
VEO_MODEL = "veo-3.1-generate-preview"


def _normalize(model: str, generation_config: dict | None = None):
    req = GeminiGenerateContentRequest.model_validate(
        {
            "contents": [{"role": "user", "parts": [{"text": "hi"}]}],
            "generationConfig": generation_config or {},
        }
    )
    return normalize_gemini_request(req, model, native_schema=True)


def _wire_generation_config(model: str, overrides: dict | None) -> list:
    codec = AistudioWireCodec()
    request = codec.build_request(
        model=model, prompt="hi", generation_config_overrides=overrides
    )
    return request.generation_config.values


# ── 槽位常量 ────────────────────────────────────────────────────────────────


def test_wire_slot_indexes_match_upstream():
    assert int(GenerationConfigIndex.RESPONSE_MODALITIES) == 14
    assert int(GenerationConfigIndex.IMAGE_OUTPUT_MODE) == 14
    assert int(GenerationConfigIndex.SPEECH_CONFIG) == 15
    assert int(GenerationConfigIndex.VIDEO_CONFIG) == 24


# ── responseModalities ──────────────────────────────────────────────────────


def test_audio_modality_encodes_as_wire_three():
    overrides = _normalize(TTS_MODEL, {"responseModalities": ["AUDIO"]})
    assert overrides.generation_config_overrides is not None
    assert overrides.generation_config_overrides["response_modalities"] == [3]


def test_video_modality_encodes_as_wire_four():
    overrides = _normalize(VEO_MODEL, {"responseModalities": ["VIDEO"]})
    assert overrides.generation_config_overrides is not None
    assert overrides.generation_config_overrides["response_modalities"] == [4]
    both = _normalize(VEO_MODEL, {"responseModalities": ["VIDEO", "TEXT"]})
    assert both.generation_config_overrides is not None
    assert both.generation_config_overrides["response_modalities"] == [4, 1]


def test_image_modality_still_uses_image_output_mode():
    overrides = _normalize(
        "gemini-3.1-flash-image-preview", {"responseModalities": ["IMAGE", "TEXT"]}
    )
    assert overrides.generation_config_overrides is not None
    mode = overrides.generation_config_overrides["image_output_mode"]
    assert isinstance(mode, AistudioImageOutputMode)
    assert mode.include_text is True
    assert "response_modalities" not in overrides.generation_config_overrides


# ── speechConfig ────────────────────────────────────────────────────────────


def test_speech_config_single_voice_wire_shape():
    wire = encode_speech_config_to_wire(
        {"voiceConfig": {"prebuiltVoiceConfig": {"voiceName": "Kore"}}}
    )
    assert wire == [[["Kore"]]]


def test_speech_config_language_code_and_voice_shortcut():
    wire = encode_speech_config_to_wire(
        {"voiceConfig": {"voice": "Puck"}, "languageCode": "zh-CN"}
    )
    assert wire == [[["Puck"]], "zh-CN"]


def test_speech_config_multi_speaker_encodes_mode():
    wire = encode_speech_config_to_wire(
        {
            "multiSpeakerVoiceConfig": {
                "mode": "CONVERSATIONAL",
                "speakerVoiceConfigs": [
                    {
                        "speaker": "Joe",
                        "voiceConfig": {"prebuiltVoiceConfig": {"voiceName": "Kore"}},
                    },
                    {"speaker": "Jane", "voiceConfig": {"voice": "Puck"}},
                ],
            }
        }
    )
    assert wire == [
        None,
        None,
        [None, [["Joe", [["Kore"]]], ["Jane", [["Puck"]]]], 2],
    ]


def test_speech_config_defaults_to_zephyr_when_voice_missing():
    wire = encode_speech_config_to_wire({"languageCode": "en-US"})
    assert wire == [[["Zephyr"]], "en-US"]


def test_speech_config_sets_audio_modality_and_drops_thinking():
    overrides = _normalize(
        TTS_MODEL,
        {
            "speechConfig": {
                "voiceConfig": {"prebuiltVoiceConfig": {"voiceName": "Kore"}}
            }
        },
    )
    params = overrides.generation_config_overrides
    assert params is not None
    assert params["speech_config"] == [[["Kore"]]]
    assert params["response_modalities"] == [3]
    # 纯语音生成携带 thinking / maxOutputTokens 会被上游 400。
    assert params["thinking_config"] is None
    assert params["max_tokens"] is None


def test_tts_model_gets_speech_defaults_without_explicit_config():
    params = _normalize(TTS_MODEL).generation_config_overrides
    assert params is not None
    assert params["response_modalities"] == [3]
    assert params["speech_config"] == [[["Zephyr"]]]


def test_text_model_keeps_no_speech_overrides():
    params = _normalize("gemini-3.8-flash").generation_config_overrides or {}
    assert "speech_config" not in params
    assert "response_modalities" not in params


# ── videoConfig ─────────────────────────────────────────────────────────────


def test_video_config_encodes_three_element_array():
    params = _normalize(
        VEO_MODEL,
        {
            "videoConfig": {
                "aspectRatio": "9:16",
                "duration": "6s",
                "resolution": "720p",
            }
        },
    ).generation_config_overrides
    assert params is not None
    assert params["video_config"] == ["9:16", "6s", "720p"]


def test_video_config_task_is_dropped():
    params = _normalize(
        VEO_MODEL, {"videoConfig": {"aspectRatio": "16:9", "task": "text-to-video"}}
    ).generation_config_overrides
    assert params is not None
    assert params["video_config"] == ["16:9", None, None]


# ── wire 编码 ───────────────────────────────────────────────────────────────


def test_wire_generation_config_places_speech_slots():
    values = _wire_generation_config(
        TTS_MODEL,
        {
            "response_modalities": [3],
            "speech_config": [[["Kore"]], "zh-CN"],
            "thinking_config": None,
            "max_tokens": None,
        },
    )
    assert values[GenerationConfigIndex.RESPONSE_MODALITIES] == [3]
    assert values[GenerationConfigIndex.SPEECH_CONFIG] == [[["Kore"]], "zh-CN"]
    # 尾部 None 会被裁掉：纯语音请求不应出现 thinking / maxOutputTokens 槽位。
    assert len(values) <= int(GenerationConfigIndex.SPEECH_CONFIG) + 1
    assert len(values) <= GenerationConfigIndex.THINKING_CONFIG


def test_wire_generation_config_places_video_slot():
    values = _wire_generation_config(
        VEO_MODEL,
        {"response_modalities": [4], "video_config": ["16:9", "8s", "1080p"]},
    )
    assert values[GenerationConfigIndex.RESPONSE_MODALITIES] == [4]
    assert values[GenerationConfigIndex.VIDEO_CONFIG] == ["16:9", "8s", "1080p"]


def test_image_output_mode_enum_encodes_into_modality_slot():
    params = _normalize(
        "gemini-3.1-flash-image-preview", {"responseModalities": ["IMAGE"]}
    ).generation_config_overrides
    values = _wire_generation_config("gemini-3.1-flash-image-preview", params)
    # 图片模态走 AistudioImageOutputMode 编码：纯图 [2] / 图文 [2, 1]。
    assert values[GenerationConfigIndex.RESPONSE_MODALITIES] == [2]


# ── 音频合并 ────────────────────────────────────────────────────────────────


def test_pcm_to_wav_writes_riff_header():
    wav = pcm_to_wav(b"\x00\x01" * 8)
    assert wav[:4] == b"RIFF"
    assert wav[8:12] == b"WAVE"
    assert wav[12:16] == b"fmt "
    assert wav[36:40] == b"data"
    assert len(wav) == 44 + 16


def _pcm_image(payload: bytes, mime: str = "audio/L16; rate=24000"):
    return GeneratedImage(mime=mime, raw_b64=base64.b64encode(payload).decode("ascii"))


def test_merge_audio_images_concatenates_pcm_chunks():
    images = [_pcm_image(b"\x01\x00" * 4) for _ in range(3)]
    merged = merge_audio_images(images)
    assert len(merged) == 1
    assert merged[0].mime == "audio/wav"
    assert len(merged[0].data) == 44 + 3 * 8


def test_merge_audio_images_keeps_non_audio_and_order():
    images = [
        _pcm_image(b"\x01\x00" * 2),
        GeneratedImage(mime="image/png", raw_b64="iVBORw0KGgo="),
        _pcm_image(b"\x02\x00" * 2),
    ]
    merged = merge_audio_images(images)
    assert [image.mime for image in merged] == ["audio/wav", "image/png", "audio/wav"]


def test_merge_audio_images_is_noop_without_audio():
    images = [GeneratedImage(mime="image/png", raw_b64="iVBORw0KGgo=")]
    assert merge_audio_images(images) == images


def test_wav_audio_passes_through_unchanged():
    original = GeneratedImage(
        mime="audio/wav", raw_b64=base64.b64encode(b"x" * 4).decode()
    )
    merged = merge_audio_images([original])
    assert merged[0] is original


def test_end_to_end_tts_request_carries_no_thinking_or_max_tokens():
    """端到端：TTS 请求落到 wire 后不得携带 thinking/maxOutputTokens 槽位。

    上游对纯语音生成携带这两个参数直接 400，而模型档案的浏览器默认档会
    自动注入它们——这里校验 ``_apply_speech_output_overrides`` 的抑制在
    ``build_request`` 之后依然有效（占位档位回填分支不得复活 thinking）。
    """
    normalized = _normalize(TTS_MODEL, {"speechConfig": {"languageCode": "zh-CN"}})
    values = _wire_generation_config(TTS_MODEL, normalized.generation_config_overrides)

    assert values[GenerationConfigIndex.RESPONSE_MODALITIES] == [3]
    assert values[GenerationConfigIndex.SPEECH_CONFIG][1] == "zh-CN"
    # 尾部 null 裁剪后数组止于 speech_config 槽，thinking(16) 不在其中
    assert len(values) <= GenerationConfigIndex.SPEECH_CONFIG + 1
    assert values[GenerationConfigIndex.MAX_TOKENS] is None
