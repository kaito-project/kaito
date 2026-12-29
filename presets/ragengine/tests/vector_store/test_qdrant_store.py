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


import json
import math
import os
import time
from tempfile import TemporaryDirectory
from unittest.mock import patch

import httpx
import pytest
import respx
from fastapi import HTTPException
from llama_index.core.embeddings import MockEmbedding

from ragengine.embedding.base import BaseEmbeddingModel
from ragengine.models import Document
from ragengine.tests.vector_store.test_base_store import BaseVectorStoreTest
from ragengine.vector_store.qdrant_store import QdrantVectorStoreHandler


class TestQdrantVectorStore(BaseVectorStoreTest):
    """Test implementation for Qdrant vector store (in-memory mode)."""

    @pytest.fixture
    def vector_store_manager(self, init_embed_manager):
        with TemporaryDirectory() as temp_dir:
            print(f"Saving temporary test storage at: {temp_dir}")
            os.environ["PERSIST_DIR"] = temp_dir
            # Uses in-memory Qdrant by default (qdrant_url=None)
            yield QdrantVectorStoreHandler(init_embed_manager)

    @pytest.mark.asyncio
    async def check_indexed_documents(self, vector_store_manager):
        expected_output_1 = [
            Document(
                doc_id="",
                text="First document in index1",
                metadata={"type": "text"},
                hash_value="81bedde64ebbcd5217992ff7d90fac992c4d7a654e72e76cf5e61c7d45e59afe",
                is_truncated=False,
            )
        ]
        expected_output_2 = [
            Document(
                doc_id="",
                text="First document in index2",
                metadata={"type": "text"},
                hash_value="14f429304e79db9825c4e221723cb90d065978c10972af3a2479de1305e9219d",
                is_truncated=False,
            )
        ]

        for index, expected_output in zip(
            ["index1", "index2"], [expected_output_1, expected_output_2], strict=False
        ):
            resp = await vector_store_manager.list_documents_in_index(
                index, limit=10, offset=0, max_text_length=1000
            )

            assert all(
                resp_doc.text == expected_doc.text
                and resp_doc.hash_value == expected_doc.hash_value
                and resp_doc.metadata == expected_doc.metadata
                for resp_doc, expected_doc in zip(resp.documents, expected_output)
            )

    @property
    def expected_query_score(self):
        """Qdrant uses cosine similarity by default, scores differ from FAISS L2.

        Qdrant cosine similarity returns values in [0, 1] range where higher is
        more similar, unlike FAISS L2 where lower distance means more similar.
        Set to None to skip exact score comparison.
        """
        return None

    # ── Skip tests that rely on ref_doc_info or docstore ────────
    # Now that Qdrant overrides bypass docstore (go directly to Qdrant),
    # most tests can run. Only skip those that are truly incompatible.

    # test_update_document: base test expects "unchanged" detection via
    # refresh_ref_docs; our Qdrant override always deletes+reinserts.
    # We provide a Qdrant-specific override below.
    @pytest.mark.skip(
        reason="Qdrant update always re-inserts; see test_update_document_qdrant"
    )
    async def test_update_document(self, mock_get, vector_store_manager):
        pass

    # test_add_document_on_existing_index: base test asserts doc_id order
    # from list matches insertion order; Qdrant scroll returns by point ID.
    # We provide a Qdrant-specific override below.
    @pytest.mark.skip(
        reason="Qdrant scroll order differs from insertion order; see test_add_document_on_existing_index_qdrant"
    )
    async def test_add_document_on_existing_index(self, vector_store_manager):
        pass

    @pytest.mark.skip(reason="Qdrant persists to its own server, not filesystem")
    async def test_persist_and_load_as_seperate_index(self, vector_store_manager):
        pass

    # ── Qdrant-specific test overrides ────────────────────────────

    @pytest.mark.asyncio
    @respx.mock
    @patch("requests.get")
    async def test_chat_completions(self, mock_get, vector_store_manager, monkeypatch):
        """Override: Qdrant hybrid search may return source_nodes in different order.

        Instead of asserting source_nodes[0].text == "First document", we verify
        both documents are present in the results regardless of order.
        """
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

        documents = [
            Document(text="First document", metadata={"type": "text"}),
            Document(text="Second document", metadata={"type": "text"}),
        ]
        index_doc_resp = await vector_store_manager.index_documents(
            "test_index", documents
        )

        chat_results = await vector_store_manager.chat_completion(
            {
                "index_name": "test_index",
                "model": "mock-model",
                "messages": [
                    {"role": "user", "content": "What is the first document?"}
                ],
                "temperature": 0.7,
                "max_tokens": 100,
            }
        )

        assert chat_results is not None
        assert chat_results.source_nodes is not None
        assert len(chat_results.source_nodes) == 2
        # Qdrant hybrid search may return results in different order than FAISS.
        # Verify both documents are present regardless of order.
        source_texts = {node.text for node in chat_results.source_nodes}
        source_doc_ids = {node.doc_id for node in chat_results.source_nodes}
        assert source_texts == {"First document", "Second document"}
        assert source_doc_ids == set(index_doc_resp)
        assert chat_results.id is not None
        assert chat_results.model == "mock-model"
        assert chat_results.object == "chat.completion"
        assert chat_results.created is not None
        assert chat_results.choices is not None
        assert len(chat_results.choices) == 1
        assert chat_results.choices[0].finish_reason == "stop"
        assert chat_results.choices[0].index == 0
        assert chat_results.choices[0].message.role == "assistant"
        assert (
            chat_results.choices[0].message.content
            == "This is a helpful response about the test document."
        )

        assert respx.calls.call_count == 1

        llm_req = respx.calls[0].request
        json_request = json.loads(llm_req.content)
        assert json_request["model"] == "mock-model"
        assert json_request["temperature"] == 0.7
        assert len(json_request["messages"]) == 2
        assert json_request["messages"][0]["role"] == "system"
        assert (
            "Use the context information below to assist the user."
            in json_request["messages"][0]["content"]
        )
        assert json_request["messages"][1]["role"] == "user"
        assert json_request["messages"][1]["content"] == "What is the first document?"

    @pytest.mark.asyncio
    @respx.mock
    @patch("requests.get")
    async def test_chat_completions_with_no_context(
        self, mock_get, vector_store_manager, monkeypatch
    ):
        """Override: Qdrant hybrid search may return low-relevance results.

        Unlike FAISS where unrelated queries return empty results (leading to
        source_nodes=None via passthrough), Qdrant hybrid search (dense + sparse)
        may still return results for unrelated queries. We verify the chat
        completion succeeds rather than asserting source_nodes is None.
        """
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
        mock_get.return_value.status_code = 200
        mock_get.return_value.json.return_value = {
            "data": [{"id": "mock-model", "max_model_len": 2048}]
        }

        mock_response = {
            "id": "chatcmpl-test123",
            "created": int(time.time()),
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

        documents = [
            Document(text="Cats and dogs are animals", metadata={"type": "text"}),
        ]
        await vector_store_manager.index_documents("test_index", documents)

        chat_results = await vector_store_manager.chat_completion(
            {
                "index_name": "test_index",
                "model": "mock-model",
                "messages": [{"role": "user", "content": "What is pasta made of?"}],
                "temperature": 0.7,
                "max_tokens": 100,
            }
        )

        assert chat_results is not None
        # Qdrant hybrid search may return low-relevance results instead of empty.
        # Accept both cases: source_nodes is None (passthrough) or not None (with context).
        assert chat_results.id is not None
        assert chat_results.model == "mock-model"
        assert chat_results.object == "chat.completion"
        assert chat_results.created is not None
        assert chat_results.choices is not None
        assert len(chat_results.choices) == 1
        assert chat_results.choices[0].finish_reason == "stop"
        assert chat_results.choices[0].index == 0
        assert chat_results.choices[0].message.role == "assistant"
        assert (
            chat_results.choices[0].message.content
            == "This is a helpful response about the test document."
        )

        assert respx.calls.call_count == 1

        llm_req = respx.calls[0].request
        json_request = json.loads(llm_req.content)
        assert json_request["model"] == "mock-model"
        assert json_request["temperature"] == 0.7
        if chat_results.source_nodes is None:
            # Passthrough case: no system message prepended
            assert len(json_request["messages"]) == 1
            assert json_request["messages"][0]["role"] == "user"
            assert json_request["messages"][0]["content"] == "What is pasta made of?"
        else:
            # Context case: system message with context prepended
            assert len(json_request["messages"]) == 2
            assert json_request["messages"][0]["role"] == "system"
            assert json_request["messages"][1]["role"] == "user"
            assert json_request["messages"][1]["content"] == "What is pasta made of?"

    # ── Qdrant-specific tests for overrides ─────────────────────

    @pytest.mark.asyncio
    @respx.mock
    @patch("requests.get")
    async def test_update_document_qdrant(
        self, mock_get, vector_store_manager, monkeypatch
    ):
        """Qdrant update: delete-then-reinsert. No 'unchanged' detection."""
        mock_get.return_value.status_code = 200
        mock_get.return_value.json.return_value = {
            "data": [{"id": "mock-model", "max_model_len": 2048}]
        }

        documents = [Document(text="Fifth document", metadata={"type": "text"})]
        ids = await vector_store_manager.index_documents("test_index", documents)

        # Update with new text
        result = await vector_store_manager.update_documents(
            "test_index",
            [
                Document(
                    doc_id=ids[0],
                    text="Updated Fifth document",
                    metadata={"type": "text"},
                )
            ],
        )
        assert result["updated_documents"][0].doc_id == ids[0]

        # Verify the old doc is gone and new content exists
        assert await vector_store_manager.document_exists(
            "test_index",
            Document(text="Updated Fifth document", metadata={"type": "text"}),
            ids[0],
        )

        # Not-found case
        result = await vector_store_manager.update_documents(
            "test_index",
            [
                Document(
                    doc_id="baddocid",
                    text="Some text",
                    metadata={"type": "text"},
                )
            ],
        )
        assert result["not_found_documents"][0].doc_id == "baddocid"

    @pytest.mark.asyncio
    async def test_add_document_on_existing_index_qdrant(self, vector_store_manager):
        """Qdrant-specific: verify doc count and doc_id set (not order)."""
        await vector_store_manager.index_documents(
            "test_add_index",
            [Document(text="Initial Doc", metadata={"type": "text"})],
        )

        documents = [
            Document(text=f"Document {i}", metadata={"type": "text"}) for i in range(10)
        ]
        ids = await vector_store_manager.index_documents("test_add_index", documents)

        resp = await vector_store_manager.list_documents_in_index(
            "test_add_index", limit=100, offset=0
        )
        assert resp.total_items == 11

        # Verify all doc_ids from the second batch are present (order-independent).
        resp_doc_ids = {doc.doc_id for doc in resp.documents}
        assert all(doc_id in resp_doc_ids for doc_id in ids)


@pytest.mark.asyncio
async def test_retrieve_applies_metadata_filter():
    """retrieve() only returns nodes whose metadata matches metadata_filter.

    Uses a constant mock embedding, so the test needs no embedding model.
    """
    handler = QdrantVectorStoreHandler(MockEmbedding(embed_dim=8))
    await handler.index_documents(
        "test_index",
        [
            Document(text="What is KAITO? Notes from dev.", metadata={"branch": "dev"}),
            Document(text="KAITO overview from main.", metadata={"branch": "main"}),
        ],
    )

    unfiltered = await handler.retrieve("test_index", "What is KAITO?")
    assert {r["metadata"]["branch"] for r in unfiltered["results"]} == {"dev", "main"}

    filtered = await handler.retrieve(
        "test_index", "What is KAITO?", metadata_filter={"branch": "main"}
    )
    assert [r["metadata"]["branch"] for r in filtered["results"]] == ["main"]


async def _handler_with_one_document():
    handler = QdrantVectorStoreHandler(MockEmbedding(embed_dim=8))
    await handler.index_documents(
        "test_index",
        [Document(text="KAITO overview from main.", metadata={"branch": "main"})],
    )
    return handler


@pytest.mark.asyncio
async def test_delete_index_deletes_the_collection():
    """A deleted index is not restored on startup, and an index created again
    under the same name does not contain the old documents."""
    handler = await _handler_with_one_document()

    await handler.delete_index("test_index")

    assert not handler.client.collection_exists("test_index")
    handler._restore_indexes_from_qdrant()
    assert handler.list_indexes() == []

    await handler.index_documents("test_index", [Document(text="New document.")])
    listed = await handler.list_documents_in_index("test_index", limit=10, offset=0)
    assert [doc.text for doc in listed.documents] == ["New document."]


@pytest.mark.asyncio
async def test_delete_index_failure_keeps_the_index():
    """The index stays available when Qdrant cannot delete the collection, so
    the request can be retried."""
    handler = await _handler_with_one_document()

    with (
        patch.object(
            handler.aclient, "delete_collection", side_effect=RuntimeError("boom")
        ),
        pytest.raises(HTTPException) as exc_info,
    ):
        await handler.delete_index("test_index")

    assert exc_info.value.status_code == 500
    assert handler.list_indexes() == ["test_index"]


@pytest.mark.asyncio
@pytest.mark.parametrize(
    "metadata_filter",
    [{"score": 0.9}, {"branch": ["main", "dev"]}, {"branch": None}],
)
async def test_retrieve_invalid_metadata_filter_keeps_fusion_fn(metadata_filter):
    """A filter value that Qdrant's MatchValue rejects fails the request but
    leaves the shared vector store's fusion function as it was."""
    handler = await _handler_with_one_document()
    vector_store = handler.index_map["test_index"].vector_store
    original_fusion_fn = vector_store._hybrid_fusion_fn

    with pytest.raises(HTTPException) as exc_info:
        await handler.retrieve(
            "test_index", "What is KAITO?", metadata_filter=metadata_filter
        )

    assert exc_info.value.status_code == 500
    assert vector_store._hybrid_fusion_fn == original_fusion_fn


@pytest.mark.asyncio
async def test_retrieve_failure_restores_fusion_fn():
    """The original fusion function is restored when retrieval itself fails."""
    handler = await _handler_with_one_document()
    index = handler.index_map["test_index"]
    original_fusion_fn = index.vector_store._hybrid_fusion_fn

    with (
        patch.object(index, "as_retriever", side_effect=RuntimeError("boom")),
        pytest.raises(HTTPException) as exc_info,
    ):
        await handler.retrieve("test_index", "What is KAITO?")

    assert exc_info.value.status_code == 500
    assert index.vector_store._hybrid_fusion_fn == original_fusion_fn


@pytest.mark.asyncio
async def test_update_document_failure_keeps_the_stored_document():
    """A document survives an update whose embedding fails, and a retry replaces
    every old chunk of it."""
    handler = QdrantVectorStoreHandler(MockEmbedding(embed_dim=8))
    long_text = "KAITO runs models on Kubernetes. " * 400
    doc_id = (await handler.index_documents("test_index", [Document(text=long_text)]))[
        0
    ]
    before = await handler.list_documents_in_index("test_index", limit=50, offset=0)
    assert before.count > 1
    update = [Document(doc_id=doc_id, text="Short new text.")]

    with (
        patch.object(
            MockEmbedding, "_get_text_embeddings", side_effect=RuntimeError("boom")
        ),
        pytest.raises(HTTPException) as exc_info,
    ):
        await handler.update_documents("test_index", update)

    assert exc_info.value.status_code == 500
    after = await handler.list_documents_in_index("test_index", limit=50, offset=0)
    assert after == before

    await handler.update_documents("test_index", update)
    listed = await handler.list_documents_in_index("test_index", limit=50, offset=0)
    assert [doc.text for doc in listed.documents] == ["Short new text."]


class TopicEmbedding(BaseEmbeddingModel):
    """Unit vectors whose first component is the text's relevance to "KAITO"."""

    def get_embedding_dimension(self) -> int:
        return 2

    def _get_text_embedding(self, text: str) -> list[float]:
        cosine = {"exact": 1.0, "close": 0.8, "unrelated": 0.1}.get(
            text.split()[0], 1.0
        )
        return [cosine, math.sqrt(1.0 - cosine**2)]

    def _get_query_embedding(self, query: str) -> list[float]:
        return self._get_text_embedding(query)


@pytest.mark.asyncio
@respx.mock
@patch("requests.get")
async def test_chat_completions_use_the_most_relevant_documents(mock_get, monkeypatch):
    """Qdrant returns cosine similarities, so the highest scores are the most
    relevant: they come first in the context and unrelated documents are left out."""
    llm_url = "http://localhost:5000/v1/chat/completions"
    monkeypatch.setattr("ragengine.inference.inference.LLM_INFERENCE_URL", llm_url)
    mock_get.return_value.json.return_value = {"data": [{"id": "mock-model"}]}
    message = {"role": "assistant", "content": "answer"}
    respx.post(llm_url).mock(
        return_value=httpx.Response(200, json={"choices": [{"message": message}]})
    )
    handler = QdrantVectorStoreHandler(TopicEmbedding())
    await handler.index_documents(
        "test_index",
        [
            Document(text="unrelated document"),
            Document(text="close document"),
            Document(text="exact document"),
        ],
    )

    response = await handler.chat_completion(
        {
            "index_name": "test_index",
            "model": "mock-model",
            "messages": [{"role": "user", "content": "What is KAITO?"}],
        }
    )

    assert [node.text for node in response.source_nodes] == [
        "exact document",
        "close document",
    ]
