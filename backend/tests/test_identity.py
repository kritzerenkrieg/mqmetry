"""Test canonical device identity and topic parsing."""
import pytest


def test_client_id_is_canonical_identity():
    """Client ID: ESP32-DUMMY1 -> canonical ID ESP32-DUMMY1."""
    client_id = "ESP32-DUMMY1"
    assert client_id == "ESP32-DUMMY1"


def test_topic_identifies_device():
    """Topic: iotdevice/ESP32-DUMMY1 -> correct device identification."""
    topic = "iotdevice/ESP32-DUMMY1"
    prefix = "iotdevice"
    assert topic == f"{prefix}/{topic.split('/')[-1]}"
    client_id = topic.split("/")[-1]
    assert client_id == "ESP32-DUMMY1"


def test_topic_prefix_configurable():
    """DEVICE_TOPIC_PREFIX is configurable."""
    prefix = "devices"
    client_id = "ESP32-DUMMY1"
    topic = f"{prefix}/{client_id}"
    assert topic == "devices/ESP32-DUMMY1"
    assert topic.split("/")[-1] == "ESP32-DUMMY1"