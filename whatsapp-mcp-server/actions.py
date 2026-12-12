"""Bridge calls for message actions, polls, groups and channel extras.

Every function returns a dict with at least ``success`` and ``message`` so MCP
tools can hand the result straight back to the client.
"""

import os
import shutil
import subprocess
import uuid
from pathlib import Path
from typing import Any

from whatsapp import _bridge_channel_call as _call

FFMPEG_TIMEOUT_SECONDS = 60


# --------------------------------------------------------------------- media


def outbox_dir() -> Path:
    """First allowed media root: converted files must live where the bridge may read them."""
    roots = os.getenv("WHATSAPP_MEDIA_ROOTS", "").strip()
    first = roots.split(os.pathsep)[0].strip() if roots else ""
    path = Path(os.path.expanduser(first or "~/.local/share/whatsapp-mcp/outbox"))
    path.mkdir(parents=True, exist_ok=True, mode=0o700)
    return path


def _ffmpeg_convert(source: str, suffix: str, filters: str, extra: list[str]) -> str:
    if not os.path.isfile(source):
        raise ValueError(f"File not found: {source}")
    if shutil.which("ffmpeg") is None:
        raise ValueError("FFmpeg is required to convert this image; install it or pass a ready file")
    dest = outbox_dir() / f"converted-{uuid.uuid4().hex}{suffix}"
    cmd = ["ffmpeg", "-v", "error", "-y", "-i", source, "-vf", filters, "-frames:v", "1", *extra, str(dest)]
    try:
        subprocess.run(cmd, check=True, capture_output=True, timeout=FFMPEG_TIMEOUT_SECONDS)
    except (subprocess.CalledProcessError, subprocess.TimeoutExpired) as exc:
        stderr = getattr(exc, "stderr", b"") or b""
        raise ValueError(f"Could not convert image: {stderr.decode(errors='replace').strip() or exc}") from exc
    return str(dest)


STICKER_FILTER = (
    "scale=512:512:force_original_aspect_ratio=decrease,format=rgba,pad=512:512:(ow-iw)/2:(oh-ih)/2:color=0x00000000"
)


def to_sticker_webp(source: str) -> str:
    """512x512 WebP with transparent padding, the format WhatsApp expects.

    Uses FFmpeg's libwebp encoder; FFmpeg builds without it (e.g. some
    Homebrew builds) fall back to rendering a PNG and encoding it with cwebp.
    """
    try:
        return _ffmpeg_convert(source, ".webp", STICKER_FILTER, ["-c:v", "libwebp", "-lossless", "0", "-q:v", "80"])
    except ValueError:
        if shutil.which("cwebp") is None:
            raise
    png = _ffmpeg_convert(source, ".png", STICKER_FILTER, [])
    dest = str(Path(png).with_suffix(".webp"))
    try:
        subprocess.run(
            ["cwebp", "-quiet", "-q", "80", png, "-o", dest],
            check=True,
            capture_output=True,
            timeout=FFMPEG_TIMEOUT_SECONDS,
        )
    except (subprocess.CalledProcessError, subprocess.TimeoutExpired) as exc:
        raise ValueError(f"Could not convert image to WebP: {exc}") from exc
    finally:
        os.unlink(png)
    return dest


def to_square_jpeg(source: str, size: int = 640) -> str:
    """Center-cropped square JPEG for group and channel photos."""
    filters = f"crop='min(iw,ih)':'min(iw,ih)',scale={size}:{size}"
    # Baseline 4:2:0 JPEG: WhatsApp rejects the 4:4:4 FFmpeg picks for PNG input.
    return _ffmpeg_convert(source, ".jpg", filters, ["-pix_fmt", "yuvj420p", "-q:v", "3"])


def _is_webp(path: str) -> bool:
    try:
        with open(path, "rb") as fh:
            head = fh.read(12)
    except OSError:
        return False
    return head[:4] == b"RIFF" and head[8:12] == b"WEBP"


def _is_jpeg(path: str) -> bool:
    try:
        with open(path, "rb") as fh:
            return fh.read(2) == b"\xff\xd8"
    except OSError:
        return False


def _with_converted(path: str, ready, convert, send) -> dict[str, Any]:
    converted = None
    try:
        if not ready(path):
            try:
                converted = convert(path)
            except ValueError as exc:
                return {"success": False, "message": str(exc)}
            path = converted
        return send(path)
    finally:
        if converted:
            try:
                os.unlink(converted)
            except OSError:
                pass


# ------------------------------------------------------------------ messages


def delete_message(chat_jid: str, message_id: str, for_everyone: bool) -> dict[str, Any]:
    payload = {"chat_jid": chat_jid, "message_id": message_id, "for_everyone": for_everyone}
    return _call("POST", "/messages/delete", json=payload)


def edit_message(chat_jid: str, message_id: str, message: str) -> dict[str, Any]:
    return _call("POST", "/messages/edit", json={"chat_jid": chat_jid, "message_id": message_id, "message": message})


def forward_message(chat_jid: str, message_id: str, recipient: str) -> dict[str, Any]:
    payload = {"chat_jid": chat_jid, "message_id": message_id, "recipient": recipient}
    return _call("POST", "/messages/forward", json=payload)


def pin_message(chat_jid: str, message_id: str, pin: bool, duration: str) -> dict[str, Any]:
    payload = {"chat_jid": chat_jid, "message_id": message_id, "pin": pin, "duration": duration}
    return _call("POST", "/messages/pin", json=payload)


def star_message(chat_jid: str, message_id: str, star: bool) -> dict[str, Any]:
    return _call("POST", "/messages/star", json={"chat_jid": chat_jid, "message_id": message_id, "star": star})


def send_location(recipient: str, latitude: float, longitude: float, name: str, address: str) -> dict[str, Any]:
    payload = {"recipient": recipient, "latitude": latitude, "longitude": longitude, "name": name, "address": address}
    return _call("POST", "/send/location", json=payload)


def send_contact(recipient: str, name: str, phone: str) -> dict[str, Any]:
    return _call("POST", "/send/contact", json={"recipient": recipient, "name": name, "phone": phone})


def send_sticker(recipient: str, media_path: str) -> dict[str, Any]:
    return _with_converted(
        media_path,
        _is_webp,
        to_sticker_webp,
        lambda path: _call("POST", "/send/sticker", json={"recipient": recipient, "media_path": path}),
    )


# --------------------------------------------------------------------- polls


def create_poll(recipient: str, question: str, options: list[str], selectable_count: int) -> dict[str, Any]:
    payload = {"recipient": recipient, "question": question, "options": options, "selectable_count": selectable_count}
    return _call("POST", "/polls/create", json=payload)


def vote_poll(chat_jid: str, message_id: str, options: list[str]) -> dict[str, Any]:
    return _call("POST", "/polls/vote", json={"chat_jid": chat_jid, "message_id": message_id, "options": options})


def poll_results(chat_jid: str, message_id: str) -> dict[str, Any]:
    return _call("GET", "/polls/results", params={"chat_jid": chat_jid, "message_id": message_id})


# -------------------------------------------------------------------- groups


def list_groups() -> dict[str, Any]:
    return _call("GET", "/groups")


def group_info(group_jid: str) -> dict[str, Any]:
    return _call("GET", "/groups/info", params={"jid": group_jid})


def create_group(name: str, participants: list[str]) -> dict[str, Any]:
    return _call("POST", "/groups/create", json={"name": name, "participants": participants})


def update_group_participants(group_jid: str, action: str, participants: list[str]) -> dict[str, Any]:
    payload = {"jid": group_jid, "action": action, "participants": participants}
    return _call("POST", "/groups/participants", json=payload)


def set_group_name(group_jid: str, name: str) -> dict[str, Any]:
    return _call("POST", "/groups/name", json={"jid": group_jid, "value": name})


def set_group_description(group_jid: str, description: str) -> dict[str, Any]:
    return _call("POST", "/groups/description", json={"jid": group_jid, "value": description})


def set_group_photo(group_jid: str, media_path: str) -> dict[str, Any]:
    return _with_converted(
        media_path,
        lambda _p: False,  # always normalise to a square JPEG
        to_square_jpeg,
        lambda path: _call("POST", "/groups/photo", json={"jid": group_jid, "media_path": path}),
    )


def group_invite_link(group_jid: str, reset: bool) -> dict[str, Any]:
    return _call("POST", "/groups/invite-link", json={"jid": group_jid, "reset": reset})


def leave_group(group_jid: str) -> dict[str, Any]:
    return _call("POST", "/groups/leave", json={"jid": group_jid})


# ------------------------------------------------------------------ channels


def react_to_channel_post(channel_jid: str, server_id: int, reaction: str) -> dict[str, Any]:
    payload = {"jid": channel_jid, "server_id": server_id, "reaction": reaction}
    return _call("POST", "/newsletters/react", json=payload)


def download_channel_media(channel_jid: str, server_id: int) -> dict[str, Any]:
    return _call("POST", "/newsletters/media", json={"jid": channel_jid, "server_id": server_id})


def edit_channel_post(channel_jid: str, message_id: str, message: str) -> dict[str, Any]:
    payload = {"jid": channel_jid, "message_id": message_id, "message": message}
    return _call("POST", "/newsletters/edit", json=payload)


def delete_channel_post(channel_jid: str, message_id: str) -> dict[str, Any]:
    return _call("POST", "/newsletters/delete", json={"jid": channel_jid, "message_id": message_id})


def follow_channel(channel: str, follow: bool) -> dict[str, Any]:
    return _call("POST", "/newsletters/follow", json={"channel": channel, "follow": follow})


def create_channel(name: str, description: str, picture_path: str) -> dict[str, Any]:
    if not picture_path:
        return _call("POST", "/newsletters/create", json={"name": name, "description": description})
    return _with_converted(
        picture_path,
        _is_jpeg,
        to_square_jpeg,
        lambda path: _call(
            "POST", "/newsletters/create", json={"name": name, "description": description, "picture_path": path}
        ),
    )
