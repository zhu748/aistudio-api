"""A signed tool call and its optional thought summary keep their own history identity."""

from pathlib import Path

import pytest

from aistudio_api.domain.tool_signatures import ThoughtSignatureCache
from aistudio_api.infrastructure.gateway import model_turns
from aistudio_api.infrastructure.gateway.wire_types import AistudioContent, AistudioPart
from aistudio_api.infrastructure.signature_trace import ThoughtSignatureTrace


def test_unobserved_signed_call_prefix_binds_joined_thoughts(
    monkeypatch: pytest.MonkeyPatch, tmp_path: Path
) -> None:
    def prefix(case: str, *thoughts: str) -> str:
        # Each comparison starts from empty warm and cold caches and stores nothing.
        cache = ThoughtSignatureCache(tmp_path / f"{case}.json")
        trace = ThoughtSignatureTrace()
        monkeypatch.setattr(model_turns, "get_signature_cache", lambda: cache)
        monkeypatch.setattr(model_turns, "get_signature_trace", lambda: trace)
        contents = [
            AistudioContent.from_user_prompt("Look up blue."),
            AistudioContent(
                "model",
                [
                    *(AistudioPart(thought=True, text=text) for text in thoughts),
                    AistudioPart(
                        function_call=("lookup", {"key": "blue"}, "call-blue"),
                        thought_signature="c3ludGhldGljLXRvb2wtbWFya2Vy",
                    ),
                ],
            ),
            AistudioContent(
                "user",
                [AistudioPart(function_response=("lookup", {"value": 7}, "call-blue"))],
            ),
        ]
        wire = [content.to_wire() for content in contents]
        forwarded, token, context = model_turns.ModelTurnHistory().prepare(
            "fixture", contents
        )
        assert [content.to_wire() for content in forwarded] == wire
        assert token is None and context is not None
        assert trace.replay_items == [
            {
                "turn_index": 1,
                "action": "miss",
                "reason": "explicit_sig_unobserved",
                "fc_count": 1,
                "restored_sigs": 0,
            }
        ]
        return context.prefix

    absent = prefix("absent")
    empty = prefix("empty", "")
    full = prefix("full", "Use blue.")
    other = prefix("other", "Use green.")
    assert full == prefix("repeat", "Use blue.") == prefix("split", "Use ", "blue.")
    assert len({absent, empty, full, other}) == 4
    # The pre-fix fixture digest omitted thoughts; no variant may retain it.
    legacy = "9eafc5cf52dde70a9e2b7362dda3d3e73c01d88174d7b7ae1366cf1c862c4bab"
    assert legacy not in {absent, empty, full, other}
