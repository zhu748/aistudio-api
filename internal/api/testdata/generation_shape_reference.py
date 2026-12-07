"""Generate offline HTTP fixtures from the original Python application's router.

Set PYTHONPATH to the reference checkout's src (and optional loopback guard);
cwd, storage and configuration should be temporary. No accounts or external
calls are used. Only the final generator is stubbed, after normal conversion.
"""
import json
import sys
from pathlib import Path
from unittest.mock import patch

from fastapi import HTTPException
from fastapi.testclient import TestClient
from aistudio_api.api.app import app
from aistudio_api.api.dependencies import get_client
from aistudio_api.api import routes_compat

paths = {"chat": "/v1/chat/completions", "responses": "/v1/responses", "messages": "/v1/messages"}
messages = [{"role": "user", "content": "hello"}]
by_kind = {
    "chat": [
        {"n": "1.0", "seed": "1_000", "logprobs": "yes", "parallel_tool_calls": "off"},
        {"response_format": []}, {"stream_options": 5}, {"logprobs": 2},
        {"stop": ["STOP", None]}, {"tool_choice": 3}, {"max_completion_tokens": "1e2"},
        {"reasoning": []}, {"thinking": 1}, {"user": 7}, {"n": None},
        {"messages": [{}]}, {"messages": [None]}, {"messages": [{"role": 12, "content": "x"}]},
        {"messages": [{"role":"user","content":[None],"name":42}]},
        {"messages": [{"role":"assistant","content": "text","tool_calls":[3]}]},
        {"messages": [{"role":"assistant","content": "text","reasoning_details":{}}]},
    ],
    "responses": [
        {"input": [3]}, {"instructions": {}}, {"include":[42]}, {"text": "public"},
        {"store": []}, {"store": 2}, {"store":"bad"}, {"store":"yes"}, {"store":1},
        {"max_output_tokens":"43.0", "parallel_tool_calls":"false"}, {"input":"hello","new_extension":{"ok":True}},
        {"tool_choice":11}, {"previous_response_id":[]}, {"metadata":[]},
    ],
    "messages": [
        {"system":7}, {"system":[{},"text"]}, {"stop_sequences":[7]}, {"output_config":3},
        {"thinking":[]},{"metadata":[]},{"tool_choice":"auto"},{"top_k": "8.00"},
        {"messages": [{}]},{"messages": [None]},{"messages": [{"role":False,"content":"ok"}]},
        {"messages": [{"role":"user","content":[None]}]},
    ],
}
common = [
    {"stream":"bad"}, {"stream":2}, {"stream":[]}, {"stream":None}, {"stream":" on "},
    {"temperature":"not-a-number"}, {"temperature":{}}, {"temperature":"NaN"},
    {"top_p":"0x1p0"}, {"tools":{}}, {"tools":[None]}, {"tools":["not-a-tool"]},
    {"tools": {"id":"private-test-only"}, "temperature":"private-test-only","stream":{}},
    {"stream":"off", "temperature":" .25 ", "top_p": "1_0e-1"},
    {"model":42}, {"model":None},
]
calls = 0


async def stop_at_generator(*args, **kwargs):
    global calls
    calls += 1
    raise HTTPException(503, detail="Offline dispatch marker")


def main():
    out = []
    app.dependency_overrides[get_client] = lambda: object()
    with patch.object(routes_compat, "handle_gemini_generate_content", stop_at_generator):
        client = TestClient(app, raise_server_exceptions=False)
        for proto, path in paths.items():
            body = {"model": "fixture", **({"input":"hello"} if proto=="responses" else {"messages":messages})}
            for i, patch_fields in enumerate(common + by_kind[proto]):
                supplied = body | patch_fields
                before = calls
                r = client.post(path, headers={"x-api-key":"sk-test-key"}, json=supplied)
                row = {"protocol":proto, "body":supplied, "accepted":before != calls}
                if not row["accepted"]:
                    assert r.status_code == 400, (proto,i,r.status_code)
                    row["error"] = r.json()["error"]["message"]
                    assert "private-test-only" not in row["error"]
                out.append(row)
    Path(sys.argv[1]).write_text("[\n"+",\n".join("  "+json.dumps(x,ensure_ascii=False,separators=(",",":")) for x in out)+"\n]\n")


if __name__ == "__main__":
    main()
