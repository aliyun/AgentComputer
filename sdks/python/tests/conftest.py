"""Design-derived v2 documents, not claimed as live Linux execution captures."""
from __future__ import annotations

import copy
import json
from pathlib import Path

import pytest


@pytest.fixture
def v2_documents():
    return json.loads((Path(__file__).parent / "contract" / "fixtures" / "execution-v2.json").read_text(encoding="utf-8"))


@pytest.fixture
def v2_capabilities(v2_documents):
    def make():
        return copy.deepcopy(v2_documents["capabilities"])
    return make


@pytest.fixture
def v2_result(v2_documents):
    def make(kind="shell", **changes):
        return {**copy.deepcopy(v2_documents[kind]), **changes}
    return make
