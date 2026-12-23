"""Shared model configuration.

Output models accept fields a newer server adds (they land in
``model_extra``) but keep strict type checks on the fields this SDK knows.
"""

from __future__ import annotations

from pydantic import BaseModel, ConfigDict


class WireModel(BaseModel):
    model_config = ConfigDict(extra="allow", frozen=True)
