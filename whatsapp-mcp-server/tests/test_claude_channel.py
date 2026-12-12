"""Tests for the Claude Code channel watcher."""

import sqlite3
from datetime import UTC, datetime, timedelta

import anyio
import pytest
from mcp.shared.message import SessionMessage
from mcp.types import JSONRPCMessage, JSONRPCNotification

import claude_channel
from claude_channel import ChannelWatcher, IncomingMessage, build_notification_params, parse_allowlist


@pytest.fixture(autouse=True)
def no_lid_map(monkeypatch):
    monkeypatch.setattr(claude_channel.whatsapp, "WHATSMEOW_DB_PATH", "/nonexistent/whatsapp.db")
    monkeypatch.setattr(claude_channel.whatsapp, "get_sender_name", lambda jid: f"Name {jid}")


def _db():
    conn = sqlite3.connect(":memory:")
    conn.executescript(
        """
        CREATE TABLE chats (jid TEXT PRIMARY KEY, name TEXT);
        CREATE TABLE messages (
            id TEXT, chat_jid TEXT, sender TEXT, content TEXT, timestamp TIMESTAMP,
            is_from_me BOOLEAN, media_type TEXT, PRIMARY KEY (id, chat_jid)
        );
        """
    )
    return conn


def _insert(conn, mid, chat, sender, content, *, from_me=0, media=None, ts=None):
    ts = ts or datetime.now(UTC).isoformat(sep=" ", timespec="seconds")
    conn.execute(
        "INSERT INTO messages VALUES (?, ?, ?, ?, ?, ?, ?)",
        (mid, chat, sender, content, ts, from_me, media),
    )


class TestParseAllowlist:
    def test_star_allows_everything(self):
        assert parse_allowlist("123, *") is None

    def test_empty_allows_nothing(self):
        assert parse_allowlist("") == set()
        assert parse_allowlist(None) == set()

    def test_phone_numbers_expand_to_jid_forms(self):
        allowed = parse_allowlist("+55 (47) 99999-0000, 120363@g.us")
        assert "5547999990000" in allowed
        assert "5547999990000@s.whatsapp.net" in allowed
        assert "120363@g.us" in allowed

    def test_brazilian_mobile_matches_with_and_without_ninth_digit(self):
        assert "554999260830@s.whatsapp.net" in parse_allowlist("5549999260830")
        assert "5549999260830@s.whatsapp.net" in parse_allowlist("554999260830")
        assert parse_allowlist("551133334444") >= {"551133334444"}
        assert "5511933334444" not in parse_allowlist("551133334444")


class TestPollOnce:
    def test_first_poll_starts_from_now(self):
        conn = _db()
        _insert(conn, "old", "111@s.whatsapp.net", "111", "before start")
        watcher = ChannelWatcher(None)
        assert watcher.poll_once(conn) == []
        _insert(conn, "new", "111@s.whatsapp.net", "111", "after start")
        [params] = watcher.poll_once(conn)
        assert params["content"] == "after start"
        assert params["meta"]["chat_jid"] == "111@s.whatsapp.net"
        assert params["meta"]["message_id"] == "new"
        assert params["meta"]["sender_name"] == "Name 111"

    def test_skips_own_messages_backfill_status_and_reactions(self):
        conn = _db()
        watcher = ChannelWatcher(None)
        watcher.poll_once(conn)
        old = (datetime.now(UTC) - timedelta(days=3)).isoformat(sep=" ")
        _insert(conn, "a", "111@s.whatsapp.net", "111", "mine", from_me=1)
        _insert(conn, "b", "111@s.whatsapp.net", "111", "history sync", ts=old)
        _insert(conn, "c", "status@broadcast", "111", "status")
        _insert(conn, "d", "111@s.whatsapp.net", "111", "👍", media="reaction")
        _insert(conn, "e", "111@s.whatsapp.net", "111", "live")
        assert [p["meta"]["message_id"] for p in watcher.poll_once(conn)] == ["e"]

    def test_allowlist_filters_by_sender_or_chat(self):
        conn = _db()
        watcher = ChannelWatcher(parse_allowlist("111, 999@g.us"))
        watcher.poll_once(conn)
        _insert(conn, "a", "111@s.whatsapp.net", "111", "allowed dm")
        _insert(conn, "b", "222@s.whatsapp.net", "222", "stranger")
        _insert(conn, "c", "999@g.us", "333", "allowed group")
        _insert(conn, "d", "888@g.us", "111", "allowed sender in other group")
        assert [p["meta"]["message_id"] for p in watcher.poll_once(conn)] == ["a", "c", "d"]

    def test_message_is_sent_once(self):
        conn = _db()
        watcher = ChannelWatcher(None)
        watcher.poll_once(conn)
        _insert(conn, "a", "111@s.whatsapp.net", "111", "hi")
        assert len(watcher.poll_once(conn)) == 1
        assert watcher.poll_once(conn) == []


def test_media_message_is_labelled():
    msg = IncomingMessage(1, "m1", "999@g.us", "111", "", "2026-12-11 21:00:00-03:00", "image", "Team")
    params = build_notification_params(msg, None)
    assert params["content"] == "[image]"
    assert params["meta"]["media_type"] == "image"
    assert params["meta"]["chat_name"] == "Team"
    assert "sender_name" not in params["meta"]


async def test_forward_reads_signals_ready_on_initialized():
    ready = anyio.Event()
    src_send, src_recv = anyio.create_memory_object_stream(10)
    sink_send, sink_recv = anyio.create_memory_object_stream(10)
    note = JSONRPCNotification(jsonrpc="2.0", method="notifications/initialized")
    await src_send.send(SessionMessage(JSONRPCMessage(note)))
    await src_send.aclose()
    await claude_channel._forward_reads(src_recv, sink_send, ready)
    assert ready.is_set()
    assert (await sink_recv.receive()).message.root.method == "notifications/initialized"
