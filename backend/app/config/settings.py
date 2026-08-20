"""Environment-based deployment configuration.

All infrastructure settings come from environment variables / .env file.
No hard-coded infrastructure settings.
"""
from functools import lru_cache
from pydantic_settings import BaseSettings, SettingsConfigDict
from pydantic import Field


class Settings(BaseSettings):
    model_config = SettingsConfigDict(
        env_file=".env",
        env_file_encoding="utf-8",
        case_sensitive=False,
        extra="ignore",
    )

    # MQTT
    mqtt_host: str = Field(default="localhost", alias="MQTT_HOST")
    mqtt_port: int = Field(default=1883, alias="MQTT_PORT")
    mqtt_username: str | None = Field(default=None, alias="MQTT_USERNAME")
    mqtt_password: str | None = Field(default=None, alias="MQTT_PASSWORD")
    mqtt_keepalive: int = Field(default=60, alias="MQTT_KEEPALIVE")

    # Database
    database_url: str = Field(
        default="postgresql+psycopg2://iot:iot@localhost:5432/iot",
        alias="DATABASE_URL",
    )

    # API
    api_host: str = Field(default="0.0.0.0", alias="API_HOST")
    api_port: int = Field(default=8000, alias="API_PORT")
    api_auth_enabled: bool = Field(default=False, alias="API_AUTH_ENABLED")
    api_token: str | None = Field(default=None, alias="API_TOKEN")

    # Device topic namespace
    device_topic_prefix: str = Field(default="iotdevice", alias="DEVICE_TOPIC_PREFIX")

    # Status
    device_status_timeout: int = Field(default=60, alias="DEVICE_STATUS_TIMEOUT")

    # Home Assistant
    ha_discovery_enabled: bool = Field(default=True, alias="HA_DISCOVERY_ENABLED")
    ha_discovery_prefix: str = Field(default="homeassistant", alias="HA_DISCOVERY_PREFIX")

    # Logging
    log_level: str = Field(default="INFO", alias="LOG_LEVEL")

    # Architecture configuration file path
    architecture_config_path: str = Field(
        default="architecture.yaml", alias="ARCHITECTURE_CONFIG_PATH"
    )

    # Auto-discovery of unknown devices
    auto_discovery_enabled: bool = Field(default=True, alias="AUTO_DISCOVERY_ENABLED")

    # Telemetry retention (hours, 0 = disabled)
    telemetry_retention_hours: int = Field(default=0, alias="TELEMETRY_RETENTION_HOURS")


@lru_cache
def get_settings() -> Settings:
    return Settings()
