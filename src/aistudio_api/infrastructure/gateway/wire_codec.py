"""Codec between typed request objects and reverse-engineered AI Studio wire arrays."""

from __future__ import annotations

import copy
import json

from aistudio_api.config import DEFAULT_TEXT_MODEL, settings
from aistudio_api.infrastructure.request_context import current_request, request_event
from aistudio_api.infrastructure.utils.logger import get_logger

from .model_defaults import (
    browser_default_max_tokens,
    browser_default_thinking_wire,
    locked_generation_config_overrides,
    model_unknown_flag_13,
    model_unknown_flag_45,
    resolve_model_defaults,
    snap_thinking_wire_to_model,
)
from .wire_parser import (
    WIRE_PART_INLINE_DATA_INDEX,
    parse_response_part,
    wire_file_id,
)
from .wire_spec import (
    GenerationConfigIndex,
    PartIndex,
    ThinkingConfigIndex,
    TopLevelIndex,
)
from .wire_types import (
    CODE_RESULT_OUTCOMES,
    AistudioContent,
    AistudioGenerationConfig,
    AistudioPart,
    AistudioRequest,
    ThinkingLevel,
    status_only_code_outcome,
)

TOOLS_TEMPLATES: dict[str, list[object]] = {
    "code_execution": [[]],
    "google_search": [None, None, None, [None, [[]]]],
    "google_maps": [None, None, None, None, None, None, None, None, None, None, []],
    "url_context": [None, None, None, None, None, None, None, []],
}

# 与 shipped config.yaml gemini 档案 ``thinking_config: {level: 2}`` 等价的
# wire 占位形态（AistudioThinkingConfig(level=MEDIUM, mode=1).to_wire()）。
# 该占位表示「默认档位跟随 ListModels 目录」而非固定 MEDIUM。
_SHIPPED_THINKING_PLACEHOLDER: list[object] = [1, None, None, 2]


def build_image_generation_search_tool(
    *, google_search: bool = False, image_search: bool = False
) -> list[object] | None:
    if not google_search and not image_search:
        return None
    if google_search and image_search:
        return [None, None, None, [None, [[], []]]]
    if google_search:
        return copy.deepcopy(TOOLS_TEMPLATES["google_search"])
    return [None, None, None, [None, [None, []]]]


def _normalize_tool_name(raw_name: str, *, is_image_model: bool = False) -> str:
    name = str(raw_name).strip().lower()
    if is_image_model:
        if name in {
            "google_search_and_image_search",
            "image_google_search_and_image_search",
        }:
            return "google_search_and_image_search"
        if name in {"image_search", "google_image_search"}:
            return "image_search"
        if name in {"google_search", "image_google_search"}:
            return "google_search"
    return name


def _allowed_builtin_tools_for_model(
    model: str | None, *, is_image_model: bool = False
) -> set[str]:
    if is_image_model:
        return {"google_search", "image_search", "google_search_and_image_search"}
    normalized_model = str(model or "").removeprefix("models/").lower()
    if normalized_model.startswith("gemma-"):
        allowed = {"google_search", "code_execution"}
    elif normalized_model.startswith("gemini-"):
        allowed = {"google_search", "code_execution", "google_maps", "url_context"}
    else:
        allowed = {"google_search", "code_execution"}

    if normalized_model:
        try:
            from .model_discovery import model_discovery

            info = model_discovery.get_cached_model_info(normalized_model)
            if info:
                caps = info.get("capabilities")
                if isinstance(caps, list):
                    for cap in caps:
                        if cap in (
                            "google_search",
                            "code_execution",
                            "google_maps",
                            "url_context",
                        ):
                            allowed.add(str(cap))
        except Exception:
            pass
    return allowed


def build_tools_from_names(
    tool_names: list[str] | tuple[str, ...],
    *,
    model: str | None = None,
    is_image_model: bool = False,
    drop_unsupported: bool = False,
) -> list[list]:
    allowed = _allowed_builtin_tools_for_model(model, is_image_model=is_image_model)
    if is_image_model:
        google_search = False
        image_search = False
        for raw_name in tool_names:
            name = _normalize_tool_name(raw_name, is_image_model=True)
            if not name:
                continue
            if name not in allowed:
                if drop_unsupported:
                    continue
                raise ValueError(
                    f"Tool {raw_name!r} is not allowed for model {model or 'unknown'}"
                )
            if name == "google_search_and_image_search":
                google_search = True
                image_search = True
            elif name == "google_search":
                google_search = True
            elif name == "image_search":
                image_search = True
        tool = build_image_generation_search_tool(
            google_search=google_search,
            image_search=image_search,
        )
        return [tool] if tool is not None else []

    tools: list[list[object]] = []
    for raw_name in tool_names:
        name = _normalize_tool_name(raw_name, is_image_model=False)
        if not name:
            continue
        if name not in allowed:
            if drop_unsupported:
                continue
            raise ValueError(
                f"Tool {raw_name!r} is not allowed for model {model or 'unknown'}"
            )
        if name not in TOOLS_TEMPLATES:
            if drop_unsupported:
                continue
            raise ValueError(f"Unsupported tool name: {raw_name!r}")
        tools.append(copy.deepcopy(TOOLS_TEMPLATES[name]))
    return tools


def _has_search_grounding_tools(tools: list[list] | None) -> bool:
    """tools 中是否存在 google_search 族服务端搜索工具。

    判定特征：函数声明容器形态 [None, [声明...]] 的 t[1] 为列表；
    google_search 族（含 image_search 变体）的搜索容器挂在 t[3]，即
    t[0]/t[1] 均为 None 且 t[3] 非空。maps(容器在 t[9])/
    url_context(t[7])/code_execution(t[0]) 均不满足该特征——与
    2026-11-15 抓包「纯自定义 FC 无时区槽」的浏览器形态一致。
    """
    for tool in tools or []:
        if (
            isinstance(tool, list)
            and len(tool) >= 4
            and tool[0] is None
            and tool[1] is None
            and tool[3] is not None
        ):
            return True
    return False


class AistudioWireCodec:
    MODEL_INDEX = TopLevelIndex.MODEL
    CONTENTS_INDEX = TopLevelIndex.CONTENTS
    SAFETY_INDEX = TopLevelIndex.SAFETY_SETTINGS
    GENERATION_CONFIG_INDEX = TopLevelIndex.GENERATION_CONFIG
    SNAPSHOT_INDEX = TopLevelIndex.SNAPSHOT
    SYSTEM_INSTRUCTION_INDEX = TopLevelIndex.SYSTEM_INSTRUCTION
    TOOLS_INDEX = TopLevelIndex.TOOLS
    EVERGREEN_MODEL_URI_INDEX = TopLevelIndex.EVERGREEN_MODEL_URI
    REQUEST_FLAG_INDEX = TopLevelIndex.REQUEST_FLAG
    SESSION_TOKEN_INDEX = TopLevelIndex.SESSION_TOKEN
    TIMEZONE_INDEX = TopLevelIndex.REQUEST_CONTEXT

    def decode(self, raw_body: str = "[]") -> AistudioRequest:
        parsed = json.loads(raw_body)
        if not isinstance(parsed, list):
            raise ValueError(
                f"wire body must be a JSON array, got {type(parsed).__name__}"
            )
        body = list(parsed)
        self._ensure_len(body, self.TIMEZONE_INDEX + 1)
        raw_gc = body[self.GENERATION_CONFIG_INDEX]
        return AistudioRequest(
            model=str(body[self.MODEL_INDEX] or DEFAULT_TEXT_MODEL),
            contents=self._decode_contents(body[self.CONTENTS_INDEX]),
            safety_settings=body[self.SAFETY_INDEX],
            generation_config=AistudioGenerationConfig(
                list(raw_gc) if isinstance(raw_gc, list) else []
            ),
            snapshot=body[self.SNAPSHOT_INDEX]
            if len(body) > self.SNAPSHOT_INDEX
            else None,
            system_instruction=self._decode_system_instruction(
                body[self.SYSTEM_INSTRUCTION_INDEX]
                if len(body) > self.SYSTEM_INSTRUCTION_INDEX
                else None
            ),
            tools=body[self.TOOLS_INDEX] if len(body) > self.TOOLS_INDEX else None,
            evergreen_model_uri=body[self.EVERGREEN_MODEL_URI_INDEX]
            if len(body) > self.EVERGREEN_MODEL_URI_INDEX
            and isinstance(body[self.EVERGREEN_MODEL_URI_INDEX], str)
            else None,
            request_flag=body[self.REQUEST_FLAG_INDEX]
            if len(body) > self.REQUEST_FLAG_INDEX
            else None,
            session_token=body[self.SESSION_TOKEN_INDEX]
            if len(body) > self.SESSION_TOKEN_INDEX
            else None,
            location=body[self.TIMEZONE_INDEX]
            if len(body) > self.TIMEZONE_INDEX
            else None,
            raw_body=body,
        )

    def encode(self, request: AistudioRequest) -> str:
        body = list(request.raw_body)
        self._ensure_len(body, self.SNAPSHOT_INDEX + 1)

        model = request.model
        if not model.startswith("models/"):
            model = f"models/{model}"
        body[self.MODEL_INDEX] = model
        body[self.CONTENTS_INDEX] = [content.to_wire() for content in request.contents]
        body[self.SAFETY_INDEX] = request.safety_settings
        body[self.GENERATION_CONFIG_INDEX] = request.generation_config.values
        body[self.SNAPSHOT_INDEX] = request.snapshot

        # Typed fields are authoritative even when cleared after decoding a
        # captured request. Keeping an old raw slot silently re-enables tools
        # or sends a stale system instruction/session token.
        optional_fields: tuple[tuple[int, object], ...] = (
            (
                self.SYSTEM_INSTRUCTION_INDEX,
                request.system_instruction.to_wire()
                if request.system_instruction is not None
                else None,
            ),
            (self.TOOLS_INDEX, request.tools),
            (self.EVERGREEN_MODEL_URI_INDEX, request.evergreen_model_uri),
            (self.REQUEST_FLAG_INDEX, request.request_flag),
            (self.SESSION_TOKEN_INDEX, request.session_token),
            (self.TIMEZONE_INDEX, request.location),
        )
        for index, value in optional_fields:
            if value is not None or len(body) > index:
                self._ensure_len(body, index + 1)
                body[index] = value

        model_defaults = resolve_model_defaults(request.model)
        if model_defaults.disable_safety_settings:
            body[self.SAFETY_INDEX] = None
        if not model_defaults.is_image_model:
            # 2026-11-15 getWeather 工具调用往返抓包（gc12/gc32）实证：
            # request_context(槽13时区)仅随 google_search 族服务端搜索工具
            # 出现（gc88/gc152 同批抓包带 [[null,null,"Asia/Shanghai"]]);
            # 纯自定义函数声明与无工具请求均不带该槽（尾部裁剪）。
            # AIStudio2API(Go) 全场景不发送该槽，上游宽容。
            if _has_search_grounding_tools(request.tools) or (
                request.location is not None
            ):
                self._ensure_len(body, self.TIMEZONE_INDEX + 1)
                tz_str = settings.timezone
                # 2026-11 真机抓包实测：request_context 恒为单元素形态
                # [[null,null,时区]]（旧三元素尾部 null,1 形态上游宽容但非浏览器形态）。
                body[self.TIMEZONE_INDEX] = request.location or [
                    [None, None, tz_str],
                ]
            else:
                while len(body) > self.SNAPSHOT_INDEX + 1 and body[-1] is None:
                    body.pop()
        return json.dumps(body, separators=(",", ":"), ensure_ascii=False)

    def build_request(
        self,
        *,
        model: str = DEFAULT_TEXT_MODEL,
        snapshot: str | None = None,
        prompt: str | None = None,
        contents: list[AistudioContent] | None = None,
        system_instruction: str | None = None,
        system_instruction_content: AistudioContent | None = None,
        tools: list[list] | None = None,
        tool_config: list[object] | None = None,
        safety_settings: list[list] | None = None,
        images: list[tuple[str, str]] | None = None,
        temperature: float | None = None,
        top_p: float | None = None,
        top_k: int | None = None,
        max_tokens: int | None = None,
        generation_config_overrides: dict | None = None,
        session_token: str | None = None,
    ) -> AistudioRequest:
        effective_contents = (
            contents
            if contents is not None
            else [AistudioContent.from_user_prompt(prompt=prompt or "", images=images)]
        )
        effective_sys = (
            system_instruction_content
            if system_instruction_content is not None
            else (
                AistudioContent(
                    role="user", parts=[AistudioPart(text=system_instruction)]
                )
                if system_instruction
                else None
            )
        )
        model_defaults = resolve_model_defaults(model)
        gc = AistudioGenerationConfig()
        user_overrides = dict(generation_config_overrides or {})
        user_specified_max_tokens = (
            max_tokens is not None or "max_tokens" in user_overrides
        )
        defaults = model_defaults.generation_config_overrides()
        for attr, value in defaults.items():
            setattr(gc, attr, value)
        for idx in model_defaults.clear_generation_config_indexes:
            gc._set_slot(idx, None)

        effective_safety = (
            safety_settings
            if safety_settings is not None
            else model_defaults.safety_settings_overrides()
        )

        if max_tokens is not None:
            gc.max_tokens = max_tokens
        if temperature is not None:
            gc.temperature = temperature
        if top_p is not None:
            gc.top_p = top_p
        if top_k is not None:
            gc.top_k = top_k
        for attr, value in user_overrides.items():
            if not hasattr(gc, attr):
                continue
            setattr(gc, attr, value)

        # 锁定槽位（lock_generation_config_indexes）：档案值在客户端参数之后
        # 强制写入，等价于「不管客户端传高还是中，都以档案为准」。管理员显式
        # 锁定即表示要原样下发，因此随后的目录吸附、占位档位替换与输出上限
        # 钳制全部跳过这些槽位——模型不支持该档位时由上游返回 400，而不是被
        # 静默改写成另一个档位（锁定失效却看不出来）。
        locked_overrides = locked_generation_config_overrides(model_defaults)
        if gc.response_modalities == [3] or gc.speech_config is not None:
            # 纯语音（TTS）请求不接受思考预算与输出上限，上游会直接 400；
            # 语音净化优先于锁定与档案默认值，否则「锁了思考强度就再也用不了
            # TTS」。这里直接清槽位，同时覆盖 defaults / lock / 客户端三条来源。
            for speech_attr in ("thinking_config", "max_tokens"):
                locked_overrides.pop(speech_attr, None)
            gc._set_slot(GenerationConfigIndex.THINKING_CONFIG, None)
            gc._set_slot(GenerationConfigIndex.MAX_TOKENS, None)
        for attr, value in locked_overrides.items():
            if not hasattr(gc, attr):
                continue
            setattr(gc, attr, value)
            get_logger("requests.parameters").debug(
                "锁定生成参数槽位: model=%s attr=%s", model, attr
            )

        # ── 浏览器形态默认值的模型自适应终化（2026-11 抓包逆向结论）──
        # 三条规则全部仅作用于「用户未显式指定」的默认槽位：
        # 1) 默认思考档位跟随 ListModels 元数据（3.5-lite 默认 MINIMAL=4，
        #    其余默认 MEDIUM=2），随后统一做档位吸附（不支持则升降档/丢弃）；
        # 2) generation_config[13] 开关从 ListModels [83] 自动推导
        #    （3.8-flash/carbon/argon 恒为 1，3.5-flash-lite 为 null）；
        # 3) 默认 maxOutputTokens=65536 按模型输出上限钳制（carbon 32768）。
        # shipped 档案的 {"level": 2}（MEDIUM）是与抓包对齐的占位形态，默认
        # 档位按目录自适应；管理员在模型档案里显式配置的其他形态（level≠2 /
        # budget / 自定义 mode）不再被目录默认覆盖——此前它们会被静默替换，
        # 档案配置形同虚设（2026-11 审查修复）。
        if (
            "thinking_config" not in user_overrides
            and "thinking_config" not in locked_overrides
            and gc.thinking_config == _SHIPPED_THINKING_PLACEHOLDER
        ):
            gc.thinking_config = browser_default_thinking_wire(model)
        if "thinking_config" not in locked_overrides:
            gc.thinking_config = snap_thinking_wire_to_model(
                model, gc.thinking_config
            )
        if gc.unknown_flag_13 is None and (
            GenerationConfigIndex.UNKNOWN_FLAG_13
            not in model_defaults.clear_generation_config_indexes
        ):
            flag13 = model_unknown_flag_13(model)
            if flag13 is not None:
                gc.unknown_flag_13 = flag13
        # 2026-11-14 hybrid 判别：目录 [85] 非空的 gemini-4 系恒携 [45]=1
        if gc.unknown_flag_45 is None and (
            GenerationConfigIndex.UNKNOWN_FLAG_45
            not in model_defaults.clear_generation_config_indexes
        ):
            flag45 = model_unknown_flag_45(model)
            if flag45 is not None:
                gc.unknown_flag_45 = flag45
        if (
            not user_specified_max_tokens
            and "max_tokens" not in locked_overrides
            and gc.max_tokens is not None
        ):
            capped = browser_default_max_tokens(model)
            if isinstance(gc.max_tokens, (int, float)) and capped < gc.max_tokens:
                gc.max_tokens = capped

        # 清除语义后的压缩：尾部 null 裁剪；全空数组回退 []（抓包对齐：
        # 无有效参数的请求体 generation_config 恒为空数组而非全 null 数组）。
        values = gc.values
        while values and values[-1] is None:
            values.pop()
        if not values:
            gc.values = []

        effective_tools: list[list] | None = tools if tools else None
        if tool_config is not None:
            is_none_mode = False
            allowed_names: list[str] | None = None
            if (
                isinstance(tool_config, list)
                and len(tool_config) > 1
                and isinstance(tool_config[1], list)
            ):
                if tool_config[1] and tool_config[1][0] == 3:
                    is_none_mode = True
                elif (
                    tool_config[1]
                    and len(tool_config[1]) > 1
                    and isinstance(tool_config[1][1], list)
                ):
                    allowed_names = [str(x) for x in tool_config[1][1]]
            elif isinstance(tool_config, dict):
                fcc = tool_config.get("functionCallingConfig") or tool_config.get(
                    "function_calling_config"
                )
                if isinstance(fcc, dict):
                    if fcc.get("mode") in (3, "NONE", "none"):
                        is_none_mode = True
                    raw_allowed = fcc.get("allowedFunctionNames") or fcc.get(
                        "allowed_function_names"
                    )
                    if isinstance(raw_allowed, list):
                        allowed_names = [str(x) for x in raw_allowed]
            if is_none_mode:
                effective_tools = None
            elif allowed_names is not None and effective_tools:
                filtered_tools: list[list[object]] = []
                allowed_set = set(allowed_names)
                for t in effective_tools:
                    if isinstance(t, list) and len(t) > 1 and isinstance(t[1], list):
                        filtered_decls = [
                            d
                            for d in t[1]
                            if isinstance(d, list) and d and d[0] in allowed_set
                        ]
                        if filtered_decls:
                            filtered_tools.append([t[0], filtered_decls])
                    else:
                        filtered_tools.append(t)
                effective_tools = filtered_tools or None

        observation = current_request.get()
        if observation is not None:
            effective: dict[str, object] = {
                "temperature": gc.temperature,
                "top_p": gc.top_p,
                "top_k": gc.top_k,
                "max_tokens": gc.max_tokens,
                "thinking_level": None,
                "thinking_budget": None,
                "thinking_mode": None,
            }
            # 语音/视频生成的关键参数也记进请求历史：TTS/Veo 出问题时最需要
            # 回看的是模态槽与音色/分辨率，而不是 temperature。
            if gc.response_modalities is not None:
                effective["response_modalities"] = gc.response_modalities
            if gc.speech_config is not None:
                effective["speech_config"] = gc.speech_config
            if gc.video_config is not None:
                effective["video_config"] = gc.video_config
            thinking = gc.thinking_config
            if isinstance(thinking, list):
                if len(thinking) > ThinkingConfigIndex.MODE:
                    effective["thinking_mode"] = thinking[ThinkingConfigIndex.MODE]
                if len(thinking) > ThinkingConfigIndex.BUDGET:
                    effective["thinking_budget"] = thinking[ThinkingConfigIndex.BUDGET]
                if len(thinking) > ThinkingConfigIndex.LEVEL:
                    raw_level = thinking[ThinkingConfigIndex.LEVEL]
                    if (
                        isinstance(raw_level, int)
                        and raw_level in ThinkingLevel._value2member_map_
                    ):
                        effective["thinking_level"] = ThinkingLevel(
                            raw_level
                        ).name.lower()
            observation.effective_parameters = effective
            request_event("configured", "生成参数已解析")
            get_logger("requests.parameters").info(
                "生成参数: model=%s thinking=%s budget=%s temperature=%s max_tokens=%s",
                model,
                effective["thinking_level"] or "未指定档位",
                effective["thinking_budget"],
                gc.temperature,
                gc.max_tokens,
            )

        return AistudioRequest(
            model=model,
            contents=effective_contents,
            safety_settings=effective_safety,
            generation_config=gc,
            snapshot=snapshot,
            system_instruction=effective_sys,
            tools=effective_tools,
            session_token=session_token,
        )

    def _decode_contents(self, raw_contents: object) -> list[AistudioContent]:
        contents: list[AistudioContent] = []
        if not isinstance(raw_contents, list):
            return contents
        for item in raw_contents:
            if not isinstance(item, list) or len(item) < 2:
                continue
            raw_parts, role = item[0], item[1]
            parts = []
            if isinstance(raw_parts, list):
                for raw_part in raw_parts:
                    parts.append(self.decode_part(raw_part))
            contents.append(AistudioContent(role=role, parts=parts))
        return contents

    def decode_part(self, raw_part: object) -> AistudioPart:
        """Decode the typed fields needed by signing and history matching."""
        parsed = parse_response_part(raw_part)
        part = AistudioPart(
            thought=parsed.thought,
            thought_signature=parsed.thought_signature or None,
        )
        if not isinstance(raw_part, list):
            return part
        if (file_id := wire_file_id(raw_part)) is not None:
            part.file_id = file_id
        elif parsed.inline_data is not None:
            part.inline_data = parsed.inline_data
            # wire inlineData 槽位 5 的文件名（2026-11 真机抓包形态），
            # 回读保真：decode→encode 往返不丢失。
            raw_inline = (
                raw_part[WIRE_PART_INLINE_DATA_INDEX]
                if len(raw_part) > WIRE_PART_INLINE_DATA_INDEX
                else None
            )
            if (
                isinstance(raw_inline, list)
                and len(raw_inline) > 5
                and isinstance(raw_inline[5], str)
            ):
                part.inline_filename = raw_inline[5]
        elif parsed.function_call is not None:
            raw = parsed.function_call.get("raw")
            if isinstance(raw, list):
                name = raw[0] if raw and isinstance(raw[0], str) else "unknown"
                args = raw[1] if len(raw) > 1 else {}
                part.function_call = (
                    (name, args, raw[2])
                    if len(raw) > 2 and isinstance(raw[2], str)
                    else (name, args)
                )
        elif parsed.function_response is not None:
            raw = parsed.function_response.get("raw")
            if isinstance(raw, list):
                name = raw[0] if raw and isinstance(raw[0], str) else "unknown"
                response = raw[1] if len(raw) > 1 else {}
                part.function_response = (
                    (name, response, raw[2])
                    if len(raw) > 2 and isinstance(raw[2], str)
                    else (name, response)
                )

        # executable_code / code_execution_result 必须独立判定：上游一条 part 通常
        # 同时带代码与其执行结果（下标 8 与 9），用 elif 串联会只保留其中一个，
        # 导致 decode→encode 静默丢掉另一半。字符串形态也要保留——响应里
        # 上游常直接给裸字符串而非请求侧的 [lang, code] 列表。
        code_part_handled = part.file_id is not None or part.function_call is not None
        code_part_handled = code_part_handled or part.function_response is not None
        if not code_part_handled and part.inline_data is None:
            if isinstance(parsed.executable_code, str) and parsed.executable_code:
                part.executable_code = ("PYTHON", parsed.executable_code)
            elif (
                isinstance(parsed.executable_code, list)
                and len(parsed.executable_code) > 1
            ):
                raw_lang = parsed.executable_code[0]
                # 上游用整数语言码（1 = PYTHON）；解码成稳定语义名，避免
                # decode→encode→decode 时语言标签在 "1" / "PYTHON" 之间抖动。
                lang_str = "PYTHON" if raw_lang == 1 else str(raw_lang)
                part.executable_code = (
                    lang_str,
                    str(parsed.executable_code[1]),
                )
                if len(parsed.executable_code) > 2 and isinstance(
                    record_id := parsed.executable_code[2], str
                ):
                    part.executable_code_id = record_id or None
            result = parsed.code_execution_result
            if isinstance(result, str) and result:
                part.code_execution_result = ("OUTCOME_OK", result)
            elif isinstance(result, list) and result:
                status = status_only_code_outcome(result)
                if status is not None:
                    part.code_execution_result = (status, None)
                elif len(result) > 1:
                    raw_outcome = result[0]
                    outcome_str = (
                        CODE_RESULT_OUTCOMES.get(raw_outcome, str(raw_outcome))
                        if isinstance(raw_outcome, int)
                        else str(raw_outcome)
                    )
                    part.code_execution_result = (outcome_str, str(result[1]))
                if len(result) > 2 and isinstance(record_id := result[2], str):
                    part.code_execution_result_id = record_id or None
                if status is not None and len(result) == 2:
                    # A padded [status, null] is re-encoded as [status].
                    part.thought_signature = None

        # Text and structural payloads occupy independent slots. Preserve the
        # absence of a text slot as well as an explicitly empty signature part.
        if len(raw_part) > PartIndex.TEXT and isinstance(raw_part[PartIndex.TEXT], str):
            part.text = parsed.text
        return part

    def _decode_system_instruction(self, raw_instruction) -> AistudioContent | None:
        if not raw_instruction or not isinstance(raw_instruction, list):
            return None
        if len(raw_instruction) >= 2 and isinstance(raw_instruction[1], str):
            decoded = self._decode_contents([raw_instruction])
            return decoded[0] if decoded else None
        parts = [
            self.decode_part(raw_part)
            for raw_part in raw_instruction
            if isinstance(raw_part, list)
        ]
        if not parts:
            return None
        return AistudioContent(role="user", parts=parts)

    def _ensure_len(self, body: list, size: int):
        while len(body) < size:
            body.append(None)


_codec = AistudioWireCodec()


def encode_request_body(
    *,
    model: str = DEFAULT_TEXT_MODEL,
    snapshot: str | None = None,
    prompt: str | None = None,
    contents: list[AistudioContent] | None = None,
    system_instruction: str | None = None,
    system_instruction_content: AistudioContent | None = None,
    tools: list[list] | None = None,
    tool_config: list[object] | None = None,
    safety_settings: list[list] | None = None,
    images: list[tuple[str, str]] | None = None,
    temperature: float | None = None,
    top_p: float | None = None,
    top_k: int | None = None,
    max_tokens: int | None = None,
    generation_config_overrides: dict | None = None,
    session_token: str | None = None,
) -> str:
    """构造并编码请求体；``session_token``（槽 11）在唯一一次 ``json.dumps``
    前写入——此前 encode 后再用 attach_session_token 整体 loads/dumps 一遍，
    多模态请求体（MB 级 base64）每请求多付两次全量序列化开销。
    """
    request = _codec.build_request(
        model=model,
        snapshot=snapshot,
        prompt=prompt,
        contents=contents,
        system_instruction=system_instruction,
        system_instruction_content=system_instruction_content,
        tools=tools,
        tool_config=tool_config,
        safety_settings=safety_settings,
        images=images,
        temperature=temperature,
        top_p=top_p,
        top_k=top_k,
        max_tokens=max_tokens,
        generation_config_overrides=generation_config_overrides,
        session_token=session_token,
    )
    return _codec.encode(request)
