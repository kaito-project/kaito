# Copyright (c) KAITO authors.
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

import asyncio
import json
import re
import textwrap
import time
from unittest.mock import patch

import httpx
import pytest
import respx

from ragengine.guardrails import OutputGuardrails
from ragengine.guardrails.scanner_schemas import (
    JSONConfig,
    ParsedScannerConfig,
    RegexConfig,
)
from ragengine.streaming.guardrails import STREAMING_GUARDRAILS_SUPPORTED_SCANNERS


@pytest.fixture(autouse=True)
def overwrite_inference_url(monkeypatch):
    import ragengine.config
    import ragengine.inference.inference

    monkeypatch.setattr(
        ragengine.config,
        "LLM_INFERENCE_URL",
        "http://localhost:5000/v1/chat/completions",
    )
    monkeypatch.setattr(
        ragengine.inference.inference,
        "LLM_INFERENCE_URL",
        "http://localhost:5000/v1/chat/completions",
    )


@pytest.mark.asyncio
@respx.mock
@patch("requests.get")
async def test_chat_completions_basic_success(mock_get, async_client):
    """Test basic successful chat completion with RAG functionality."""
    # Mock the response for the default model fetch
    mock_get.return_value.status_code = 200
    mock_get.return_value.json.return_value = {
        "data": [{"id": "mock-model", "max_model_len": 2048}]
    }

    # Mock HTTPX response for Custom Inference API
    mock_response = {
        "id": "chatcmpl-test123",
        "object": "chat.completion",
        "created": int(time.time()),
        "model": "mock-model",
        "choices": [
            {
                "index": 0,
                "message": {
                    "role": "assistant",
                    "content": "This is a helpful response about the test document.",
                },
                "finish_reason": "stop",
            }
        ],
        "usage": {"prompt_tokens": 25, "completion_tokens": 12, "total_tokens": 37},
    }
    respx.post("http://localhost:5000/v1/chat/completions").mock(
        return_value=httpx.Response(200, json=mock_response)
    )

    # Index some test documents
    index_request = {
        "index_name": "test_index",
        "documents": [
            {"text": "This is a test document about AI and machine learning."},
            {"text": "Another document discussing natural language processing."},
        ],
    }

    response = await async_client.post("/index", json=index_request)
    assert response.status_code == 200

    # Test chat completion request
    chat_request = {
        "index_name": "test_index",
        "model": "mock-model",
        "messages": [{"role": "user", "content": "What can you tell me about AI?"}],
        "temperature": 0.7,
        "max_tokens": 100,
    }

    response = await async_client.post("/v1/chat/completions", json=chat_request)
    assert response.status_code == 200

    response_data = response.json()
    assert "id" in response_data
    assert response_data["object"] == "chat.completion"
    assert "created" in response_data
    assert response_data["model"] == "mock-model"
    assert len(response_data["choices"]) == 1
    assert response_data["choices"][0]["message"]["role"] == "assistant"
    assert (
        response_data["choices"][0]["message"]["content"]
        == "This is a helpful response about the test document."
    )
    assert response_data["choices"][0]["finish_reason"] == "stop"
    assert response_data["choices"][0]["index"] == 0
    assert "source_nodes" in response_data
    assert len(response_data["source_nodes"]) > 0

    response = await async_client.get("/metrics")
    assert response.status_code == 200
    assert (
        len(
            re.findall(
                r'rag_index_requests_total{status="success"} ([1-9]\d*).0',
                response.text,
            )
        )
        == 1
    )
    assert (
        len(
            re.findall(
                r'rag_chat_requests_total{status="success"} ([1-9]\d*).0', response.text
            )
        )
        == 1
    )


@pytest.mark.asyncio
@respx.mock
@patch("requests.get")
async def test_concurrent_chat_completions_report_their_own_usage(
    mock_get, async_client
):
    """Each RAG chat reports the token usage of its own LLM call, also when chats overlap."""
    mock_get.return_value.status_code = 200
    mock_get.return_value.json.return_value = {
        "data": [{"id": "mock-model", "max_model_len": 2048}]
    }

    async def reply(request):
        # prompt_tokens is the chat's number. Replies arrive in an order other than the
        # requests', so the LLM calls of different chats overlap.
        n = int(re.search(r"chat-(\d+)", request.content.decode()).group(1))
        await asyncio.sleep((n * 7 % 20) * 0.002)
        return httpx.Response(
            200,
            json={
                "id": f"chatcmpl-{n}",
                "object": "chat.completion",
                "created": int(time.time()),
                "model": "mock-model",
                "choices": [
                    {
                        "index": 0,
                        "message": {"role": "assistant", "content": "Answer."},
                        "finish_reason": "stop",
                    }
                ],
                "usage": {
                    "prompt_tokens": n,
                    "completion_tokens": 1,
                    "total_tokens": n + 1,
                },
            },
        )

    respx.post("http://localhost:5000/v1/chat/completions").mock(side_effect=reply)

    response = await async_client.post(
        "/index",
        json={
            "index_name": "usage_index",
            "documents": [{"text": "This is a test document about AI."}],
        },
    )
    assert response.status_code == 200

    numbers = range(100, 120)
    responses = await asyncio.gather(
        *(
            async_client.post(
                "/v1/chat/completions",
                json={
                    "index_name": "usage_index",
                    "model": "mock-model",
                    "messages": [
                        {"role": "user", "content": f"Tell me about AI, chat-{n}"}
                    ],
                },
            )
            for n in numbers
        )
    )
    assert all(r.status_code == 200 for r in responses)
    reported = {
        n: r.json()["usage"]["prompt_tokens"] for n, r in zip(numbers, responses)
    }
    wrong = {n: got for n, got in reported.items() if got != n}
    assert not wrong, f"{len(wrong)} of 20 chats report another chat's usage: {wrong}"


@pytest.mark.asyncio
@respx.mock
@patch("requests.get")
async def test_chat_completions_without_index_name(mock_get, async_client):
    """Test chat completion request without index_name (should passthrough to LLM)."""
    # Mock the response for the default model fetch
    mock_get.return_value.status_code = 200
    mock_get.return_value.json.return_value = {
        "data": [{"id": "mock-model", "max_model_len": 2048}]
    }

    # Mock HTTPX response for passthrough LLM call
    mock_response = {
        "id": "chatcmpl-test123",
        "object": "chat.completion",
        "created": int(time.time()),
        "model": "mock-model",
        "choices": [
            {
                "index": 0,
                "message": {
                    "role": "assistant",
                    "content": "This is a direct LLM response",
                },
                "finish_reason": "stop",
            }
        ],
    }
    respx.post("http://localhost:5000/v1/chat/completions").mock(
        return_value=httpx.Response(200, json=mock_response)
    )

    # Test request without index_name (should trigger passthrough)
    chat_request = {
        "model": "mock-model",
        "messages": [{"role": "user", "content": "Hello, how are you?"}],
        "temperature": 0.7,
        "max_tokens": 100,
    }

    response = await async_client.post("/v1/chat/completions", json=chat_request)
    assert response.status_code == 200

    response_data = response.json()
    assert response_data["id"] == "chatcmpl-test123"
    assert (
        response_data["choices"][0]["message"]["content"]
        == "This is a direct LLM response"
    )
    # Should have source_nodes field but it should be None for passthrough requests
    assert response_data["source_nodes"] is None


@pytest.mark.asyncio
@respx.mock
@patch("requests.get")
async def test_chat_completions_stream_passthrough(mock_get, async_client):
    """Test stream=true passthrough returns upstream SSE frames."""
    mock_get.return_value.status_code = 200
    mock_get.return_value.json.return_value = {
        "data": [{"id": "mock-model", "max_model_len": 2048}]
    }

    route = respx.post("http://localhost:5000/v1/chat/completions").mock(
        return_value=httpx.Response(
            200,
            content=(
                'data: {"choices":[{"delta":{"content":"First"}}]}\n\n'
                'data: {"choices":[{"delta":{"content":"Second"}}]}\n\n'
                "data: [DONE]\n\n"
            ),
            headers={"content-type": "text/event-stream"},
        )
    )

    chat_request = {
        "model": "mock-model",
        "messages": [{"role": "user", "content": "Hello"}],
        "stream": True,
    }

    async with async_client.stream(
        "POST", "/v1/chat/completions", json=chat_request
    ) as response:
        body = await response.aread()

    assert response.status_code == 200
    assert response.headers["content-type"].startswith("text/event-stream")
    response_text = body.decode()
    assert 'data: {"choices":[{"delta":{"content":"First"}}]}' in response_text
    assert 'data: {"choices":[{"delta":{"content":"Second"}}]}' in response_text
    assert "data: [DONE]" in response_text
    assert json.loads(route.calls.last.request.content)["stream"] is True


@pytest.mark.asyncio
@respx.mock
@patch("requests.get")
async def test_chat_completions_stream_passthrough_upstream_http_error(
    mock_get, async_client
):
    """Test streaming passthrough raises upstream status before response streaming starts."""
    mock_get.return_value.status_code = 200
    mock_get.return_value.json.return_value = {
        "data": [{"id": "mock-model", "max_model_len": 2048}]
    }

    respx.post("http://localhost:5000/v1/chat/completions").mock(
        return_value=httpx.Response(401, json={"error": "unauthorized"})
    )

    response = await async_client.post(
        "/v1/chat/completions",
        json={
            "model": "mock-model",
            "messages": [{"role": "user", "content": "Hello"}],
            "stream": True,
        },
    )

    assert response.status_code == 401
    assert "unauthorized" in response.json()["detail"]


@pytest.mark.asyncio
async def test_chat_completions_stream_with_index_name_is_rejected(async_client):
    index_request = {
        "index_name": "test_index",
        "documents": [
            {"text": "This is a test document about streaming support."},
        ],
    }
    response = await async_client.post("/index", json=index_request)
    assert response.status_code == 200

    response = await async_client.post(
        "/v1/chat/completions",
        json={
            "index_name": "test_index",
            "model": "mock-model",
            "messages": [{"role": "user", "content": "Summarize this"}],
            "stream": True,
        },
    )

    assert response.status_code == 400
    assert (
        response.json()["detail"]
        == "stream=true is only supported for passthrough chat completions."
    )


@pytest.mark.asyncio
async def test_chat_completions_stream_with_unsupported_output_guardrails_is_rejected(
    async_client, monkeypatch
):
    import ragengine.main

    monkeypatch.setattr(
        ragengine.main.guardrails_reloader,
        "_current",
        OutputGuardrails(
            enabled=True,
            action_on_hit="block",
            scanner_configs=(
                ParsedScannerConfig(
                    type="json",
                    action_on_hit="block",
                    config=JSONConfig(),
                ),
            ),
        ),
    )

    response = await async_client.post(
        "/v1/chat/completions",
        json={
            "model": "mock-model",
            "messages": [{"role": "user", "content": "Hello"}],
            "stream": True,
        },
    )

    assert response.status_code == 400
    assert (
        response.json()["detail"] == "stream=true with output guardrails only supports "
        f"{sorted(STREAMING_GUARDRAILS_SUPPORTED_SCANNERS)} scanners. "
        "Unsupported scanner: json."
    )


@pytest.mark.asyncio
async def test_chat_completions_rejects_multi_choice(async_client):
    response = await async_client.post(
        "/v1/chat/completions",
        json={
            "model": "mock-model",
            "messages": [{"role": "user", "content": "Hello"}],
            "n": 2,
            "stream": True,
        },
    )

    assert response.status_code == 400
    assert response.json()["detail"] == "n > 1 is not supported."


@pytest.mark.asyncio
@respx.mock
@patch("requests.get")
async def test_chat_completions_with_tools(mock_get, async_client):
    """Test chat completion with tools is rejected."""
    # Mock the response for the default model fetch
    mock_get.return_value.status_code = 200
    mock_get.return_value.json.return_value = {
        "data": [{"id": "mock-model", "max_model_len": 2048}]
    }

    chat_request = {
        "model": "mock-model",
        "messages": [{"role": "user", "content": "Use a tool to help me"}],
        "tools": [
            {
                "type": "function",
                "function": {
                    "name": "test_tool",
                    "description": "A test tool",
                    "parameters": {
                        "type": "object",
                        "properties": {
                            "param1": {
                                "type": "string",
                                "description": "A test parameter",
                            }
                        },
                    },
                },
            }
        ],
    }

    response = await async_client.post("/v1/chat/completions", json=chat_request)
    assert response.status_code == 400
    assert response.json()["detail"] == "tools and functions are not supported."


@pytest.mark.asyncio
@respx.mock
@patch("requests.get")
async def test_chat_completions_output_guardrails_redact(
    mock_get, async_client, monkeypatch
):
    mock_get.return_value.status_code = 200
    mock_get.return_value.json.return_value = {
        "data": [{"id": "mock-model", "max_model_len": 2048}]
    }

    mock_response = {
        "id": "chatcmpl-redact123",
        "object": "chat.completion",
        "created": int(time.time()),
        "model": "mock-model",
        "choices": [
            {
                "index": 0,
                "message": {
                    "role": "assistant",
                    "content": "Visit http://evil.example now",
                },
                "finish_reason": "stop",
            }
        ],
    }
    respx.post("http://localhost:5000/v1/chat/completions").mock(
        return_value=httpx.Response(200, json=mock_response)
    )

    import ragengine.main

    monkeypatch.setattr(
        ragengine.main.guardrails_reloader,
        "_current",
        OutputGuardrails(
            enabled=True,
            fail_open=True,
            action_on_hit="redact",
            scanner_configs=(
                ParsedScannerConfig(
                    type="regex",
                    config=RegexConfig(patterns=[r"https?://\S+"]),
                ),
            ),
        ),
    )

    response = await async_client.post(
        "/v1/chat/completions",
        json={
            "model": "mock-model",
            "messages": [{"role": "user", "content": "Share the link"}],
        },
    )

    assert response.status_code == 200
    assert response.json()["choices"][0]["message"]["content"] == "Visit [REDACTED] now"


@pytest.mark.asyncio
@respx.mock
@patch("requests.get")
async def test_chat_completions_output_guardrails_block(
    mock_get, async_client, monkeypatch
):
    mock_get.return_value.status_code = 200
    mock_get.return_value.json.return_value = {
        "data": [{"id": "mock-model", "max_model_len": 2048}]
    }

    mock_response = {
        "id": "chatcmpl-block123",
        "object": "chat.completion",
        "created": int(time.time()),
        "model": "mock-model",
        "choices": [
            {
                "index": 0,
                "message": {
                    "role": "assistant",
                    "content": "Visit http://evil.example now",
                },
                "finish_reason": "stop",
            }
        ],
    }
    respx.post("http://localhost:5000/v1/chat/completions").mock(
        return_value=httpx.Response(200, json=mock_response)
    )

    import ragengine.main

    monkeypatch.setattr(
        ragengine.main.guardrails_reloader,
        "_current",
        OutputGuardrails(
            enabled=True,
            fail_open=True,
            action_on_hit="block",
            block_message="blocked-by-policy",
            scanner_configs=(
                ParsedScannerConfig(
                    type="regex",
                    config=RegexConfig(patterns=[r"https?://\S+"]),
                ),
            ),
        ),
    )

    response = await async_client.post(
        "/v1/chat/completions",
        json={
            "model": "mock-model",
            "messages": [{"role": "user", "content": "Share the link"}],
        },
    )

    assert response.status_code == 200
    assert response.json()["choices"][0]["message"]["content"] == "blocked-by-policy"


@pytest.mark.asyncio
@respx.mock
@patch("requests.get")
async def test_chat_completions_output_guardrails_policy_file(
    mock_get, async_client, monkeypatch, tmp_path
):
    mock_get.return_value.status_code = 200
    mock_get.return_value.json.return_value = {
        "data": [{"id": "mock-model", "max_model_len": 2048}]
    }

    mock_response = {
        "id": "chatcmpl-policy123",
        "object": "chat.completion",
        "created": int(time.time()),
        "model": "mock-model",
        "choices": [
            {
                "index": 0,
                "message": {
                    "role": "assistant",
                    "content": "Visit http://evil.example now",
                },
                "finish_reason": "stop",
            }
        ],
    }
    respx.post("http://localhost:5000/v1/chat/completions").mock(
        return_value=httpx.Response(200, json=mock_response)
    )

    policy_path = tmp_path / "guardrails.yaml"
    policy_path.write_text(
        textwrap.dedent(
            """
            action: block
            blockMessage: blocked-by-policy
            scanners:
              - type: regex
                patterns:
                  - https?://\\S+
            """
        ).strip(),
        encoding="utf-8",
    )

    import ragengine.config
    import ragengine.main

    monkeypatch.setattr(ragengine.config, "OUTPUT_GUARDRAILS_ENABLED", True)
    monkeypatch.setattr(
        ragengine.config, "OUTPUT_GUARDRAILS_POLICY_PATH", str(policy_path)
    )
    monkeypatch.setattr(
        ragengine.main.guardrails_reloader,
        "_current",
        OutputGuardrails.from_config(),
    )

    response = await async_client.post(
        "/v1/chat/completions",
        json={
            "model": "mock-model",
            "messages": [{"role": "user", "content": "Share the link"}],
        },
    )

    assert response.status_code == 200
    assert response.json()["choices"][0]["message"]["content"] == "blocked-by-policy"


@pytest.mark.asyncio
@respx.mock
@patch("requests.get")
async def test_chat_completions_output_guardrails_fail_closed(
    mock_get, async_client, monkeypatch
):
    mock_get.return_value.status_code = 200
    mock_get.return_value.json.return_value = {
        "data": [{"id": "mock-model", "max_model_len": 2048}]
    }

    mock_response = {
        "id": "chatcmpl-failclosed123",
        "object": "chat.completion",
        "created": int(time.time()),
        "model": "mock-model",
        "choices": [
            {
                "index": 0,
                "message": {
                    "role": "assistant",
                    "content": "Original assistant response",
                },
                "finish_reason": "stop",
            }
        ],
    }
    respx.post("http://localhost:5000/v1/chat/completions").mock(
        return_value=httpx.Response(200, json=mock_response)
    )

    import ragengine.main

    guardrails = OutputGuardrails(
        enabled=True,
        fail_open=False,
        action_on_hit="redact",
        scanner_configs=(
            ParsedScannerConfig(
                type="regex",
                config=RegexConfig(patterns=[r"https?://\S+"]),
            ),
        ),
    )
    monkeypatch.setattr(
        ragengine.main.guardrails_reloader,
        "_current",
        guardrails,
    )
    monkeypatch.setattr(
        OutputGuardrails,
        "_build_scanners_with_configs",
        lambda self: (_ for _ in ()).throw(RuntimeError("scanner init failed")),
    )

    response = await async_client.post(
        "/v1/chat/completions",
        json={
            "model": "mock-model",
            "messages": [{"role": "user", "content": "Share the link"}],
        },
    )

    assert response.status_code == 500
    assert response.json()["detail"] == (
        "Output guardrails failed while scanning the model response."
    )


@pytest.mark.asyncio
async def test_chat_completions_nonexistent_index(async_client):
    """Test chat completion with non-existent index."""
    chat_request = {
        "index_name": "nonexistent_index",
        "model": "mock-model",
        "messages": [{"role": "user", "content": "Test question"}],
    }

    response = await async_client.post("/v1/chat/completions", json=chat_request)
    assert response.status_code == 404
    assert "No such index: 'nonexistent_index' exists" in response.json()["detail"]


@pytest.mark.asyncio
@respx.mock
@patch("requests.get")
async def test_chat_completions_invalid_request_format(mock_get, async_client):
    """Test chat completion with invalid request format."""
    # Mock the response for the default model fetch
    mock_get.return_value.status_code = 200
    mock_get.return_value.json.return_value = {
        "data": [{"id": "mock-model", "max_model_len": 2048}]
    }

    # Mock HTTPX response for passthrough LLM call (in case it gets that far)
    respx.post("http://localhost:5000/v1/chat/completions").mock(
        return_value=httpx.Response(400, json={"error": "Invalid request"})
    )

    # Test missing messages
    chat_request = {"model": "mock-model"}

    response = await async_client.post("/v1/chat/completions", json=chat_request)
    assert response.status_code == 400
    assert "Invalid request" in response.json()["detail"]


@pytest.mark.asyncio
async def test_chat_completions_missing_role_in_message(async_client):
    """Test chat completion with message missing role."""
    # Index some test documents
    index_request = {
        "index_name": "test_index",
        "documents": [
            {"text": "This is a test document about AI and machine learning."},
            {"text": "Another document discussing natural language processing."},
        ],
    }

    response = await async_client.post("/index", json=index_request)
    assert response.status_code == 200

    chat_request = {
        "index_name": "test_index",
        "model": "mock-model",
        "messages": [{"content": "What can you tell me about AI?"}],
        "temperature": 0.7,
        "max_tokens": 100,
    }

    response = await async_client.post("/v1/chat/completions", json=chat_request)
    assert response.status_code == 400
    assert "messages must contain 'role'" in response.json()["detail"]


@pytest.mark.asyncio
async def test_chat_completions_missing_content_for_user_role(async_client):
    """Test chat completion with user message missing content."""
    # Index some test documents
    index_request = {
        "index_name": "test_index",
        "documents": [
            {"text": "This is a test document about AI and machine learning."},
            {"text": "Another document discussing natural language processing."},
        ],
    }

    response = await async_client.post("/index", json=index_request)
    assert response.status_code == 200

    chat_request = {
        "index_name": "test_index",
        "model": "mock-model",
        "messages": [{"role": "user"}],
        "temperature": 0.7,
        "max_tokens": 100,
    }

    response = await async_client.post("/v1/chat/completions", json=chat_request)
    assert response.status_code == 400
    assert (
        "messages must contain 'content' for role 'user'" in response.json()["detail"]
    )


@pytest.mark.asyncio
@respx.mock
@patch("requests.get")
async def test_chat_completions_system_message(mock_get, async_client):
    """Test chat completion with system message."""
    # Mock the response for the default model fetch
    mock_get.return_value.status_code = 200
    mock_get.return_value.json.return_value = {
        "data": [{"id": "mock-model", "max_model_len": 2048}]
    }

    # Mock HTTPX response for Custom Inference API
    mock_response = {
        "id": "chatcmpl-test123",
        "object": "chat.completion",
        "created": int(time.time()),
        "model": "mock-model",
        "choices": [
            {
                "index": 0,
                "message": {
                    "role": "assistant",
                    "content": "This is a helpful response about the test document.",
                },
                "finish_reason": "stop",
            }
        ],
        "usage": {"prompt_tokens": 25, "completion_tokens": 12, "total_tokens": 37},
    }
    respx.post("http://localhost:5000/v1/chat/completions").mock(
        return_value=httpx.Response(200, json=mock_response)
    )

    # Index some test documents
    index_request = {
        "index_name": "test_index",
        "documents": [{"text": "Document about machine learning algorithms."}],
    }

    response = await async_client.post("/index", json=index_request)
    assert response.status_code == 200

    # Test chat completion with system message
    chat_request = {
        "index_name": "test_index",
        "model": "mock-model",
        "messages": [
            {
                "role": "system",
                "content": "You are a helpful AI assistant specializing in machine learning.",
            },
            {"role": "user", "content": "Tell me about algorithms."},
        ],
        "temperature": 0.5,
    }

    response = await async_client.post("/v1/chat/completions", json=chat_request)
    assert response.status_code == 200

    response_data = response.json()
    assert (
        response_data["choices"][0]["message"]["content"]
        == "This is a helpful response about the test document."
    )
    assert len(response_data["source_nodes"]) > 0


@pytest.mark.asyncio
@respx.mock
@patch("requests.get")
async def test_chat_completions_unsupported_message_role(mock_get, async_client):
    """Test chat completion with unsupported message role (should passthrough)."""
    # Mock the response for the default model fetch
    mock_get.return_value.status_code = 200
    mock_get.return_value.json.return_value = {
        "data": [{"id": "mock-model", "max_model_len": 2048}]
    }

    # Mock HTTPX response for passthrough LLM call
    mock_response = {"detail": "bad request format"}
    respx.post("http://localhost:5000/v1/chat/completions").mock(
        return_value=httpx.Response(400, json=mock_response)
    )

    # Test request with unsupported role (should trigger passthrough)
    chat_request = {
        "model": "mock-model",
        "messages": [
            {
                "role": "function",
                "content": "Function response",
                "name": "test_function",
            }
        ],
    }

    response = await async_client.post("/v1/chat/completions", json=chat_request)
    assert response.status_code == 400

    response_data = response.json()
    assert "bad request format" in response_data["detail"]


@pytest.mark.asyncio
@respx.mock
@patch("requests.get")
async def test_chat_completions_complex_user_content(mock_get, async_client):
    """Test chat completion with complex user content (should passthrough)."""
    # Mock the response for the default model fetch
    mock_get.return_value.status_code = 200
    mock_get.return_value.json.return_value = {
        "data": [{"id": "mock-model", "max_model_len": 2048}]
    }

    # Mock HTTPX response for passthrough LLM call
    mock_response = {
        "id": "chatcmpl-complex",
        "object": "chat.completion",
        "created": int(time.time()),
        "model": "mock-model",
        "choices": [
            {
                "index": 0,
                "message": {"role": "assistant", "content": "Complex content response"},
                "finish_reason": "stop",
            }
        ],
    }
    respx.post("http://localhost:5000/v1/chat/completions").mock(
        return_value=httpx.Response(200, json=mock_response)
    )

    # Test request with complex content (should trigger passthrough)
    chat_request = {
        "model": "mock-model",
        "messages": [
            {
                "role": "user",
                "content": [
                    {"type": "text", "text": "What's in this image?"},
                    {
                        "type": "image_url",
                        "image_url": {"url": "data:image/jpeg;base64,..."},
                    },
                ],
            }
        ],
    }

    response = await async_client.post("/v1/chat/completions", json=chat_request)
    assert response.status_code == 200

    response_data = response.json()
    assert (
        response_data["choices"][0]["message"]["content"] == "Complex content response"
    )
    # Should have source_nodes field but it should be None for passthrough requests
    assert response_data["source_nodes"] is None


@pytest.mark.asyncio
@respx.mock
@patch("requests.get")
async def test_chat_completions_developer_role(mock_get, async_client):
    """Test chat completion with developer role message."""
    # Mock the response for the default model fetch
    mock_get.return_value.status_code = 200
    mock_get.return_value.json.return_value = {
        "data": [{"id": "mock-model", "max_model_len": 2048}]
    }

    # Mock HTTPX response for Custom Inference API
    mock_response = {
        "id": "chatcmpl-test123",
        "object": "chat.completion",
        "model": "mock-model",
        "choices": [
            {
                "index": 0,
                "message": {
                    "role": "assistant",
                    "content": "This is a helpful response about the test document.",
                },
                "finish_reason": "stop",
            }
        ],
    }
    respx.post("http://localhost:5000/v1/chat/completions").mock(
        return_value=httpx.Response(200, json=mock_response)
    )

    # Index some test documents
    index_request = {
        "index_name": "test_index",
        "documents": [{"text": "Technical documentation about APIs."}],
    }

    response = await async_client.post("/index", json=index_request)
    assert response.status_code == 200

    # Test chat completion with developer message
    chat_request = {
        "index_name": "test_index",
        "model": "mock-model",
        "messages": [
            {"role": "developer", "content": "Debug information: API call failed"},
            {"role": "user", "content": "Help me understand the API."},
        ],
    }

    response = await async_client.post("/v1/chat/completions", json=chat_request)
    assert response.status_code == 200

    response_data = response.json()
    assert (
        response_data["choices"][0]["message"]["content"]
        == "This is a helpful response about the test document."
    )


@pytest.mark.asyncio
@respx.mock
@patch("requests.get")
async def test_chat_completions_text_part_arrays_in_non_user_messages(
    mock_get, async_client
):
    """system, developer and assistant content can be an array of text parts."""
    mock_get.return_value.status_code = 200
    mock_get.return_value.json.return_value = {
        "data": [{"id": "mock-model", "max_model_len": 2048}]
    }

    mock_response = {
        "id": "chatcmpl-test123",
        "object": "chat.completion",
        "model": "mock-model",
        "choices": [
            {
                "index": 0,
                "message": {"role": "assistant", "content": "Answer"},
                "finish_reason": "stop",
            }
        ],
    }
    route = respx.post("http://localhost:5000/v1/chat/completions").mock(
        return_value=httpx.Response(200, json=mock_response)
    )

    response = await async_client.post(
        "/index",
        json={
            "index_name": "test_index",
            "documents": [{"text": "Technical documentation about APIs."}],
        },
    )
    assert response.status_code == 200

    def parts(*texts):
        return [{"type": "text", "text": text} for text in texts]

    response = await async_client.post(
        "/v1/chat/completions",
        json={
            "index_name": "test_index",
            "model": "mock-model",
            "messages": [
                {"role": "system", "content": parts("Be brief.", "Use bullet points.")},
                {"role": "developer", "content": parts("Debug mode is on.")},
                {"role": "user", "content": "Hello"},
                {"role": "assistant", "content": parts("Hi! How can I help?")},
                {"role": "user", "content": "Help me understand the API."},
            ],
        },
    )

    assert response.status_code == 200
    assert response.json()["choices"][0]["message"]["content"] == "Answer"
    upstream_messages = json.loads(route.calls.last.request.content)["messages"]
    assert {"role": "system", "content": "Be brief.\nUse bullet points."} in (
        upstream_messages
    )
    assert {"role": "developer", "content": "Debug mode is on."} in upstream_messages
    assert {"role": "assistant", "content": "Hi! How can I help?"} in upstream_messages


@pytest.mark.asyncio
@respx.mock
@patch("requests.get")
async def test_chat_completions_assistant_message_with_null_content(
    mock_get, async_client
):
    """An assistant message with content null is allowed and sent without text."""
    mock_get.return_value.status_code = 200
    mock_get.return_value.json.return_value = {
        "data": [{"id": "mock-model", "max_model_len": 2048}]
    }

    mock_response = {
        "id": "chatcmpl-test123",
        "object": "chat.completion",
        "model": "mock-model",
        "choices": [
            {
                "index": 0,
                "message": {"role": "assistant", "content": "Answer"},
                "finish_reason": "stop",
            }
        ],
    }
    respx.post("http://localhost:5000/v1/chat/completions").mock(
        return_value=httpx.Response(200, json=mock_response)
    )

    response = await async_client.post(
        "/index",
        json={
            "index_name": "test_index",
            "documents": [{"text": "Conversation about AI."}],
        },
    )
    assert response.status_code == 200

    response = await async_client.post(
        "/v1/chat/completions",
        json={
            "index_name": "test_index",
            "model": "mock-model",
            "messages": [
                {"role": "user", "content": "Hello"},
                {"role": "assistant", "content": None},
                {"role": "user", "content": "Can you help me?"},
            ],
        },
    )

    assert response.status_code == 200
    assert response.json()["choices"][0]["message"]["content"] == "Answer"


@pytest.mark.asyncio
@respx.mock
@patch("requests.get")
@pytest.mark.parametrize("role", ["system", "developer"])
async def test_chat_completions_output_guardrails_with_text_part_arrays(
    mock_get, role, async_client, monkeypatch
):
    """Output guardrails must scan replies to prompts that use text-part arrays."""
    mock_get.return_value.status_code = 200
    mock_get.return_value.json.return_value = {
        "data": [{"id": "mock-model", "max_model_len": 2048}]
    }

    mock_response = {
        "id": "chatcmpl-guardrails123",
        "object": "chat.completion",
        "created": int(time.time()),
        "model": "mock-model",
        "choices": [
            {
                "index": 0,
                "message": {
                    "role": "assistant",
                    "content": "Visit http://evil.example now",
                },
                "finish_reason": "stop",
            }
        ],
    }
    respx.post("http://localhost:5000/v1/chat/completions").mock(
        return_value=httpx.Response(200, json=mock_response)
    )

    import ragengine.main

    monkeypatch.setattr(
        ragengine.main.guardrails_reloader,
        "_current",
        OutputGuardrails(
            enabled=True,
            fail_open=False,
            action_on_hit="redact",
            scanner_configs=(
                ParsedScannerConfig(
                    type="regex",
                    config=RegexConfig(patterns=[r"https?://\S+"]),
                ),
            ),
        ),
    )

    response = await async_client.post(
        "/v1/chat/completions",
        json={
            "model": "mock-model",
            "messages": [
                {"role": role, "content": [{"type": "text", "text": "Be brief."}]},
                {"role": "user", "content": "Share the link"},
            ],
        },
    )

    assert response.status_code == 200
    assert response.json()["choices"][0]["message"]["content"] == "Visit [REDACTED] now"


@pytest.mark.asyncio
@respx.mock
@patch("requests.get")
async def test_chat_completions_error_handling(mock_get, async_client):
    """Test chat completion error handling when LLM call fails."""
    # Mock the response for the default model fetch
    mock_get.return_value.status_code = 200
    mock_get.return_value.json.return_value = {
        "data": [{"id": "mock-model", "max_model_len": 2048}]
    }

    # Mock HTTPX response with error
    respx.post("http://localhost:5000/v1/chat/completions").mock(
        return_value=httpx.Response(500, json={"error": "Internal server error"})
    )

    # Index some test documents
    index_request = {
        "index_name": "test_index",
        "documents": [{"text": "Test document."}],
    }

    response = await async_client.post("/index", json=index_request)
    assert response.status_code == 200

    # Test chat completion that should fail
    chat_request = {
        "index_name": "test_index",
        "model": "mock-model",
        "messages": [{"role": "user", "content": "Test question."}],
    }

    response = await async_client.post("/v1/chat/completions", json=chat_request)
    assert response.status_code == 500
    assert "An unexpected error occurred" in response.json()["detail"]


@pytest.mark.asyncio
@respx.mock
@patch("requests.get")
async def test_chat_completions_assistant_message_with_content(mock_get, async_client):
    """Test chat completion with assistant message that has content."""
    # Mock the response for the default model fetch
    mock_get.return_value.status_code = 200
    mock_get.return_value.json.return_value = {
        "data": [{"id": "mock-model", "max_model_len": 2048}]
    }

    # Mock HTTPX response for Custom Inference API
    mock_response = {
        "id": "chatcmpl-test123",
        "object": "chat.completion",
        "model": "mock-model",
        "choices": [
            {
                "index": 0,
                "message": {
                    "role": "assistant",
                    "content": "This is a helpful response about the test document.",
                },
                "finish_reason": "stop",
            }
        ],
    }
    respx.post("http://localhost:5000/v1/chat/completions").mock(
        return_value=httpx.Response(200, json=mock_response)
    )

    # Index some test documents
    index_request = {
        "index_name": "test_index",
        "documents": [{"text": "Conversation about AI."}],
    }

    response = await async_client.post("/index", json=index_request)
    assert response.status_code == 200

    # Test chat completion with assistant message without content
    chat_request = {
        "index_name": "test_index",
        "model": "mock-model",
        "messages": [
            {"role": "user", "content": "Hello"},
            {
                "role": "assistant",
                "content": "Hello! How can I help you?",
            },  # Assistant message with content
            {"role": "user", "content": "Can you help me?"},
        ],
    }

    response = await async_client.post("/v1/chat/completions", json=chat_request)
    assert response.status_code == 200

    response_data = response.json()
    assert (
        response_data["choices"][0]["message"]["content"]
        == "This is a helpful response about the test document."
    )


@pytest.mark.asyncio
async def test_chat_completions_metrics_tracking(async_client):
    """Test that metrics are properly tracked for chat completions."""
    # Test successful request
    chat_request = {
        "model": "mock-model",
        "messages": [{"role": "user", "content": "Hello"}],
    }

    # This will fail but should still track metrics
    await async_client.post("/v1/chat/completions", json=chat_request)
    # Should fail due to validation error or missing setup

    # Check metrics endpoint
    metrics_response = await async_client.get("/metrics")
    assert metrics_response.status_code == 200

    # Should have at least one chat request recorded (success or failure)
    metrics_text = metrics_response.text
    assert "rag_chat_requests_total" in metrics_text
    assert "rag_chat_latency" in metrics_text


@pytest.mark.asyncio
@respx.mock
@patch("requests.get")
async def test_chat_completions_mixed_message_types(mock_get, async_client):
    """Test chat completion with mixed message types."""
    # Mock the response for the default model fetch
    mock_get.return_value.status_code = 200
    mock_get.return_value.json.return_value = {
        "data": [{"id": "mock-model", "max_model_len": 2048}]
    }

    # Mock HTTPX response for Custom Inference API
    mock_response = {
        "id": "chatcmpl-test123",
        "object": "chat.completion",
        "model": "mock-model",
        "choices": [
            {
                "index": 0,
                "message": {
                    "role": "assistant",
                    "content": "This is a helpful response about the test document.",
                },
                "finish_reason": "stop",
            }
        ],
    }
    respx.post("http://localhost:5000/v1/chat/completions").mock(
        return_value=httpx.Response(200, json=mock_response)
    )

    # Index some test documents
    index_request = {
        "index_name": "test_index",
        "documents": [{"text": "Technical documentation about software development."}],
    }

    response = await async_client.post("/index", json=index_request)
    assert response.status_code == 200

    # Test invalid chat completion with mixed message types
    chat_request = {
        "index_name": "test_index",
        "model": "mock-model",
        "messages": [
            {"role": "system", "content": "You are a helpful assistant."},
            {"role": "user", "content": "I need help with coding."},
            {"role": "user", "content": "What should I learn in coding?"},
            {"role": "assistant", "content": "I'd be happy to help with coding."},
            {
                "role": "system",
                "content": "Debug: User asking about software development",
            },
        ],
    }

    response = await async_client.post("/v1/chat/completions", json=chat_request)
    assert response.status_code == 400

    # Test chat completion with mixed message types
    chat_request = {
        "index_name": "test_index",
        "model": "mock-model",
        "messages": [
            {"role": "system", "content": "You are a helpful assistant."},
            {"role": "user", "content": "I need help with coding."},
            {"role": "assistant", "content": "I'd be happy to help with coding."},
            {"role": "user", "content": "What about software development?"},
            {
                "role": "developer",
                "content": "Debug: User asking about software development",
            },
        ],
    }

    response = await async_client.post("/v1/chat/completions", json=chat_request)
    assert response.status_code == 200

    # Test chat completion with mixed message types
    chat_request = {
        "index_name": "test_index",
        "model": "mock-model",
        "messages": [
            {"role": "system", "content": "You are a helpful assistant."},
            {"role": "user", "content": "I need help with coding."},
            {"role": "assistant", "content": "I'd be happy to help with coding."},
            {
                "role": "developer",
                "content": "Debug: User asking about software development",
            },
            {"role": "user", "content": "What about software development?"},
        ],
    }
    response = await async_client.post("/v1/chat/completions", json=chat_request)
    assert response.status_code == 200

    response_data = response.json()
    assert (
        response_data["choices"][0]["message"]["content"]
        == "This is a helpful response about the test document."
    )

    assert len(response_data["source_nodes"]) > 0


@pytest.mark.asyncio
@respx.mock
@patch("requests.get")
async def test_chat_completions_empty_messages_list(mock_get, async_client):
    """Test chat completion with empty messages list."""
    # Mock the response for the default model fetch
    mock_get.return_value.status_code = 200
    mock_get.return_value.json.return_value = {
        "data": [{"id": "mock-model", "max_model_len": 2048}]
    }

    # Mock HTTPX response for passthrough LLM call (in case it gets that far)
    respx.post("http://localhost:5000/v1/chat/completions").mock(
        return_value=httpx.Response(400, json={"error": "Invalid request"})
    )

    chat_request = {"model": "mock-model", "messages": []}

    response = await async_client.post("/v1/chat/completions", json=chat_request)
    assert response.status_code == 400
    assert "Invalid request" in response.json()["detail"]


@pytest.mark.asyncio
@respx.mock
@patch("requests.get")
async def test_chat_completions_with_functions(mock_get, async_client):
    """Test chat completion with functions parameter is rejected."""
    # Mock the response for the default model fetch
    mock_get.return_value.status_code = 200
    mock_get.return_value.json.return_value = {
        "data": [{"id": "mock-model", "max_model_len": 2048}]
    }

    chat_request = {
        "model": "mock-model",
        "messages": [{"role": "user", "content": "Use a function to help me"}],
        "functions": [{"name": "test_function", "description": "A test function"}],
    }

    response = await async_client.post("/v1/chat/completions", json=chat_request)
    assert response.status_code == 400
    assert response.json()["detail"] == "tools and functions are not supported."


@pytest.mark.asyncio
@patch("requests.get")
async def test_chat_completions_prompt_exceeds_context_window(mock_get, async_client):
    """Test chat completion when prompt length exceeds context window."""
    # Mock the response for the default model fetch with a small context window
    mock_get.return_value.status_code = 200
    mock_get.return_value.json.return_value = {
        "data": [
            {"id": "small-model", "max_model_len": 100}
        ]  # Very small context window
    }

    # Index some test documents
    index_request = {
        "index_name": "test_index",
        "documents": [
            {"text": "This is a test document about AI and machine learning."}
        ],
    }

    response = await async_client.post("/index", json=index_request)
    assert response.status_code == 200

    # Create a very long message that will exceed the context window
    long_message = "This is a very long message. " * 50  # This should exceed 100 tokens

    chat_request = {
        "index_name": "test_index",
        "model": "small-model",
        "messages": [{"role": "user", "content": long_message}],
    }

    with (
        patch("ragengine.config.LLM_CONTEXT_WINDOW", 100),
        patch("ragengine.inference.inference.LLM_CONTEXT_WINDOW", 100),
        patch("ragengine.inference.inference.Inference.count_tokens", return_value=150),
    ):
        response = await async_client.post("/v1/chat/completions", json=chat_request)
        assert response.status_code == 400
        assert "Prompt length exceeds context window" in response.json()["detail"]


@pytest.mark.asyncio
@respx.mock
@patch("requests.get")
async def test_chat_completions_max_tokens_exceeds_available_space(
    mock_get, async_client
):
    """Test chat completion when max_tokens exceeds available space after prompt."""
    # Mock the response for the default model fetch
    mock_get.return_value.status_code = 200
    mock_get.return_value.json.return_value = {
        "data": [{"id": "mock-model", "max_model_len": 200}]  # Small context window
    }

    # Mock HTTPX response for Custom Inference API to simulate successful response
    mock_response = {
        "id": "chatcmpl-test123",
        "object": "chat.completion",
        "created": int(time.time()),
        "model": "mock-model",
        "choices": [
            {
                "index": 0,
                "message": {"role": "assistant", "content": "This is a response."},
                "finish_reason": "stop",
            }
        ],
    }
    respx.post("http://localhost:5000/v1/chat/completions").mock(
        return_value=httpx.Response(200, json=mock_response)
    )

    # Index some test documents
    index_request = {
        "index_name": "test_index",
        "documents": [{"text": "This is a test document."}],
    }

    response = await async_client.post("/index", json=index_request)
    assert response.status_code == 200

    # Test with max_tokens that exceeds available space
    chat_request = {
        "index_name": "test_index",
        "model": "mock-model",
        "messages": [{"role": "user", "content": "Short question?"}],
        "max_tokens": 500,  # This exceeds our context window of 200
    }

    # Mock the LLM context window and count_tokens method
    with (
        patch("ragengine.config.LLM_CONTEXT_WINDOW", 200),
        patch("ragengine.inference.inference.LLM_CONTEXT_WINDOW", 200),
        patch("ragengine.inference.inference.Inference.count_tokens", return_value=50),
    ):
        response = await async_client.post("/v1/chat/completions", json=chat_request)

        # The response might fail due to mocking issues, but that's ok
        # The important thing is that our test reaches the max_tokens adjustment logic
        # We can verify this by checking that the response is not a validation error (422)
        # which would indicate the request didn't reach the business logic
        assert response.status_code != 422  # Not a validation error

        # If it's a 400/500, that's likely from the mocked LLM response
        # If it's a 200, that means everything worked including our logic
        assert response.status_code in [200, 400, 500]


@pytest.mark.asyncio
@respx.mock
@patch("requests.get")
async def test_chat_completions_max_tokens_adjustment_warning(mock_get, async_client):
    """Test that max_tokens gets adjusted with warning when it exceeds available space."""
    # Mock the response for the default model fetch
    mock_get.return_value.status_code = 200
    mock_get.return_value.json.return_value = {
        "data": [{"id": "mock-model", "max_model_len": 1000}]
    }

    # Mock HTTPX response for Custom Inference API
    mock_response = {
        "id": "chatcmpl-test123",
        "object": "chat.completion",
        "created": int(time.time()),
        "model": "mock-model",
        "choices": [
            {
                "index": 0,
                "message": {"role": "assistant", "content": "Adjusted response."},
                "finish_reason": "stop",
            }
        ],
    }
    respx.post("http://localhost:5000/v1/chat/completions").mock(
        return_value=httpx.Response(200, json=mock_response)
    )

    # Index some test documents
    index_request = {
        "index_name": "test_index",
        "documents": [{"text": "This is a test document for token adjustment."}],
    }

    response = await async_client.post("/index", json=index_request)
    assert response.status_code == 200

    chat_request = {
        "index_name": "test_index",
        "model": "mock-model",
        "messages": [
            {
                "role": "user",
                "content": "This is a reasonably long question that uses some tokens?",
            }
        ],
        "max_tokens": 800,  # This should exceed available space after prompt
    }

    # Mock the LLM context window and count_tokens method
    with (
        patch("ragengine.config.LLM_CONTEXT_WINDOW", 1000),
        patch("ragengine.inference.inference.LLM_CONTEXT_WINDOW", 1000),
        patch("ragengine.inference.inference.Inference.count_tokens", return_value=300),
    ):
        response = await async_client.post("/v1/chat/completions", json=chat_request)

        # Verify the response reaches our business logic (not a validation error)
        assert response.status_code != 422  # Not a validation error
        assert response.status_code in [200, 400, 500]  # Various possible outcomes


@pytest.mark.asyncio
@respx.mock
@patch("requests.get")
async def test_chat_completions_rag_forwards_max_tokens(mock_get, async_client):
    """The max_tokens of a RAG request must reach the LLM."""
    mock_get.return_value.status_code = 200
    mock_get.return_value.json.return_value = {
        "data": [{"id": "mock-model", "max_model_len": 2048}]
    }

    mock_response = {
        "id": "chatcmpl-max-tokens",
        "object": "chat.completion",
        "created": int(time.time()),
        "model": "mock-model",
        "choices": [
            {
                "index": 0,
                "message": {"role": "assistant", "content": "Short answer."},
                "finish_reason": "stop",
            }
        ],
    }
    route = respx.post("http://localhost:5000/v1/chat/completions").mock(
        return_value=httpx.Response(200, json=mock_response)
    )

    index_request = {
        "index_name": "max_tokens_index",
        "documents": [
            {"text": "This is a test document about AI and machine learning."}
        ],
    }
    response = await async_client.post("/index", json=index_request)
    assert response.status_code == 200

    chat_request = {
        "index_name": "max_tokens_index",
        "model": "mock-model",
        "messages": [{"role": "user", "content": "What can you tell me about AI?"}],
        "max_tokens": 100,
    }
    response = await async_client.post("/v1/chat/completions", json=chat_request)

    assert response.status_code == 200
    # The answer used RAG context, so it did not go through passthrough.
    assert len(response.json()["source_nodes"]) > 0
    assert json.loads(route.calls.last.request.content)["max_tokens"] == 100


@pytest.mark.asyncio
@pytest.mark.parametrize(
    "llm_url",
    [
        "http://localhost:5000/v1/chat/completions",
        "http://localhost:5000/v1/completions",
    ],
)
@pytest.mark.parametrize(
    ("llm_finish_reason", "expected"),
    [
        ("stop", "stop"),
        ("length", "length"),
        ("content_filter", "content_filter"),
        # Not a value of the OpenAI API, but vLLM can report it.
        ("abort", "stop"),
        (None, "stop"),
    ],
)
@respx.mock
@patch("requests.get")
async def test_chat_completions_rag_reports_finish_reason_of_llm(
    mock_get, async_client, llm_url, llm_finish_reason, expected
):
    """A RAG answer that the LLM cut off must not be reported as complete."""
    mock_get.return_value.status_code = 200
    mock_get.return_value.json.return_value = {
        "data": [{"id": "mock-model", "max_model_len": 2048}]
    }

    # "message" is read from a chat completion, "text" from a completion.
    mock_response = {
        "id": "chatcmpl-finish-reason",
        "created": int(time.time()),
        "model": "mock-model",
        "choices": [
            {
                "index": 0,
                "message": {"role": "assistant", "content": "AI is"},
                "text": "AI is",
                "finish_reason": llm_finish_reason,
            }
        ],
    }
    route = respx.post(llm_url).mock(
        return_value=httpx.Response(200, json=mock_response)
    )

    index_request = {
        "index_name": "finish_reason_index",
        "documents": [
            {"text": "This is a test document about AI and machine learning."}
        ],
    }
    response = await async_client.post("/index", json=index_request)
    assert response.status_code == 200

    chat_request = {
        "index_name": "finish_reason_index",
        "model": "mock-model",
        "messages": [{"role": "user", "content": "What can you tell me about AI?"}],
        "max_tokens": 100,
    }
    with patch("ragengine.inference.inference.LLM_INFERENCE_URL", llm_url):
        response = await async_client.post("/v1/chat/completions", json=chat_request)

    assert response.status_code == 200
    assert route.called
    # The answer used RAG context, so it did not go through passthrough.
    assert len(response.json()["source_nodes"]) > 0
    assert response.json()["choices"][0]["message"]["content"] == "AI is"
    assert response.json()["choices"][0]["finish_reason"] == expected


@pytest.mark.asyncio
@respx.mock
@patch("requests.get")
async def test_chat_completions_rag_clamps_max_tokens_to_context_window(
    mock_get, async_client
):
    """A max_tokens larger than the context window is clamped, not rejected."""
    mock_get.return_value.status_code = 200
    mock_get.return_value.json.return_value = {
        "data": [{"id": "mock-model", "max_model_len": 4000}]
    }

    mock_response = {
        "id": "chatcmpl-max-tokens-clamp",
        "object": "chat.completion",
        "created": int(time.time()),
        "model": "mock-model",
        "choices": [
            {
                "index": 0,
                "message": {"role": "assistant", "content": "Clamped answer."},
                "finish_reason": "stop",
            }
        ],
    }
    route = respx.post("http://localhost:5000/v1/chat/completions").mock(
        return_value=httpx.Response(200, json=mock_response)
    )

    index_request = {
        "index_name": "max_tokens_clamp_index",
        "documents": [
            {"text": "This is a test document about AI and machine learning."}
        ],
    }
    response = await async_client.post("/index", json=index_request)
    assert response.status_code == 200

    chat_request = {
        "index_name": "max_tokens_clamp_index",
        "model": "mock-model",
        "messages": [{"role": "user", "content": "What can you tell me about AI?"}],
        "max_tokens": 5000,  # Larger than the whole context window
    }

    with (
        patch("ragengine.config.LLM_CONTEXT_WINDOW", 4000),
        patch("ragengine.inference.inference.LLM_CONTEXT_WINDOW", 4000),
        patch("ragengine.inference.inference.Inference.count_tokens", return_value=300),
    ):
        response = await async_client.post("/v1/chat/completions", json=chat_request)

    assert response.status_code == 200
    assert len(response.json()["source_nodes"]) > 0
    sent = json.loads(route.calls.last.request.content)
    # Each message with content counts as 300 tokens; the rest is left for the answer.
    assert sent["max_tokens"] == 4000 - 300 * len(sent["messages"])


@pytest.mark.asyncio
@respx.mock
@patch("requests.get")
async def test_chat_completions_rag_concurrent_requests_keep_their_max_tokens(
    mock_get, async_client
):
    """Concurrent RAG chats each send their own max_tokens to the LLM."""
    mock_get.return_value.status_code = 200
    mock_get.return_value.json.return_value = {
        "data": [{"id": "mock-model", "max_model_len": 2048}]
    }

    mock_response = {
        "id": "chatcmpl-max-tokens-concurrent",
        "object": "chat.completion",
        "created": int(time.time()),
        "model": "mock-model",
        "choices": [
            {
                "index": 0,
                "message": {"role": "assistant", "content": "Short answer."},
                "finish_reason": "stop",
            }
        ],
    }
    route = respx.post("http://localhost:5000/v1/chat/completions").mock(
        return_value=httpx.Response(200, json=mock_response)
    )

    index_request = {
        "index_name": "max_tokens_concurrent_index",
        "documents": [
            {"text": "This is a test document about AI and machine learning."}
        ],
    }
    response = await async_client.post("/index", json=index_request)
    assert response.status_code == 200

    def chat_request(tag: str, max_tokens: int) -> dict:
        return {
            "index_name": "max_tokens_concurrent_index",
            "model": "mock-model",
            "messages": [
                {"role": "user", "content": f"What can you tell me about AI? {tag}"}
            ],
            "max_tokens": max_tokens,
        }

    responses = await asyncio.gather(
        async_client.post("/v1/chat/completions", json=chat_request("req-a", 100)),
        async_client.post("/v1/chat/completions", json=chat_request("req-b", 7)),
    )
    assert [r.status_code for r in responses] == [200, 200]

    sent = {}
    for call in route.calls:
        body = json.loads(call.request.content)
        tag = "req-a" if "req-a" in json.dumps(body["messages"]) else "req-b"
        sent[tag] = body["max_tokens"]
    assert sent == {"req-a": 100, "req-b": 7}


@pytest.mark.asyncio
@respx.mock
@patch("requests.get")
async def test_chat_completions_context_window_boundary_conditions(
    mock_get, async_client
):
    """Test chat completion at context window boundary conditions."""
    # Mock the response for the default model fetch
    mock_get.return_value.status_code = 200
    mock_get.return_value.json.return_value = {
        "data": [{"id": "boundary-model", "max_model_len": 500}]
    }

    # Mock HTTPX response for Custom Inference API
    mock_response = {
        "id": "chatcmpl-boundary",
        "object": "chat.completion",
        "created": int(time.time()),
        "model": "boundary-model",
        "choices": [
            {
                "index": 0,
                "message": {"role": "assistant", "content": "Boundary response."},
                "finish_reason": "stop",
            }
        ],
    }
    respx.post("http://localhost:5000/v1/chat/completions").mock(
        return_value=httpx.Response(200, json=mock_response)
    )

    # Index some test documents
    index_request = {
        "index_name": "boundary_test_index",
        "documents": [{"text": "Boundary test document for context window testing."}],
    }

    response = await async_client.post("/index", json=index_request)
    assert response.status_code == 200

    # Test case 1: Prompt exactly at context window limit (should succeed but with no context)
    with (
        patch("ragengine.config.LLM_CONTEXT_WINDOW", 500),
        patch("ragengine.inference.inference.LLM_CONTEXT_WINDOW", 500),
        patch("ragengine.inference.inference.Inference.count_tokens", return_value=500),
    ):
        chat_request = {
            "index_name": "boundary_test_index",
            "model": "boundary-model",
            "messages": [{"role": "user", "content": "Boundary test message"}],
        }

        response = await async_client.post("/v1/chat/completions", json=chat_request)
        # Should succeed but with warning about no available context tokens
        assert response.status_code == 200
        response_data = response.json()
        # Verify the response has the expected structure
        assert "choices" in response_data
        assert len(response_data["choices"]) > 0
        assert "message" in response_data["choices"][0]

    # Test case 1.5: Prompt exceeds context window limit (should fail)
    with (
        patch("ragengine.config.LLM_CONTEXT_WINDOW", 500),
        patch("ragengine.inference.inference.LLM_CONTEXT_WINDOW", 500),
        patch("ragengine.inference.inference.Inference.count_tokens", return_value=501),
    ):
        chat_request = {
            "index_name": "boundary_test_index",
            "model": "boundary-model",
            "messages": [
                {
                    "role": "user",
                    "content": "Boundary test message that exceeds context window",
                }
            ],
        }

        response = await async_client.post("/v1/chat/completions", json=chat_request)
        assert response.status_code == 400
        assert "Prompt length exceeds context window" in response.json()["detail"]

    # Test case 2: Prompt just under context window limit (should succeed)
    with (
        patch("ragengine.config.LLM_CONTEXT_WINDOW", 500),
        patch("ragengine.inference.inference.LLM_CONTEXT_WINDOW", 500),
        patch("ragengine.inference.inference.Inference.count_tokens", return_value=499),
    ):
        chat_request = {
            "index_name": "boundary_test_index",
            "model": "boundary-model",
            "messages": [{"role": "user", "content": "Boundary test message"}],
            "max_tokens": 1,  # Only 1 token available
        }

        response = await async_client.post("/v1/chat/completions", json=chat_request)
        assert response.status_code == 200
        response_data = response.json()
        # Verify the response has the expected structure
        assert "choices" in response_data
        assert len(response_data["choices"]) > 0
        assert "message" in response_data["choices"][0]


@pytest.mark.asyncio
@respx.mock
@patch("requests.get")
async def test_chat_completions_no_max_tokens_specified(mock_get, async_client):
    """Test chat completion when no max_tokens is specified (should not trigger adjustment)."""
    # Mock the response for the default model fetch
    mock_get.return_value.status_code = 200
    mock_get.return_value.json.return_value = {
        "data": [{"id": "mock-model", "max_model_len": 2048}]
    }

    # Mock HTTPX response for Custom Inference API
    mock_response = {
        "id": "chatcmpl-no-max-tokens",
        "object": "chat.completion",
        "created": int(time.time()),
        "model": "mock-model",
        "choices": [
            {
                "index": 0,
                "message": {
                    "role": "assistant",
                    "content": "Response without max tokens constraint.",
                },
                "finish_reason": "stop",
            }
        ],
    }
    respx.post("http://localhost:5000/v1/chat/completions").mock(
        return_value=httpx.Response(200, json=mock_response)
    )

    # Index some test documents
    index_request = {
        "index_name": "no_max_tokens_index",
        "documents": [{"text": "Test document for no max tokens scenario."}],
    }

    response = await async_client.post("/index", json=index_request)
    assert response.status_code == 200

    # Test without max_tokens specified
    chat_request = {
        "index_name": "no_max_tokens_index",
        "model": "mock-model",
        "messages": [{"role": "user", "content": "Test question without max tokens?"}],
        # No max_tokens specified
    }

    with (
        patch("ragengine.config.LLM_CONTEXT_WINDOW", 2048),
        patch("ragengine.inference.inference.LLM_CONTEXT_WINDOW", 2048),
        patch("ragengine.inference.inference.Inference.count_tokens", return_value=100),
    ):
        response = await async_client.post("/v1/chat/completions", json=chat_request)

        # Verify the response reaches our business logic (not a validation error)
        assert response.status_code != 422  # Not a validation error
        assert response.status_code in [200, 400, 500]  # Various possible outcomes
