from __future__ import annotations

from pydantic import StrictStr

from ._base import WireModel

__all__ = ["HealthInfo", "LanguagesInfo"]


class HealthInfo(WireModel):
    """``GET /health``. Only says the process answers HTTP: the token is not
    checked and neither the Computer nor any browser is probed."""

    status: StrictStr


class LanguagesInfo(WireModel):
    """``GET /languages``. ``mode`` is an open string (local,
    local-restricted, docker today). A server with no runtime reports
    ``"languages": null``, which is normalised to ``[]``."""

    languages: list[StrictStr]
    mode: StrictStr
