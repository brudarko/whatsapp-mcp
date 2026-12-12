"""Channel (newsletter) client calls to the bridge."""

import requests

import whatsapp


class _Resp:
    def __init__(self, status, body):
        self.status_code = status
        self.ok = 200 <= status < 300
        self._body = body
        self.text = str(body)

    def json(self):
        if isinstance(self._body, Exception):
            raise self._body
        return self._body


def _capture(monkeypatch, response):
    calls = []

    def fake_request(method, url, **kwargs):
        calls.append((method, url, kwargs))
        if isinstance(response, Exception):
            raise response
        return response

    monkeypatch.setattr(whatsapp.requests, "request", fake_request)
    monkeypatch.setattr(whatsapp, "_bridge_headers", lambda: {"Authorization": "Bearer t"})
    return calls


def test_list_channels_calls_bridge(monkeypatch):
    calls = _capture(monkeypatch, _Resp(200, {"success": True, "channels": [{"jid": "1@newsletter"}]}))

    result = whatsapp.list_channels()

    assert result["channels"][0]["jid"] == "1@newsletter"
    method, url, kwargs = calls[0]
    assert method == "GET" and url.endswith("/newsletters")
    assert kwargs["headers"] == {"Authorization": "Bearer t"}


def test_list_channel_messages_passes_paging(monkeypatch):
    calls = _capture(monkeypatch, _Resp(200, {"success": True, "messages": []}))

    whatsapp.list_channel_messages("1@newsletter", limit=5, before_server_id=99)

    assert calls[0][2]["params"] == {"jid": "1@newsletter", "count": 5, "before": 99}


def test_send_channel_message_payload(monkeypatch):
    calls = _capture(monkeypatch, _Resp(200, {"success": True, "message": "Posted"}))

    whatsapp.send_channel_message("1@newsletter", "Oi", "/tmp/x.jpg")

    method, url, kwargs = calls[0]
    assert method == "POST" and url.endswith("/newsletters/send")
    assert kwargs["json"] == {"jid": "1@newsletter", "message": "Oi", "media_path": "/tmp/x.jpg"}


def test_bridge_error_is_reported_as_failure(monkeypatch):
    _capture(monkeypatch, _Resp(403, {"message": "not an admin"}))

    result = whatsapp.send_channel_message("1@newsletter", "Oi")

    assert result == {"success": False, "message": "not an admin"}


def test_non_json_and_unreachable_bridge(monkeypatch):
    _capture(monkeypatch, _Resp(502, ValueError("no json")))
    assert whatsapp.list_channels()["success"] is False

    _capture(monkeypatch, requests.ConnectionError("down"))
    result = whatsapp.list_channels()
    assert result["success"] is False and "bridge" in result["message"]
