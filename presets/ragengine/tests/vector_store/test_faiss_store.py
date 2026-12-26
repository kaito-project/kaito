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
import os
from tempfile import TemporaryDirectory
from unittest.mock import patch

import pytest
from fastapi import HTTPException

from ragengine.embedding.base import BaseEmbeddingModel
from ragengine.models import Document
from ragengine.tests.vector_store.test_base_store import BaseVectorStoreTest
from ragengine.vector_store.faiss_store import FaissVectorStoreHandler


class UnitEmbedding(BaseEmbeddingModel):
    """The same unit vector for every text, so no embedding model is needed."""

    def get_embedding_dimension(self) -> int:
        return 2

    def _get_text_embedding(self, text: str) -> list[float]:
        return [1.0, 0.0]

    def _get_query_embedding(self, query: str) -> list[float]:
        return self._get_text_embedding(query)


class TestFaissVectorStore(BaseVectorStoreTest):
    """Test implementation for FAISS vector store."""

    @pytest.fixture
    def vector_store_manager(self, init_embed_manager):
        with TemporaryDirectory() as temp_dir:
            print(f"Saving temporary test storage at: {temp_dir}")
            os.environ["PERSIST_DIR"] = temp_dir
            yield FaissVectorStoreHandler(init_embed_manager)

    @pytest.mark.asyncio
    async def check_indexed_documents(self, vector_store_manager):
        expected_output_1 = [
            Document(
                doc_id="",
                text="First document in index1",
                metadata={"type": "text"},
                hash_value="1e64a170be48c45efeaa8667ab35919106da0489ec99a11d0029f2842db133aa",
                is_truncated=False,
            )
        ]
        expected_output_2 = [
            Document(
                doc_id="",
                text="First document in index2",
                metadata={"type": "text"},
                hash_value="a222f875b83ce8b6eb72b3cae278b620de9bcc7c6b73222424d3ce979d1a463b",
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
        """Override this in implementation-specific test classes."""
        return 0.5795239210128784


@pytest.mark.asyncio
async def test_update_document_failure_keeps_the_stored_documents():
    """Documents survive an update whose embedding fails, even when it fails after
    the first document of the request, and a retry updates all of them."""
    handler = FaissVectorStoreHandler(UnitEmbedding())
    old_texts = ["First document", "Second document"]
    doc_ids = await handler.index_documents(
        "test_index", [Document(text=text) for text in old_texts]
    )
    updates = [
        Document(doc_id=doc_ids[0], text="First document v2"),
        Document(doc_id=doc_ids[1], text="Second document v2"),
    ]

    embed = UnitEmbedding._get_text_embedding

    def fail_on_second_document(self, text):
        if text.startswith("Second"):
            raise RuntimeError("boom")
        return embed(self, text)

    with (
        patch.object(UnitEmbedding, "_get_text_embedding", fail_on_second_document),
        pytest.raises(HTTPException) as exc_info,
    ):
        await handler.update_documents("test_index", updates)

    assert exc_info.value.status_code == 500
    listed = await handler.list_documents_in_index("test_index", limit=10, offset=0)
    assert {doc.text for doc in listed.documents} == set(old_texts)
    assert (await handler.retrieve("test_index", "First document"))["count"] == 2

    result = await handler.update_documents("test_index", updates)
    assert result["updated_documents"] == updates
    listed = await handler.list_documents_in_index("test_index", limit=10, offset=0)
    assert {doc.text for doc in listed.documents} == {doc.text for doc in updates}
    result = await handler.update_documents("test_index", updates)
    assert result["unchanged_documents"] == updates


@pytest.mark.asyncio
async def test_requests_that_create_the_same_index_keep_all_documents():
    """Requests that find the index missing at the same time all end up in it."""
    handler = FaissVectorStoreHandler(UnitEmbedding())
    texts = [f"Document {i}" for i in range(4)]

    doc_ids = await asyncio.gather(
        *(
            handler.index_documents("test_index", [Document(text=text)])
            for text in texts
        )
    )

    listed = await handler.list_documents_in_index("test_index", limit=10, offset=0)
    assert sorted(doc.text for doc in listed.documents) == texts
    assert {doc.doc_id for doc in listed.documents} == {ids[0] for ids in doc_ids}


@pytest.mark.asyncio
async def test_index_documents_during_load_keeps_the_loaded_documents(tmp_path):
    """Documents sent while the index is still loading are added to it."""
    handler = FaissVectorStoreHandler(UnitEmbedding())
    await handler.index_documents("test_index", [Document(text="Saved document")])
    await handler.persist("test_index", str(tmp_path))
    await handler.delete_index("test_index")

    await asyncio.gather(
        handler.load("test_index", str(tmp_path), overwrite=False),
        handler.index_documents("test_index", [Document(text="New document")]),
    )

    listed = await handler.list_documents_in_index("test_index", limit=10, offset=0)
    assert sorted(doc.text for doc in listed.documents) == [
        "New document",
        "Saved document",
    ]
