"""Original unary Chat thought owners survive a stock SDK history echo, or none do."""

import base64
import json
from typing import cast

import openai
import pytest
from openai.types.chat import ChatCompletionMessage, ChatCompletionMessageParam
from test_anti_truncation_variants import variant_config as variant_config
from test_compat_media_routes import _client_options, _serialized_contents
from test_ordered_tool_routes import chunk
from test_signed_part_roundtrip import MODEL, PROMPT, route as route, signature, thought

from aistudio_api.api.dependencies import get_client
from aistudio_api.application import _unary_chat_prefix as proof, compat_openai
from aistudio_api.domain.tool_signatures import SKIP_THOUGHT_SIGNATURE
from aistudio_api.infrastructure.gateway.wire_parser import parse_text_output
from aistudio_api.infrastructure.gateway.wire_spec import PartIndex
from aistudio_api.infrastructure.gateway.wire_types import AistudioPart
from aistudio_api.infrastructure.signature_trace import ThoughtSignatureTrace


def _details(owners):
    return [
        {
            "type": "reasoning.text",
            "format": "google-gemini-v1",
            "index": i,
            "text": owner.text,
            "signature": owner.thought_signature,
        }
        for i, owner in enumerate(owners)
    ]


@pytest.mark.parametrize("empty", [False, True], ids=["mixed", "all-signed-empty"])
async def test_sdk_replays_the_typed_message_itself_with_reverse_results(route, empty):
    texts = ("", "", "") if empty else (" A\n", "", "\tβ 🙂 ")
    owners = [thought(value, str(i)) for i, value in enumerate(texts)]
    visible = AistudioPart(text="Two swatches.")
    calls = [
        AistudioPart(
            function_call=("describe", {"shade": k}, k), thought_signature=signature(k)
        )
        for k in ("A", "B")
    ]
    route.wire.reply(*owners, visible, *calls)
    wire = _serialized_contents(route)
    async with openai.AsyncOpenAI(
        base_url="http://fixture.invalid/v1", **_client_options(route)
    ) as client:
        result = await client.chat.completions.create(
            model=MODEL, messages=[cast("ChatCompletionMessageParam", PROMPT)]
        )
        message = result.choices[0].message
        assert isinstance(message, ChatCompletionMessage)
        shown = message.model_dump(exclude_none=True)
        assert result.choices[0].finish_reason == "tool_calls"
        assert shown["content"] == visible.text
        assert shown["reasoning_details"] == _details(owners)
        assert "extra_content" not in shown
        if empty:
            assert "reasoning_content" not in shown
        else:
            assert shown["reasoning_content"] == "".join(texts)
        assert [
            (c["id"], c["extra_content"]["google"]["thought_signature"])
            for c in shown["tool_calls"]
        ] == [(k, signature(k)) for k in ("A", "B")]
        # The dump above is inspection only: the SDK serializes its actual
        # response object into the second request. Results are inert text.
        route.wire.reply(AistudioPart(text="Done."))
        reply = await client.chat.completions.create(
            model=MODEL,
            messages=cast(
                "list[ChatCompletionMessageParam]",
                [
                    PROMPT,
                    message,
                    *(
                        {"role": "tool", "tool_call_id": k, "content": "Color " + k}
                        for k in ("B", "A")
                    ),
                ],
            ),
        )
        assert reply.choices[0].message.content == "Done."
    assert wire[-1] == [
        [[AistudioPart(text=PROMPT["content"]).to_wire()], "user"],
        [[p.to_wire() for p in (*owners, visible, *calls)], "model"],
        [
            [
                AistudioPart(
                    function_response=("describe", {"result": "Color " + k}, k)
                ).to_wire()
                for k in ("B", "A")
            ],
            "user",
        ],
    ]


_A, _B = thought("A", "first"), thought("β", "second")
_VISIBLE = [None, "answer"]


def _slot(part, slot, value):
    raw = list(part)
    raw.extend([None] * (1 + slot - len(raw)))
    raw[slot] = value
    return raw


def _doc(*rows):
    return json.dumps([rows], ensure_ascii=False)


async def _message(route, raw, *, headers=None, model=MODEL, **kwargs):
    route.wire.raw = raw.encode()
    response = await route.raw.post(
        "/v1/chat/completions",
        headers=headers,
        json={"model": model, "messages": [PROMPT], **kwargs},
    )
    assert response.status_code == 200, response.text
    return response.json()["choices"][0]["message"]


@pytest.mark.parametrize("wrapper", ["direct", "rows", "batch"])
async def test_complete_document_and_known_flag_and_call_slots(route, wrapper):
    parts = []
    for owner, flag in [(_A, PartIndex.THOUGHT_LEAD), (_B, PartIndex.THOUGHT_FLAG)]:
        raw = _slot(owner.to_wire(), PartIndex.THOUGHT_ALT_FLAG, None)
        parts.append(_slot(raw, flag, True))
    call = _slot([], PartIndex.FUNCTION_CALL, ["sample", {"key": "v"}, "K"])
    rows = [chunk(parts), chunk([_VISIBLE, call], 1)]
    candidate = chunk([*parts, _VISIBLE, call], 1)[0][0]
    candidate.extend([None, "STOP", []])
    terminal = [[candidate], None, [3, 4, 7], None, None, None, None, "r-ok"]
    value = {"direct": terminal, "rows": rows, "batch": [rows]}[wrapper]
    message = await _message(route, " \t)]}'\r\n" + json.dumps(value) + "\n")
    assert message["reasoning_details"] == _details([_A, _B])
    assert message["reasoning_content"] == "Aβ"
    assert message["tool_calls"][0]["id"] == "K"


def _reject_cases():
    a, b = _A.to_wire(), _B.to_wire()
    # Some of these are parsed as *ordinary signed text* by the rendered
    # projection. Detect the extra child/field at the upstream wire instead.
    for label, slot, value in [
        ("nameless-call", 3, ["", None]),
        ("nameless-result", 4, []),
        ("empty-code", 8, []),
        ("empty-result", 9, []),
        ("unknown-child", 13, {}),
        ("future-slot", 17, False),
        ("file", 5, ["ignored"]),
        ("dual-flag", 0, True),
    ]:
        yield label, _doc(chunk([_slot(a, slot, value), b, _VISIBLE], 1))
    for name, marker in [
        ("invalid", "bad:marker"),
        ("sentinel", SKIP_THOUGHT_SIGNATURE),
        ("unpadded", "YQ"),
        ("url-alphabet", "_w=="),
        ("pad-bits", "YR=="),
        (
            "envelope",
            base64.b64encode(b'{"aistudio_thought_signature":"YQ=="}').decode(),
        ),
        (
            "empty-envelope",
            base64.b64encode(
                '{"aistudio_thought_signature":null}'.encode("utf-16")
            ).decode(),
        ),
    ]:
        yield name, _doc(chunk([a, _slot(b, 14, marker), _VISIBLE], 1))
    for label, parts in [
        ("body-first", [_VISIBLE, a, b]),
        ("interleaved", [a, _VISIBLE, b]),
        ("empty-visible-gap", [a, [None, ""], b, _VISIBLE]),
        ("new-unsigned-thought", [a, b, _VISIBLE, [True, "late"]]),
        ("detached-gap", [a, _slot([], 14, signature("orphan")), b, _VISIBLE]),
        ("malformed-part", [a, None, b, _VISIBLE]),
        ("nameless-tail", [a, b, _VISIBLE, _slot([], 3, ["", {}, "id"])]),
        ("incomplete-call", [a, b, _VISIBLE, _slot([], 3, ["x", "{", "id"])]),
    ]:
        yield label, _doc(chunk(parts, 1))
    yes, cont, stop = chunk([a, b, _VISIBLE], 1), chunk([a, b, _VISIBLE]), chunk([], 1)
    yield "no-terminal", _doc(cont)
    yield "early-stop", _doc(chunk([a], 1), chunk([b, _VISIBLE]))
    yield "two-stops", _doc(yes, stop)
    yield "post-terminal-empty", _doc(yes, chunk([[None, ""]]))
    yield (
        "post-terminal-thought",
        _doc(yes, chunk([thought("", "late").to_wire()]), stop),
    )
    yield "non-stop-then-stop", _doc(chunk([a, b, _VISIBLE], 2), stop)
    yield "non-stop", _doc(chunk([a, b, _VISIBLE], 3))
    yield "continuation-then-stop", _doc(chunk([a], 22), chunk([b, _VISIBLE], 1))
    yield "extra-candidate", _doc([[yes[0][0], yes[0][0]]])
    yield "discarded-row", _doc(cont, "diagnostic", stop)
    yield "bad-tail", _doc(yes) + "\nignored"
    yield "multidocument", json.dumps(cont) + "\n" + json.dumps(stop)
    yield "nested-usage-is-not-a-row", _doc([*yes, None, stop])
    tail_call = _slot([], 3, ["sample", {"key": 1}, "K"])
    doc = _doc(chunk([a, b, _VISIBLE, tail_call], 1))
    yield "duplicate-object-key", doc.replace('"key": 1', '"key": 0, "key": 1')
    # Put a non-standard JSON number in a position the normal parser ignores.
    yield "non-finite", _doc([*yes, float("nan")])
    yield "nonjson-framing", "\u00a0" + _doc(yes)


@pytest.mark.parametrize(
    "label,raw", [pytest.param(k, v, id=k) for k, v in _reject_cases()]
)
async def test_unsafe_provenance_never_publishes_a_subset(route, label, raw):
    message = await _message(route, raw)
    assert "reasoning_details" not in message
    assert "extra_content" not in message


@pytest.mark.parametrize("hit", [False, True])
async def test_trace_counts_commits_or_drops_exactly_once(route, monkeypatch, hit):
    trace = ThoughtSignatureTrace()
    monkeypatch.setattr(compat_openai, "get_signature_trace", lambda: trace)
    raw = _doc(
        chunk([_A.to_wire(), _B.to_wire(), [None, "answer!"], [None, "!tail"]], 1)
    )
    message = await _message(route, raw, stop="!!" if hit else "??")
    assert message["content"] == ("answer" if hit else "answer!!tail")
    assert message["reasoning_content"] == "Aβ"
    assert ("reasoning_details" in message) is not hit
    assert (trace.client_out_total, trace.client_out_dropped) == (
        (0, 2) if hit else (2, 0)
    )
    assert trace.client_out_carriers == ([] if hit else ["reasoning_details"])


@pytest.mark.parametrize(
    "case", ["absent", "synthetic", "different-text", "different-marker", "reordered"]
)
async def test_missing_or_mismatched_winning_output_cannot_certify(
    route, monkeypatch, case
):
    raw = _doc(chunk([_A.to_wire(), _B.to_wire(), _VISIBLE], 1))
    output = parse_text_output(raw)
    if case == "absent":
        output.raw_response = ""
    elif case == "synthetic":
        output.candidates[0].ordered_parts = None
    else:
        # Keep the final display string identical even when original boundaries differ.
        parts = {
            "different-text": [thought("Aβ", "first"), thought("", "second")],
            "different-marker": [_A, thought("β", "other")],
            "reordered": [thought("A", "second"), thought("β", "first")],
        }[case]
        output.raw_response = _doc(chunk([*(p.to_wire() for p in parts), _VISIBLE], 1))

    async def generate(**kwargs):
        return output

    monkeypatch.setattr(
        route.app.dependency_overrides[get_client](), "generate_content", generate
    )
    message = await _message(route, raw)
    assert "reasoning_details" not in message
    assert message["reasoning_content"] == "Aβ"


@pytest.mark.parametrize("kind", ["singleton", "signed-empty", "diagnostic"])
async def test_legacy_scalar_or_empty_diagnostic_unchanged(route, kind):
    owner = thought("" if kind != "singleton" else "only thought", "one")
    parts = (
        [owner.to_wire(), _VISIBLE]
        if kind != "diagnostic"
        else [owner.to_wire(), owner.to_wire()]
    )
    message = await _message(route, _doc(chunk(parts, 1)))
    assert "reasoning_details" not in message
    if kind == "diagnostic":
        assert "空回诊断" in message["content"] and "extra_content" not in message
    else:
        assert message["reasoning_content"] == owner.text
        assert message["extra_content"] == {
            "google": {"thought_signature": owner.thought_signature}
        }


@pytest.mark.parametrize(
    "model,active",
    [
        (MODEL, True),
        ("gemini-3.7-flash-at", False),
        ("gemini-3.7-flash-at-stream", False),
    ],
)
async def test_effective_at_and_resolved_variants_are_out_of_scope(
    route, variant_config, model, active
):
    raw = _doc(chunk([_A.to_wire(), _B.to_wire(), _VISIBLE], 1))
    message = await _message(
        route, raw, model=model, headers={"X-Anti-Truncation": str(active).lower()}
    )
    assert message["reasoning_content"] == "Aβ" and "reasoning_details" not in message


@pytest.mark.parametrize(
    "budget", ["owners", "bytes-at", "bytes-over", "document-ascii", "document-unicode"]
)
async def test_optional_budget_fails_closed_without_changing_display(
    route, monkeypatch, budget
):
    raw = _doc(chunk([_A.to_wire(), _B.to_wire(), _VISIBLE], 1))
    size = sum(
        len((p.text or "").encode()) + len(p.thought_signature or "") for p in (_A, _B)
    )
    if budget == "owners":
        monkeypatch.setattr(proof, "_MAX_OWNERS", 1)
    elif budget.startswith("bytes"):
        monkeypatch.setattr(
            proof, "_MAX_OWNER_BYTES", size - int(budget == "bytes-over")
        )
    else:
        if budget == "document-ascii":
            raw = json.dumps(json.loads(raw), ensure_ascii=True)
        monkeypatch.setattr(
            proof,
            "_MAX_DOCUMENT_BYTES",
            len(raw) - 1 if raw.isascii() else len(raw) * 4 - 1,
        )

        class NoDecode:
            def raw_decode(self, *args):
                pytest.fail("over-budget evidence entered the optional decoder")

        monkeypatch.setattr(proof, "_DECODER", NoDecode())
    message = await _message(route, raw)
    assert message["content"] == "answer" and message["reasoning_content"] == "Aβ"
    assert ("reasoning_details" in message) is (budget == "bytes-at")


async def test_inactive_at_despite_header_uses_actual_context(route):
    raw = _doc(chunk([_A.to_wire(), _B.to_wire(), _VISIBLE], 1))
    message = await _message(
        route, raw, headers={"X-Anti-Truncation": "true"}, stop="unmatched"
    )
    assert message["reasoning_details"] == _details([_A, _B])


@pytest.mark.parametrize(
    "model", [MODEL, "gemini-3.7-flash-at"], ids=["real-sse", "buffered-sse"]
)
async def test_neither_stream_path_consults_unary_evidence(
    route, variant_config, monkeypatch, model
):
    def no_inspection(*args):
        pytest.fail("a streaming request consulted unary provenance")

    monkeypatch.setattr(proof.UnaryChatPrefix, "inspect", no_inspection)
    route.wire.reply(_A, _B, AistudioPart(text="answer"))
    response = await route.raw.post(
        "/v1/chat/completions",
        json={"model": model, "messages": [PROMPT], "stream": True},
    )
    assert response.status_code == 200 and response.text.endswith("data: [DONE]\n\n")
    assert "reasoning_details" not in response.text
