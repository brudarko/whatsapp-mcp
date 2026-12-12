"""Message actions, polls, groups and channel extras: payloads and conversions."""

import shutil
import subprocess

import pytest

import actions
import main


@pytest.fixture
def calls(monkeypatch):
    recorded = []

    def fake_call(method, path, **kwargs):
        recorded.append((method, path, kwargs))
        return {"success": True, "message": "ok"}

    monkeypatch.setattr(actions, "_call", fake_call)
    return recorded


@pytest.mark.parametrize(
    ("invoke", "method", "path", "body"),
    [
        (
            lambda: main.delete_message("c", "m"),
            "POST",
            "/messages/delete",
            {"chat_jid": "c", "message_id": "m", "for_everyone": True},
        ),
        (
            lambda: main.delete_message("c", "m", False),
            "POST",
            "/messages/delete",
            {"chat_jid": "c", "message_id": "m", "for_everyone": False},
        ),
        (
            lambda: main.edit_message("c", "m", "novo"),
            "POST",
            "/messages/edit",
            {"chat_jid": "c", "message_id": "m", "message": "novo"},
        ),
        (
            lambda: main.forward_message("c", "m", "55119"),
            "POST",
            "/messages/forward",
            {"chat_jid": "c", "message_id": "m", "recipient": "55119"},
        ),
        (
            lambda: main.pin_message("c", "m"),
            "POST",
            "/messages/pin",
            {"chat_jid": "c", "message_id": "m", "pin": True, "duration": "7d"},
        ),
        (
            lambda: main.star_message("c", "m", False),
            "POST",
            "/messages/star",
            {"chat_jid": "c", "message_id": "m", "star": False},
        ),
        (
            lambda: main.send_location("r", -27.5, -48.5, "Casa"),
            "POST",
            "/send/location",
            {"recipient": "r", "latitude": -27.5, "longitude": -48.5, "name": "Casa", "address": ""},
        ),
        (
            lambda: main.send_contact("r", "Ana", "5511"),
            "POST",
            "/send/contact",
            {"recipient": "r", "name": "Ana", "phone": "5511"},
        ),
        (
            lambda: main.create_poll("r", "Q?", ["a", "b"]),
            "POST",
            "/polls/create",
            {"recipient": "r", "question": "Q?", "options": ["a", "b"], "selectable_count": 1},
        ),
        (
            lambda: main.create_poll("r", "Q?", ["a", "b"], True),
            "POST",
            "/polls/create",
            {"recipient": "r", "question": "Q?", "options": ["a", "b"], "selectable_count": 0},
        ),
        (
            lambda: main.vote_poll("c", "m", ["a"]),
            "POST",
            "/polls/vote",
            {"chat_jid": "c", "message_id": "m", "options": ["a"]},
        ),
        (lambda: main.create_group("G", ["5511"]), "POST", "/groups/create", {"name": "G", "participants": ["5511"]}),
        (
            lambda: main.update_group_participants("g", "add", ["5511"]),
            "POST",
            "/groups/participants",
            {"jid": "g", "action": "add", "participants": ["5511"]},
        ),
        (lambda: main.set_group_name("g", "N"), "POST", "/groups/name", {"jid": "g", "value": "N"}),
        (lambda: main.set_group_description("g", "D"), "POST", "/groups/description", {"jid": "g", "value": "D"}),
        (lambda: main.get_group_invite_link("g", True), "POST", "/groups/invite-link", {"jid": "g", "reset": True}),
        (lambda: main.leave_group("g"), "POST", "/groups/leave", {"jid": "g"}),
        (
            lambda: main.react_to_channel_post("ch", 7),
            "POST",
            "/newsletters/react",
            {"jid": "ch", "server_id": 7, "reaction": "👍"},
        ),
        (
            lambda: main.edit_channel_post("ch", "m", "t"),
            "POST",
            "/newsletters/edit",
            {"jid": "ch", "message_id": "m", "message": "t"},
        ),
        (lambda: main.delete_channel_post("ch", "m"), "POST", "/newsletters/delete", {"jid": "ch", "message_id": "m"}),
        (
            lambda: main.follow_channel("https://whatsapp.com/channel/X", False),
            "POST",
            "/newsletters/follow",
            {"channel": "https://whatsapp.com/channel/X", "follow": False},
        ),
        (lambda: main.create_channel("Canal"), "POST", "/newsletters/create", {"name": "Canal", "description": ""}),
    ],
)
def test_tools_send_expected_payloads(calls, invoke, method, path, body):
    assert invoke()["success"] is True
    assert calls == [(method, path, {"json": body})]


def test_get_requests_use_query_params(calls):
    main.get_group_info("g")
    main.list_groups()
    assert calls[0] == ("GET", "/groups/info", {"params": {"jid": "g"}})
    assert calls[1] == ("GET", "/groups", {})


def test_poll_results_names_voters(monkeypatch):
    monkeypatch.setattr(
        actions,
        "_call",
        lambda *_a, **_k: {
            "success": True,
            "question": "Q",
            "options": [{"option": "a", "count": 1, "voters": ["5511"]}],
            "votes": [{"voter": "5511"}],
        },
    )
    monkeypatch.setattr(main, "whatsapp_get_sender_name", lambda user: "Ana" if user == "5511" else user)

    result = main.get_poll_results("c", "m")

    assert result["options"][0]["voters"] == ["Ana"]
    assert "votes" not in result


def test_sticker_webp_is_sent_as_is(tmp_path, calls):
    webp = tmp_path / "s.webp"
    webp.write_bytes(b"RIFF\x00\x00\x00\x00WEBPVP8 ")

    main.send_sticker("r", str(webp))

    assert calls[0][2]["json"]["media_path"] == str(webp)


def test_converted_file_is_removed_after_send(tmp_path, monkeypatch, calls):
    converted = tmp_path / "converted.webp"
    converted.write_bytes(b"x")
    source = tmp_path / "s.png"
    source.write_bytes(b"\x89PNG")
    monkeypatch.setattr(actions, "to_sticker_webp", lambda _p: str(converted))

    main.send_sticker("r", str(source))

    assert calls[0][2]["json"]["media_path"] == str(converted)
    assert not converted.exists()


def test_conversion_error_is_reported(tmp_path, monkeypatch, calls):
    def boom(_p):
        raise ValueError("FFmpeg is required")

    monkeypatch.setattr(actions, "to_square_jpeg", boom)

    result = main.set_group_photo("g", str(tmp_path / "x.png"))

    assert result == {"success": False, "message": "FFmpeg is required"}
    assert calls == []


@pytest.mark.skipif(shutil.which("ffmpeg") is None, reason="ffmpeg not installed")
def test_real_conversions(tmp_path, monkeypatch):
    monkeypatch.setenv("WHATSAPP_MEDIA_ROOTS", str(tmp_path / "outbox"))
    source = tmp_path / "in.png"
    subprocess.run(
        ["ffmpeg", "-v", "error", "-f", "lavfi", "-i", "color=c=red:s=300x200", "-frames:v", "1", str(source)],
        check=True,
    )

    sticker = actions.to_sticker_webp(str(source))
    photo = actions.to_square_jpeg(str(source))

    assert sticker.startswith(str(tmp_path / "outbox"))
    assert actions._is_webp(sticker)
    assert actions._is_jpeg(photo)


def test_view_channel_media_document(tmp_path, monkeypatch):
    doc = tmp_path / "edital.txt"
    doc.write_text("Inscrições até sexta")
    monkeypatch.setattr(
        actions,
        "download_channel_media",
        lambda *_a: {"success": True, "path": str(doc), "media_type": "document", "filename": "edital.txt"},
    )

    result = main.view_channel_media("ch", 5)

    assert result["text"] == "Inscrições até sexta"
    assert result["filename"] == "edital.txt"


def test_view_channel_media_image(tmp_path, monkeypatch):
    img = tmp_path / "a.jpg"
    img.write_bytes(b"x")
    monkeypatch.setattr(
        actions, "download_channel_media", lambda *_a: {"success": True, "path": str(img), "media_type": "image"}
    )
    monkeypatch.setattr(main.media_preview, "render_preview", lambda *_a, **_k: (b"jpeg-bytes", "jpeg"))

    image = main.view_channel_media("ch", 5)

    assert image.to_image_content().mimeType == "image/jpeg"


def test_view_channel_media_passes_failure(monkeypatch):
    monkeypatch.setattr(actions, "download_channel_media", lambda *_a: {"success": False, "message": "no media"})

    assert main.view_channel_media("ch", 5) == {"success": False, "message": "no media"}
