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
import concurrent.futures
import contextvars
import json
import logging
from collections.abc import AsyncIterator, Iterator, Sequence
from contextlib import contextmanager
from contextvars import ContextVar
from typing import Any
from urllib.parse import urljoin, urlparse

import httpx
import requests
import tiktoken
from fastapi import HTTPException
from llama_index.core.llms import (
    ChatMessage,
    ChatResponse,
    CompletionResponse,
    CompletionResponseGen,
    CustomLLM,
    LLMMetadata,
)
from llama_index.core.llms.callbacks import llm_chat_callback, llm_completion_callback
from openai.types.chat import (
    CompletionCreateParams,
)
from pydantic import PrivateAttr

from ragengine import __version__
from ragengine.config import (
    LLM_ACCESS_SECRET,
    LLM_CONTEXT_WINDOW,
    LLM_INFERENCE_URL,
)
from ragengine.models import ChatCompletionResponse

# Configure logging
logging.basicConfig(level=logging.INFO)
logger = logging.getLogger(__name__)

OPENAI_URL_PREFIX = "https://api.openai.com"
HUGGINGFACE_URL_PREFIX = "https://api-inference.huggingface.co"
DEFAULT_HTTP_TIMEOUT = 300.0  # Seconds
DEFAULT_HTTP_SUCCESS_CODE = 200
USER_AGENT = f"KAITO-RagEngine/{__version__}"

DEFAULT_HEADERS = {
    "Authorization": f"Bearer {LLM_ACCESS_SECRET}",
    "Content-Type": "application/json",
    "User-Agent": USER_AGENT,
}

# The LLM params of the request this task serves. One Inference serves every
# request and requests run side by side, so the params must not live on the
# instance, or one request's params would leak into another's.
_request_params: contextvars.ContextVar[dict] = contextvars.ContextVar(
    "ragengine_llm_params", default={}
)

# One Inference instance serves every request, so the usage and finish reason an LLM
# call reports are handed to the request that made the call through this context
# variable, not through an attribute of the instance (see capture_llm_usage).
_captured_llm_usage: ContextVar[dict | None] = ContextVar(
    "captured_llm_usage", default=None
)


@contextmanager
def capture_llm_usage() -> Iterator[dict]:
    """Capture the usage and finish reason of the LLM calls made within the block.

    Yields a dict. After an LLM call made in this context, or in a task started from
    it, its "usage" key (chat completions only) and "finish_reason" key hold what
    that call reported (the last call's, if there are several). Concurrent requests
    each capture only their own calls.
    """
    captured: dict = {}
    token = _captured_llm_usage.set(captured)
    try:
        yield captured
    finally:
        _captured_llm_usage.reset(token)


class Inference(CustomLLM):
    _default_model: str = None
    _default_max_model_len: int = None
    _model_retrieval_attempted: bool = False
    _async_http_client: httpx.AsyncClient = PrivateAttr(default=None)
    _token_encoder: Any = None

    async def _get_httpx_client(self):
        """Lazily initializes the HTTP client on first request."""
        if self._async_http_client is None:
            self._async_http_client = httpx.AsyncClient(
                timeout=DEFAULT_HTTP_TIMEOUT, headers=DEFAULT_HEADERS
            )
        return self._async_http_client

    def set_params(self, params: dict) -> None:
        _request_params.set(params)

    def get_param(self, key, default=None):
        return _request_params.get().get(key, default)

    @llm_completion_callback()
    def stream_complete(self, prompt: str, **kwargs: Any) -> CompletionResponseGen:
        pass

    def run_async_coroutine(self, coro):
        with concurrent.futures.ThreadPoolExecutor() as executor:
            # Submit a task that creates its own event loop using asyncio.run.
            # Run it in a copy of this context so it sees the request's params.
            ctx = contextvars.copy_context()
            future = executor.submit(ctx.run, asyncio.run, coro)
            return future.result()

    @llm_completion_callback()
    def complete(
        self, prompt: str, formatted: bool = False, **kwargs: Any
    ) -> CompletionResponse:
        # Required by CustomLLM. The RAG service only uses acomplete(), so this
        # is a thin sync wrapper for any LlamaIndex component that calls it.
        try:
            return self.run_async_coroutine(
                self.acomplete(prompt, formatted=formatted, **kwargs)
            )
        except HTTPException as http_exc:
            raise http_exc
        except Exception as e:
            logger.error(f"Unexpected exception in complete(): {e}")
            raise HTTPException(
                status_code=500, detail=f"An unexpected error occurred: {str(e)}"
            )

    @llm_completion_callback()
    async def acomplete(
        self, prompt: str, formatted: bool = False, **kwargs: Any
    ) -> CompletionResponse:
        try:
            return await self._async_completions(
                prompt, **kwargs, **_request_params.get()
            )
        except HTTPException as http_exc:
            raise http_exc
        except Exception as e:
            logger.error(f"Unexpected exception in acomplete(): {e}")
            raise HTTPException(
                status_code=500, detail=f"An unexpected error occurred: {str(e)}"
            )
        finally:
            # Clear params after the completion is done
            _request_params.set({})

    @llm_chat_callback()
    def chat(
        self,
        messages: Sequence[ChatMessage],
        **kwargs: Any,
    ) -> ChatResponse:
        """Perform a chat completion request."""
        try:
            logger.info(
                f"Sending chat request to {LLM_INFERENCE_URL} with messages: {messages}, and args: {kwargs}"
            )
            return self.run_async_coroutine(self.achat(messages, **kwargs))
        except HTTPException as http_exc:
            logger.error(f"HTTP exception during chat(): {http_exc.detail}")
            raise http_exc
        except Exception as e:
            logger.error(f"Unexpected exception in chat(): {e}")
            raise HTTPException(
                status_code=500, detail=f"An unexpected error occurred: {str(e)}"
            )

    @llm_chat_callback()
    async def achat(
        self,
        messages: Sequence[ChatMessage],
        **kwargs: Any,
    ) -> ChatResponse:
        """Perform an asynchronous chat completion request."""
        try:
            base_model, base_max_len = self._get_default_model_info()

            # the "count_tokens" function is used to estimate the number of tokens in the messages.
            # it tries to fetch the tokenizer for the model but will fall back to a default tokenizer if necessary.
            content_token_approximation = (
                sum(
                    self.count_tokens(message.content)
                    for message in messages
                    if message.content
                )
                if messages
                else 0
            )
            logger.info(
                f"Content token approximation: {content_token_approximation} tokens for messages"
            )

            if content_token_approximation > LLM_CONTEXT_WINDOW:
                logger.error(
                    f"Content length exceeds context window size ({LLM_CONTEXT_WINDOW}). Please reduce the length of the messages."
                )
                raise HTTPException(
                    status_code=400,
                    detail=f"Content length exceeds context window size ({LLM_CONTEXT_WINDOW}). Please reduce the length of the messages.",
                )

            # if max_tokens is not provided but content length is less than the context window, we can pass None for max_tokens to allow the model to decide
            # The RAG chat path passes the request's max_tokens via set_params().
            max_tokens = kwargs.get("max_tokens", self.get_param("max_tokens"))
            if max_tokens is not None:
                logger.info(f"Using provided max_tokens: {max_tokens} tokens")
                if max_tokens > LLM_CONTEXT_WINDOW:
                    logger.error(
                        f"Provided max_tokens ({max_tokens}) exceeds context window size ({LLM_CONTEXT_WINDOW}). Adjusting to fit within context window."
                    )
                    raise HTTPException(
                        status_code=400,
                        detail=f"Provided max_tokens ({max_tokens}) exceeds context window size ({LLM_CONTEXT_WINDOW}). Adjusting to fit within context window.",
                    )
                else:
                    available_tokens_for_completion = (
                        LLM_CONTEXT_WINDOW - content_token_approximation
                    )
                    if max_tokens > available_tokens_for_completion:
                        logger.warning(
                            f"Provided max_tokens ({max_tokens}) plus content length ({content_token_approximation}) exceeds context window size ({LLM_CONTEXT_WINDOW}). Adjusting max_tokens to {available_tokens_for_completion}."
                        )
                        max_tokens = available_tokens_for_completion

            if max_tokens and max_tokens < 0:
                logger.error(
                    f"max_tokens ({max_tokens}) is negative after content token approximation."
                )
                raise HTTPException(
                    status_code=400,
                    detail=f"Provided content length exceeds max_tokens limit ({max_tokens}). Please reduce the length of the messages or increase max_tokens.",
                )

            req = {
                "model": self.get_param("model", base_model),
                "max_tokens": max_tokens,
                "messages": [
                    {
                        "role": message.role,
                        "content": message.content
                        if isinstance(message.content, str)
                        else json.dumps(message.content),
                    }
                    for message in messages
                    if message.content is not None and message.content != ""
                ],
            }

            # Add any additional parameters of this request onto the LLM request
            for key, value in _request_params.get().items():
                if key not in req:
                    req[key] = value

            resp = await self._async_post_request_raw(data=req, headers=DEFAULT_HEADERS)

            # Hand the usage and finish reason to the request that made this call
            # (see capture_llm_usage)
            captured = _captured_llm_usage.get()
            if captured is not None:
                captured["usage"] = resp.get("usage")
                captured["finish_reason"] = resp.get("choices", [{}])[0].get(
                    "finish_reason"
                )

            return ChatResponse(
                logprobs=resp.get("logprobs", None),
                delta=resp.get("delta", None),
                raw=resp,
                message=ChatMessage(
                    content=resp.get("choices", [{}])[0]
                    .get("message", {})
                    .get("content", "")
                ),
            )
        except HTTPException as http_exc:
            logger.error(f"HTTP exception during achat(): {http_exc.detail}")
            raise http_exc
        except Exception as e:
            logger.error(f"Unexpected exception in achat(): {e}")
            raise HTTPException(
                status_code=500, detail=f"An unexpected error occurred: {str(e)}"
            )
        finally:
            # Clear params after the completion is done
            _request_params.set({})

    async def chat_completions_passthrough(
        self, chatCompletionsRequest: CompletionCreateParams, **kwargs: Any
    ) -> ChatCompletionResponse:
        try:
            if "/chat/completions" not in LLM_INFERENCE_URL:
                # If the URL does not support chat completions, raise an error
                raise HTTPException(
                    status_code=400,
                    detail=f"Chat completions not supported through endpoint {LLM_INFERENCE_URL}.",
                )

            client = await self._get_httpx_client()
            response = await client.post(
                LLM_INFERENCE_URL, json=chatCompletionsRequest, headers=DEFAULT_HEADERS
            )
            response.raise_for_status()  # Raise an exception for HTTP errors
            response_data = response.json()
            # Convert to ChatCompletionResponse with source_nodes=None for passthrough
            return ChatCompletionResponse(**response_data, source_nodes=None)
        except HTTPException as http_exc:
            logger.error(
                f"HTTP exception during chat completions passthrough: {http_exc.detail}"
            )
            raise http_exc
        except httpx.HTTPStatusError as e:
            logger.error(
                f"HTTP error {e.response.status_code} during POST request to {LLM_INFERENCE_URL}: {e.response.text}"
            )
            raise HTTPException(
                status_code=e.response.status_code, detail=f"{str(e.response.content)}"
            )
        except httpx.RequestError as e:
            logger.error(f"Error during POST request to {LLM_INFERENCE_URL}: {e}")
            raise HTTPException(
                status_code=500, detail=f"Error during POST request: {str(e)}"
            )

    async def chat_completions_stream_passthrough(
        self, chatCompletionsRequest: CompletionCreateParams, **kwargs: Any
    ) -> AsyncIterator[bytes]:
        if "/chat/completions" not in LLM_INFERENCE_URL:
            raise HTTPException(
                status_code=400,
                detail=f"Chat completions not supported through endpoint {LLM_INFERENCE_URL}.",
            )

        client = await self._get_httpx_client()
        upstream_request = client.build_request(
            "POST",
            LLM_INFERENCE_URL,
            json=chatCompletionsRequest,
            headers=DEFAULT_HEADERS,
        )
        try:
            response = await client.send(upstream_request, stream=True)
            response.raise_for_status()
        except httpx.HTTPStatusError as e:
            await e.response.aread()
            logger.error(
                f"HTTP error {e.response.status_code} during streaming POST request to {LLM_INFERENCE_URL}: {e.response.text}"
            )
            await e.response.aclose()
            raise HTTPException(
                status_code=e.response.status_code, detail=f"{str(e.response.content)}"
            )
        except httpx.RequestError as e:
            logger.error(
                f"Error during streaming POST request to {LLM_INFERENCE_URL}: {e}"
            )
            raise HTTPException(
                status_code=500, detail=f"Error during streaming POST request: {str(e)}"
            )
        except Exception as e:
            logger.error(f"Unexpected error during POST request: {e}")
            raise HTTPException(
                status_code=500, detail=f"Error during POST request: {str(e)}"
            )

        async def stream_response() -> AsyncIterator[bytes]:
            try:
                async for chunk in response.aiter_bytes():
                    if chunk:
                        yield chunk
            except httpx.RequestError as e:
                logger.error(
                    f"Error during streaming POST request to {LLM_INFERENCE_URL}: {e}"
                )
                raise HTTPException(
                    status_code=500,
                    detail=f"Error during streaming POST request: {str(e)}",
                )
            except Exception as e:
                logger.error(f"Unexpected error during POST request: {e}")
                raise HTTPException(
                    status_code=500, detail=f"Error during POST request: {str(e)}"
                )
            finally:
                await response.aclose()

        return stream_response()

    async def _async_completions(
        self, prompt: str, **kwargs: Any
    ) -> CompletionResponse:
        model_name, model_max_len = self._get_default_model_info()
        if kwargs.get("model"):
            model_name = kwargs.pop("model")
        data = {"prompt": prompt, **kwargs}
        if model_name:
            data["model"] = model_name  # Include the model only if it is not None
        if (
            model_max_len
            and data.get("max_tokens")
            and data["max_tokens"] > model_max_len
        ):
            logger.error(
                f"Requested max_tokens ({data['max_tokens']}) exceeds model's max length ({model_max_len})."
            )
            # vLLM will raise error ({"object":"error","message":"This model's maximum context length is 131072 tokens. However, you requested 500500500500505361 tokens (361 in the messages, 500500500500505000 in the completion). Please reduce the length of the messages or completion.","type":"BadRequestError","param":null,"code":400})

        # DEBUG: Call the debugging function
        # self._debug_curl_command(data)
        try:
            # add extended params
            for key, value in _request_params.get().items():
                if key not in data:
                    data[key] = value
            resp = await self._async_post_request_raw(data, headers=DEFAULT_HEADERS)
            return self._completions_json_to_response(resp)
        except httpx.HTTPStatusError as e:
            if not model_name and e.response.status_code == 400:
                logger.warning(
                    f"Potential issue with 'model' parameter in API response. "
                    f"Response: {str(e)}. Attempting to update the model name as a mitigation..."
                )
                self._default_model, self._default_max_model_len = (
                    self._fetch_default_model_info()
                )  # Fetch default model dynamically
                if self._default_model:
                    logger.info(
                        f"Default model '{self._default_model}' fetched successfully. Retrying request..."
                    )
                    data["model"] = self._default_model
                    resp = await self._async_post_request_raw(
                        data, headers=DEFAULT_HEADERS
                    )
                    return self._completions_json_to_response(resp)
                else:
                    logger.error("Failed to fetch a default model. Aborting retry.")
            raise  # Re-raise the exception if not recoverable
        except Exception as e:
            logger.error(f"An unexpected error occurred: {e}")
            raise

    def _completions_json_to_response(self, response_json: dict) -> CompletionResponse:
        """
        Converts the JSON response from the completions API to a CompletionResponse object.
        """
        # Check if the response contains OAI format
        if "choices" in response_json and response_json["choices"]:
            choice = response_json["choices"][0]
            captured = _captured_llm_usage.get()
            if captured is not None:
                captured["finish_reason"] = choice.get("finish_reason")
            return CompletionResponse(text=choice.get("text", ""))
        return CompletionResponse(text=str(response_json))

    def _get_models_endpoint(self) -> str:
        """
        Constructs the URL for the /v1/models endpoint based on LLM_INFERENCE_URL.
        """
        parsed = urlparse(LLM_INFERENCE_URL)
        return urljoin(f"{parsed.scheme}://{parsed.netloc}", "/v1/models")

    def _fetch_default_model_info(self) -> (str, int):
        """
        Fetch the default model name and max_length from the /v1/models endpoint.
        """
        try:
            models_url = self._get_models_endpoint()
            response = requests.get(models_url, headers=DEFAULT_HEADERS)
            response.raise_for_status()  # Raise an exception for HTTP errors (includes 404)

            models = response.json().get("data", [])
            if models:
                return models[0].get("id", None), models[0].get("max_model_len", None)
            return None, None

        except Exception as e:
            logger.error(
                f'Error fetching models from {models_url}: {e}. "model" parameter will not be included with inference call.'
            )
            return None, None

    def _get_default_model_info(self) -> (str, int):
        """
        Returns the cached default model if available, otherwise fetches and caches it.
        """
        if not self._default_model and not self._model_retrieval_attempted:
            self._model_retrieval_attempted = True
            self._default_model, self._default_max_model_len = (
                self._fetch_default_model_info()
            )
        return self._default_model, self._default_max_model_len

    async def _async_post_request_raw(self, data: dict, headers: dict):
        if not LLM_INFERENCE_URL:
            logger.error("LLM_INFERENCE_URL is not configured")
            raise HTTPException(
                status_code=503,
                detail="LLM inference service is not configured. Please set LLM_INFERENCE_URL environment variable.",
            )
        try:
            client = await self._get_httpx_client()
            response = await client.post(LLM_INFERENCE_URL, json=data, headers=headers)
            response.raise_for_status()  # Raise an exception for HTTP errors
            return response.json()
        except httpx.HTTPStatusError as e:
            logger.error(
                f"HTTP error {e.response.status_code} during POST request to {LLM_INFERENCE_URL}: {e.response.text}"
            )
            raise
        except httpx.RequestError as e:
            logger.error(f"Error during POST request to {LLM_INFERENCE_URL}: {e}")
            raise
        except Exception as e:
            logger.error(f"Unexpected error during POST request: {e}")
            raise

    def _debug_curl_command(self, data: dict) -> None:
        """
        Constructs and prints the equivalent curl command for debugging purposes.
        """
        import json

        # Construct curl command
        curl_command = (
            f"curl -X POST {LLM_INFERENCE_URL} "
            + " ".join(
                [
                    f'-H "{key}: {value}"'
                    for key, value in {
                        "Authorization": f"Bearer {LLM_ACCESS_SECRET}",
                        "Content-Type": "application/json",
                    }.items()
                ]
            )
            + f" -d '{json.dumps(data)}'"
        )
        logger.info("Equivalent curl command:")
        logger.info(curl_command)

    @property
    def metadata(self) -> LLMMetadata:
        """Get LLM metadata."""
        if not LLM_INFERENCE_URL:
            # If no LLM inference URL is configured, return default metadata
            return LLMMetadata(
                is_chat_model=False,
                context_window=LLM_CONTEXT_WINDOW,
            )

        parsed_url = urlparse(LLM_INFERENCE_URL)
        path = parsed_url.path
        # Handle both str and bytes
        if isinstance(path, bytes):
            path = path.decode("utf-8")
        path = path.lower()
        return LLMMetadata(
            is_chat_model="/chat/completions" in path,
            context_window=LLM_CONTEXT_WINDOW,
        )

    async def aclose(self):
        """Closes the HTTP client when shutting down."""
        if self._async_http_client:
            await self._async_http_client.aclose()

    def count_tokens(self, prompt):
        """
        Counts the tokens in the input prompt.

        We try to find the appropriate tokenizer for the model being used and
        fall back to a default o200k_base tokenizer if necessary.

        This tokenizers in the tiktoken lib are generally used for openAI models so
        there may be some discrepancies with other models, which is why we limit the
        context we add within the RAG to a % of available context.
        """
        if self._token_encoder is None:
            try:
                default_model, default_max_len = self._get_default_model_info()
                if default_model and "gpt" in default_model:
                    self._token_encoder = tiktoken.encoding_for_model(default_model)
            except Exception as e:
                logger.warning(
                    f"failed to get token encoder during initialization: {e}"
                )

        try:
            if self._token_encoder is None:
                logger.info("falling back to o200k_base tokenizer")
                self._token_encoder = tiktoken.get_encoding("o200k_base")
            return len(self._token_encoder.encode(prompt))
        except Exception as e:
            logger.error(f"Error during tokenization: {e}")
            return int(
                len(prompt) / 3
            )  # Fallback to character count if tokenization fails
