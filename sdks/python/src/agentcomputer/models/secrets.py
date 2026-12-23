"""Write-only Secrets metadata. Unknown response fields are never retained."""
import re
from datetime import datetime

from pydantic import BaseModel, ConfigDict, Field, StrictInt, StrictStr, field_validator


class SecretInfo(BaseModel):
    model_config = ConfigDict(extra="ignore", frozen=True)

    id: StrictStr = Field(min_length=1)
    name: StrictStr
    description: StrictStr
    version: StrictInt = Field(ge=1, le=9223372036854775807)
    created_at: StrictStr
    updated_at: StrictStr
    etag: StrictStr

    @field_validator("id", "name", "description", "created_at", "updated_at", "etag")
    @classmethod
    def valid_utf8(cls, value: str) -> str:
        try:
            value.encode("utf-8")
        except UnicodeEncodeError:
            raise ValueError("metadata must be valid UTF-8") from None
        return value

    @field_validator("name")
    @classmethod
    def valid_name(cls, value: str) -> str:
        if re.fullmatch(r"[a-z][a-z0-9_-]{0,127}", value) is None:
            raise ValueError("invalid secret name")
        return value

    @field_validator("description")
    @classmethod
    def valid_description(cls, value: str) -> str:
        if len(value.encode("utf-8")) > 1024:
            raise ValueError("secret description exceeds 1024 UTF-8 bytes")
        return value

    @field_validator("created_at", "updated_at")
    @classmethod
    def valid_timestamp(cls, value: str) -> str:
        if re.fullmatch(r"[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(?:\.[0-9]+)?(?:Z|\+00:00)", value) is None:
            raise ValueError("metadata time must be UTC RFC3339")
        try:
            datetime.strptime(value[:19], "%Y-%m-%dT%H:%M:%S")
        except ValueError:
            raise ValueError("invalid metadata time") from None
        return value

    @field_validator("etag")
    @classmethod
    def valid_etag(cls, value: str) -> str:
        if re.fullmatch(r'"[\x21\x23-\x7e\x80-\xff]+"', value) is None:
            raise ValueError("metadata ETag must be one exact strong tag")
        return value
