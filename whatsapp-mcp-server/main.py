import os
import signal
import sys
import tempfile
from typing import Annotated, Any

from mcp.server.fastmcp import FastMCP, Image
from pydantic import Field

import actions
import document_reader
import media_preview
import transcription
from mcp_config import resolve_host, resolve_port, resolve_transport
from parent_watchdog import install_stdio_parent_watchdog
from whatsapp import (
    MESSAGES_DB_PATH,
    msg_to_dict,
)
from whatsapp import (
    download_media as whatsapp_download_media,
)
from whatsapp import (
    get_chat as whatsapp_get_chat,
)
from whatsapp import (
    get_contact_chats as whatsapp_get_contact_chats,
)
from whatsapp import (
    get_direct_chat_by_contact as whatsapp_get_direct_chat_by_contact,
)
from whatsapp import (
    get_last_interaction as whatsapp_get_last_interaction,
)
from whatsapp import (
    get_message_context as whatsapp_get_message_context,
)
from whatsapp import (
    get_sender_name as whatsapp_get_sender_name,
)
from whatsapp import (
    list_channel_messages as whatsapp_list_channel_messages,
)
from whatsapp import (
    list_channels as whatsapp_list_channels,
)
from whatsapp import (
    list_chats as whatsapp_list_chats,
)
from whatsapp import (
    list_messages as whatsapp_list_messages,
)
from whatsapp import (
    mark_messages_read as whatsapp_mark_messages_read,
)
from whatsapp import (
    search_contacts as whatsapp_search_contacts,
)
from whatsapp import (
    send_audio_message as whatsapp_audio_voice_message,
)
from whatsapp import (
    send_channel_message as whatsapp_send_channel_message,
)
from whatsapp import (
    send_file as whatsapp_send_file,
)
from whatsapp import (
    send_message as whatsapp_send_message,
)
from whatsapp import (
    send_reaction as whatsapp_send_reaction,
)
from whatsapp import (
    stored_filename as whatsapp_stored_filename,
)

# Initialize FastMCP server. Env-var handling is deferred to the __main__ block
# so importing this module never parses env vars or exits the process.
mcp = FastMCP("whatsapp")

PreviewDimension = Annotated[
    int,
    Field(
        strict=True,
        ge=media_preview.MIN_MAX_DIMENSION,
        le=media_preview.MAX_MAX_DIMENSION,
        description="Longest preview edge in pixels; must be an integer from 1 to 2048.",
    ),
]


@mcp.tool()
def search_contacts(query: str) -> list[dict[str, Any]]:
    """Search WhatsApp contacts by name or phone number.

    Args:
        query: Search term to match against contact names or phone numbers
    """
    contacts = whatsapp_search_contacts(query)
    return contacts


@mcp.tool()
def get_contact(
    identifier: str | None = None,
    phone_number: str | None = None,
    phone: str | None = None,
) -> dict[str, Any]:
    """Look up a WhatsApp contact by phone number, LID, or full JID.

    Automatically detects the identifier type and queries appropriately.

    Args:
        identifier: Phone number, LID, or full JID. Examples:
                    - "12025551234" (phone number)
                    - "35047067385985" (LID - numeric)
                    - "12025551234@s.whatsapp.net" (phone JID)
                    - "184125298348272@lid" (LID JID)
        phone_number: Backward-compatible alias for `identifier`.
        phone: Backward-compatible alias for `identifier` (matches README parameter name).

    Returns:
        Dictionary with jid, name, display_name, is_lid, and resolved status
    """
    if identifier is None:
        identifier = phone_number
    if identifier is None:
        identifier = phone
    if identifier is None:
        raise ValueError("Missing required argument: identifier (or phone_number / phone)")

    identifier = identifier.strip()
    if not identifier:
        raise ValueError("identifier must be non-empty")

    # Detect identifier type and normalize to JID.
    bare_numeric_digits: str | None = None
    if "@" in identifier:
        # Already a JID - use as-is
        jid = identifier
        is_lid = jid.endswith("@lid") or jid.split("@", 1)[-1] == "lid"
    else:
        digits = "".join(c for c in identifier if c.isdigit())
        if digits:
            # LIDs can overlap phone-number lengths, so bare numeric inputs try phone first.
            jid = f"{digits}@s.whatsapp.net"
            is_lid = False
            if identifier.isdigit():
                bare_numeric_digits = digits
        else:
            # Non-numeric and not a JID; try as-is.
            jid = identifier
            is_lid = False

    jid_user = jid.split("@", 1)[0]

    display_name: str | None = None
    resolved = False

    # Prefer chats table lookup via get_chat (works for both phone and LID contacts).
    candidates: list[tuple[str, bool]] = [(jid, is_lid)]
    if bare_numeric_digits:
        candidates.append((f"{bare_numeric_digits}@lid", True))

    chat = None
    for candidate_jid, candidate_is_lid in candidates:
        chat = whatsapp_get_chat(candidate_jid, include_last_message=False)
        if chat:
            jid = candidate_jid
            is_lid = candidate_is_lid
            jid_user = jid.split("@", 1)[0]
            break

    if chat and chat.get("name"):
        display_name = chat["name"]
        resolved = display_name not in (jid, jid_user)
    else:
        # Fallback: best-effort sender-name resolution (may use fuzzy LIKE lookup).
        display_name = whatsapp_get_sender_name(jid)
        resolved = display_name not in (jid, jid_user, identifier)

    return {
        "identifier": identifier,
        "jid": jid,
        "phone_number": jid_user if not is_lid else None,
        "lid": jid_user if is_lid else None,
        "name": display_name if resolved else jid_user,
        "display_name": display_name,
        "is_lid": is_lid,
        "resolved": resolved,
    }


@mcp.tool()
def list_messages(
    after: str | None = None,
    before: str | None = None,
    sender_phone_number: str | None = None,
    chat_jid: str | None = None,
    query: str | None = None,
    limit: int = 50,
    page: int = 0,
    include_context: bool = True,
    context_before: int = 1,
    context_after: int = 1,
    sort_by: str = "newest",
) -> list[dict[str, Any]]:
    """Get WhatsApp messages matching specified criteria with optional context.

    Each message includes sender_display showing "Name (phone)" for easy identification.

    Args:
        after: ISO-8601 date string (e.g., "2026-01-01" or "2026-01-01T09:00:00")
        before: ISO-8601 date string (e.g., "2026-01-09" or "2026-01-09T18:00:00")
        sender_phone_number: Phone number to filter by sender (e.g., "12025551234")
        chat_jid: Chat JID to filter by (e.g., "12025551234@s.whatsapp.net" or group JID)
        query: Search term to filter messages by content
        limit: Max messages to return (default 50, max 500)
        page: Page number for pagination (default 0)
        include_context: Include surrounding messages for context (default True)
        context_before: Messages to include before each match (default 1)
        context_after: Messages to include after each match (default 1)
        sort_by: "newest" (default, most recent first) or "oldest" (chronological)
    """
    # Cap limit at 500 to prevent excessive queries
    limit = max(1, min(limit, 500))
    page = max(0, page)
    messages = whatsapp_list_messages(
        after=after,
        before=before,
        sender_phone_number=sender_phone_number,
        chat_jid=chat_jid,
        query=query,
        limit=limit,
        page=page,
        include_context=include_context,
        context_before=context_before,
        context_after=context_after,
        sort_by=sort_by,
    )
    return messages


@mcp.tool()
def list_chats(
    query: str | None = None,
    limit: int = 50,
    page: int = 0,
    include_last_message: bool = True,
    sort_by: str = "last_active",
) -> list[dict[str, Any]]:
    """Get WhatsApp chats matching specified criteria.

    Args:
        query: Search term to filter chats by name or JID
        limit: Max chats to return (default 50, max 200)
        page: Page number for pagination (default 0)
        include_last_message: Include the last message in each chat (default True)
        sort_by: "last_active" (default, most recent first) or "name" (alphabetical)

    Returns:
        Chat dictionaries with jid, name, is_group, last_message_time, last_message,
        last_sender, last_is_from_me, last_read_time and unread. `last_read_time` is
        how far the chat has been read on any device (null if never reported); `unread`
        is true when the last message is inbound and newer than that marker, so chats
        already read on the phone are not reported as unread. Numeric fallback names
        are resolved from local contacts when possible, even while the bridge is offline.
    """
    # Cap limit at 200 to prevent excessive queries
    limit = max(1, min(limit, 200))
    page = max(0, page)
    chats = whatsapp_list_chats(
        query=query, limit=limit, page=page, include_last_message=include_last_message, sort_by=sort_by
    )
    return chats


@mcp.tool()
def get_chat(chat_jid: str, include_last_message: bool = True) -> dict[str, Any]:
    """Get WhatsApp chat metadata by JID.

    Args:
        chat_jid: The JID of the chat to retrieve
        include_last_message: Whether to include the last message (default True)

    Returns:
        Chat dictionary — same shape as list_chats, including last_read_time and unread.
    """
    chat = whatsapp_get_chat(chat_jid, include_last_message)
    return chat


@mcp.tool()
def get_direct_chat_by_contact(sender_phone_number: str) -> dict[str, Any]:
    """Get WhatsApp chat metadata by sender phone number.

    Args:
        sender_phone_number: The phone number to search for
    """
    chat = whatsapp_get_direct_chat_by_contact(sender_phone_number)
    return chat


@mcp.tool()
def get_contact_chats(jid: str, limit: int = 20, page: int = 0) -> list[dict[str, Any]]:
    """Get all WhatsApp chats involving the contact.

    Args:
        jid: The contact's JID to search for
        limit: Maximum number of chats to return (default 20)
        page: Page number for pagination (default 0)
    """
    limit = max(1, min(limit, 200))
    page = max(0, page)
    chats = whatsapp_get_contact_chats(jid, limit, page)
    return chats


@mcp.tool()
def get_last_interaction(jid: str) -> dict[str, Any]:
    """Get most recent WhatsApp message involving the contact.

    Args:
        jid: The JID of the contact to search for

    Returns:
        Message dictionary with id, timestamp, sender, content, etc. or empty dict if not found.
    """
    message = whatsapp_get_last_interaction(jid)
    return message if message else {}


@mcp.tool()
def get_message_context(message_id: str, before: int = 5, after: int = 5) -> dict[str, Any]:
    """Get context around a specific WhatsApp message.

    Args:
        message_id: The ID of the message to get context for
        before: Number of messages to include before the target message (default 5)
        after: Number of messages to include after the target message (default 5)
    """
    context = whatsapp_get_message_context(message_id, before, after)
    return {
        "message": msg_to_dict(context.message),
        "before": [msg_to_dict(message) for message in context.before],
        "after": [msg_to_dict(message) for message in context.after],
    }


@mcp.tool()
def send_message(
    recipient: str,
    message: str,
    quoted_message_id: str = "",
    quoted_sender_jid: str = "",
    quoted_content: str = "",
    mentions: list[str] | None = None,
) -> dict[str, Any]:
    """Send a WhatsApp message to a person or group. For group chats use the JID.

    Args:
        recipient: The recipient - either a phone number with country code but no + or other symbols,
                 or a JID (e.g., "123456789@s.whatsapp.net" or a group JID like "123456789@g.us")
        message: The message text to send
        quoted_message_id: ID of the message to reply to (optional). When set, the sent
                           message will appear as a quoted reply in WhatsApp.
        quoted_sender_jid: Full JID of the author of the quoted message. Required for
                           group replies so WhatsApp renders the correct attribution.
        quoted_content: Text content of the quoted message, used for the reply preview.
                        Only plain text is supported; media previews are not included.
        mentions: Users to @-mention, as phone numbers with country code but no + (e.g.
                  ["420601234567"]) or JIDs. For each entry the message text must contain
                  a matching "@<number>" token (e.g. "hi @420601234567"), otherwise the
                  mention won't render on recipients' devices. Only meaningful in groups.

    Returns:
        A dictionary containing success status and a status message
    """
    # Validate input
    if not recipient:
        return {"success": False, "message": "Recipient must be provided"}

    # Call the whatsapp_send_message function with the unified recipient parameter
    success, status_message = whatsapp_send_message(
        recipient, message, quoted_message_id, quoted_sender_jid, quoted_content, mentions
    )
    return {"success": success, "message": status_message}


@mcp.tool()
def send_reaction(
    recipient: str,
    message_id: str,
    emoji: str,
    from_me: bool = False,
    sender_jid: str = "",
) -> dict[str, Any]:
    """Send (or remove) a reaction to a WhatsApp message.

    Args:
        recipient: The chat JID the message belongs to (e.g., "12025551234@s.whatsapp.net"
                   or a group JID like "123456789@g.us")
        message_id: The ID of the message to react to
        emoji: The reaction emoji (e.g., "👍"). Pass an empty string to remove the reaction.
        from_me: Whether the original message was sent by the current user (default False)
        sender_jid: JID of the original message sender — required for group messages when
                    from_me is False so the bridge can build the correct WhatsApp key

    Returns:
        A dictionary containing success status and a status message
    """
    success, status_message = whatsapp_send_reaction(recipient, message_id, emoji, from_me, sender_jid)
    return {"success": success, "message": status_message}


@mcp.tool()
def mark_messages_read(
    message_ids: list[str],
    chat_jid: str,
    sender_jid: str = "",
    timestamp: str | None = None,
) -> dict[str, Any]:
    """Mark selected WhatsApp messages as read and send read receipts.

    This is an explicit external side effect. All message IDs must belong to the
    same chat and sender.

    Args:
        message_ids: IDs of the messages to mark as read
        chat_jid: JID of the chat containing the messages
        sender_jid: JID or bare phone number of the original sender; required for groups
        timestamp: Optional RFC 3339 read timestamp; defaults to the current time

    Returns:
        A dictionary containing success status and a status message
    """
    success, status_message = whatsapp_mark_messages_read(message_ids, chat_jid, sender_jid, timestamp)
    return {"success": success, "message": status_message}


@mcp.tool()
def send_file(recipient: str, media_path: str, caption: str = "") -> dict[str, Any]:
    """Send a file (image, video, document) via WhatsApp, optionally with a caption.

    When `caption` is provided, the file and text arrive as a single
    attachment-with-caption message (one bubble in the WA UI), instead of
    needing a separate follow-up send_message call. For group chats use the JID.

    Args:
        recipient: Either a phone number with country code (no + or symbols),
                 or a JID (e.g., "123456789@s.whatsapp.net" or "123456789@g.us")
        media_path: Absolute path to the media file (image, video, document)
        caption: Optional text rendered with the file as a caption. Omit for a
                 bare attachment.

    Returns:
        A dictionary containing success status and a status message
    """

    # Call the whatsapp_send_file function
    success, status_message = whatsapp_send_file(recipient, media_path, caption)
    return {"success": success, "message": status_message}


@mcp.tool()
def send_audio_message(recipient: str, media_path: str) -> dict[str, Any]:
    """Send any audio file as a WhatsApp audio message to the specified recipient. For group messages use the JID. If it errors due to ffmpeg not being installed, use send_file instead.

    Args:
        recipient: The recipient - either a phone number with country code but no + or other symbols,
                 or a JID (e.g., "123456789@s.whatsapp.net" or a group JID like "123456789@g.us")
        media_path: The absolute path to the audio file to send (will be converted to Opus .ogg if it's not a .ogg file)

    Returns:
        A dictionary containing success status and a status message
    """
    success, status_message = whatsapp_audio_voice_message(recipient, media_path)
    return {"success": success, "message": status_message}


@mcp.tool()
def download_media(message_id: str, chat_jid: str) -> dict[str, Any]:
    """Download media from a WhatsApp message and get the local file path.

    Args:
        message_id: The ID of the message containing the media
        chat_jid: The JID of the chat containing the message

    Returns:
        A dictionary containing success status, a status message, and the file path if successful
    """
    file_path = whatsapp_download_media(message_id, chat_jid)

    if file_path:
        return {"success": True, "message": "Media downloaded successfully", "file_path": file_path}
    else:
        return {"success": False, "message": "Failed to download media"}


@mcp.tool()
def view_media(
    message_id: str,
    chat_jid: str,
    max_dimension: PreviewDimension = media_preview.DEFAULT_MAX_DIMENSION,
) -> Any:
    """View the media of a WhatsApp message as an image.

    download_media only returns a local file path, which a client without
    filesystem access cannot open. This returns the picture itself instead.
    Videos return their first frame, which is enough to tell what was sent.
    Both are downscaled so a single photo cannot flood the context. Voice notes
    are not images — use transcribe_audio or read the transcript from the
    message content with list_messages.

    Args:
        message_id: The ID of the message containing the media
        chat_jid: The JID of the chat containing the message
        max_dimension: Longest edge of the returned image in pixels (default 1024)

    Returns:
        Image content on success, otherwise a dictionary explaining why not
    """
    try:
        media_preview.validate_max_dimension(max_dimension)
    except media_preview.PreviewError as exc:
        return {"success": False, "message": str(exc)}

    file_path = whatsapp_download_media(message_id, chat_jid)
    if not file_path:
        return {"success": False, "message": "Failed to download media"}

    with tempfile.TemporaryDirectory() as work_dir:
        try:
            data, image_format = media_preview.render_preview(file_path, max_dimension=max_dimension, work_dir=work_dir)
        except media_preview.PreviewError as exc:
            return {"success": False, "message": str(exc), "file_path": file_path}

    return Image(data=data, format=image_format)


@mcp.tool()
def transcribe_audio(message_id: str, chat_jid: str, force: bool = False) -> dict[str, Any]:
    """Transcribe a WhatsApp voice note and return its text.

    Runs whisper.cpp locally by default, or sends audio to the operator's
    configured OpenAI-compatible endpoint. The transcript is also written into
    the message's empty content field, so afterwards it is readable through list_messages by any
    client — including one with no filesystem access — without transcribing
    again.

    Call this for a voice note whose content field is still empty. Requires
    whisper.cpp, FFmpeg, and WHISPER_MODEL for the default provider; alternatively
    configure WHATSAPP_TRANSCRIPTION_PROVIDER=openai_compatible, URL and MODEL.

    Args:
        message_id: The ID of the message containing the voice note
        chat_jid: The JID of the chat containing the message
        force: Transcribe again even when a transcript is already stored

    Returns:
        A dictionary with success status and the transcript
    """
    if not force:
        existing = transcription.stored_transcript(MESSAGES_DB_PATH, message_id, chat_jid)
        if existing:
            return {"success": True, "message": "Transcript already stored", "transcript": existing}

    # WhatsApp expires media server-side after a few weeks, so the file has to
    # be on disk. This is a no-op when the bridge already downloaded it.
    file_path = whatsapp_download_media(message_id, chat_jid)
    if not file_path:
        return {
            "success": False,
            "message": (
                "Could not obtain the audio file. WhatsApp expires media after a while, "
                "so an old voice note may no longer be downloadable."
            ),
        }
    if not transcription.is_audio(file_path):
        return {
            "success": False,
            "message": "This message is not audio. Use download_media instead.",
            "file_path": file_path,
        }

    try:
        provider = transcription.provider_name()
        model = transcription.configured_model(provider)
        with tempfile.TemporaryDirectory() as work_dir:
            text = transcription.transcribe_file(file_path, work_dir, model=model, provider=provider)
    except transcription.TranscriptionError as exc:
        return {"success": False, "message": str(exc)}

    if not transcription.store_transcript(MESSAGES_DB_PATH, message_id, chat_jid, text, model, provider=provider):
        # The words are worth returning even when the row could not be updated,
        # but say so: without the row, list_messages will not show them.
        return {
            "success": True,
            "message": "Transcribed, but the transcript could not be stored on the message row",
            "transcript": text,
        }

    return {
        "success": True,
        "message": "Transcribed",
        "transcript": f"{transcription.label(model, provider)}{text}",
    }


@mcp.tool()
def read_document(
    message_id: str,
    chat_jid: str,
    max_chars: int = document_reader.DEFAULT_MAX_CHARS,
    include_page_images: bool = True,
) -> Any:
    """Read the text of a document sent in WhatsApp (PDF, DOCX, XLSX, PPTX, TXT, CSV...).

    Use this instead of download_media whenever you need what a document says:
    download_media only returns a file path that clients without filesystem
    access cannot open. PDF pages with no text layer (scans, photos of paper,
    ID cards) come back as page images so they can still be read; for those,
    read the numbers from the image rather than guessing.

    Args:
        message_id: The ID of the message containing the document
        chat_jid: The JID of the chat containing the message
        max_chars: Maximum characters of text to return (default 20000, max 200000)
        include_page_images: Return images of PDF pages that have no text layer (default true, up to 3 pages)

    Returns:
        A dictionary with the extracted text, followed by page images when a PDF page is image-only
    """
    try:
        document_reader.validate_max_chars(max_chars)
    except document_reader.DocumentError as exc:
        return {"success": False, "message": str(exc)}

    file_path = whatsapp_download_media(message_id, chat_jid)
    if not file_path:
        return {
            "success": False,
            "message": (
                "Could not obtain the file. WhatsApp expires media after a while, "
                "so an old document may no longer be downloadable."
            ),
        }

    try:
        doc = document_reader.read_document(file_path, max_chars=max_chars, render_image_pages=include_page_images)
    except document_reader.DocumentError as exc:
        return {"success": False, "message": str(exc), "file_path": file_path}

    result: dict[str, Any] = {
        "success": True,
        "file_name": whatsapp_stored_filename(message_id, chat_jid) or os.path.basename(file_path),
        "text": doc.text,
        "truncated": doc.truncated,
    }
    if doc.page_count is not None:
        result["page_count"] = doc.page_count
    if doc.image_only_pages:
        result["image_only_pages"] = doc.image_only_pages
        result["note"] = (
            "Some pages have no text layer; their images follow."
            if doc.page_images
            else "Some pages have no text layer; call again with include_page_images=true to see them."
        )
    if not doc.page_images:
        return result
    return [result, *(Image(data=png, format="png") for _page, png in doc.page_images)]


@mcp.tool()
def list_channels() -> dict[str, Any]:
    """List the WhatsApp channels (newsletters) this account follows or administers.

    Each channel has its JID (needed by the other channel tools), name,
    description, subscriber count, the account's role and can_post (true for
    admin/owner). Channels are fetched live from WhatsApp.

    Returns:
        A dictionary with success status and a list of channels
    """
    return whatsapp_list_channels()


@mcp.tool()
def list_channel_messages(channel_jid: str, limit: int = 20, before_server_id: int = 0) -> dict[str, Any]:
    """Read recent posts of a WhatsApp channel (newsletter), newest first.

    Posts are fetched live from WhatsApp; they are not in list_messages. Each
    post has its server_id, timestamp, text or caption, media_type/filename,
    views and reaction counts.

    Args:
        channel_jid: Channel JID from list_channels (e.g. "120363...@newsletter")
        limit: Number of posts to return (default 20, max 100)
        before_server_id: Page back: only return posts older than this server_id

    Returns:
        A dictionary with success status and the channel's posts
    """
    return whatsapp_list_channel_messages(channel_jid, limit, before_server_id)


@mcp.tool()
def send_channel_message(channel_jid: str, message: str = "", media_path: str = "") -> dict[str, Any]:
    """Post to a WhatsApp channel (newsletter) this account administers.

    Posts go to every follower of the channel, so confirm the exact text with
    the user before calling. Only admins and owners can post (see can_post in
    list_channels). Media can be an image, video or document; message becomes
    its caption. media_path follows the same allowed-folder rules as send_file.

    Args:
        channel_jid: Channel JID from list_channels (e.g. "120363...@newsletter")
        message: Text of the post, or caption when media_path is given
        media_path: Optional absolute path to an image, video or document

    Returns:
        A dictionary with success status, a status message and the post's IDs
    """
    return whatsapp_send_channel_message(channel_jid, message, media_path)


# --------------------------------------------------------------------------
# Message actions


@mcp.tool()
def delete_message(chat_jid: str, message_id: str, for_everyone: bool = True) -> dict[str, Any]:
    """Delete a WhatsApp message, for everyone or only for this account.

    for_everyone=True revokes the message on every participant's phone. That
    works for this account's own messages (WhatsApp limits this to roughly two
    days after sending) and, in groups where the account is admin, for other
    people's messages. for_everyone=False hides it only on this account's
    devices. Irreversible: confirm with the user first.

    Args:
        chat_jid: JID of the chat containing the message (from list_messages)
        message_id: ID of the message
        for_everyone: True to delete for everyone, False to delete only for me

    Returns:
        A dictionary with success status and a status message
    """
    return actions.delete_message(chat_jid, message_id, for_everyone)


@mcp.tool()
def edit_message(chat_jid: str, message_id: str, message: str) -> dict[str, Any]:
    """Edit the text of a message this account sent (WhatsApp allows up to 15 minutes after sending).

    Args:
        chat_jid: JID of the chat containing the message
        message_id: ID of the message to edit
        message: The new text

    Returns:
        A dictionary with success status and a status message
    """
    return actions.edit_message(chat_jid, message_id, message)


@mcp.tool()
def forward_message(chat_jid: str, message_id: str, recipient: str) -> dict[str, Any]:
    """Forward a message (text, image, video, audio, document or sticker) to another chat.

    The copy shows the "Forwarded" label, like forwarding in the app.

    Args:
        chat_jid: JID of the chat the original message is in
        message_id: ID of the message to forward
        recipient: Phone number with country code (digits only) or a JID

    Returns:
        A dictionary with success status and a status message
    """
    return actions.forward_message(chat_jid, message_id, recipient)


@mcp.tool()
def pin_message(chat_jid: str, message_id: str, pin: bool = True, duration: str = "7d") -> dict[str, Any]:
    """Pin or unpin a message at the top of a chat, for everyone in it.

    Args:
        chat_jid: JID of the chat containing the message
        message_id: ID of the message
        pin: True to pin, False to unpin
        duration: How long it stays pinned: "24h", "7d" or "30d" (default "7d")

    Returns:
        A dictionary with success status and a status message
    """
    return actions.pin_message(chat_jid, message_id, pin, duration)


@mcp.tool()
def star_message(chat_jid: str, message_id: str, star: bool = True) -> dict[str, Any]:
    """Star (favorite) or unstar a message. Only this account sees stars; they sync to its devices.

    Args:
        chat_jid: JID of the chat containing the message
        message_id: ID of the message
        star: True to star, False to unstar

    Returns:
        A dictionary with success status and a status message
    """
    return actions.star_message(chat_jid, message_id, star)


@mcp.tool()
def send_location(
    recipient: str, latitude: float, longitude: float, name: str = "", address: str = ""
) -> dict[str, Any]:
    """Send a location pin.

    Args:
        recipient: Phone number with country code (digits only) or a JID
        latitude: Latitude in decimal degrees (e.g. -27.5954)
        longitude: Longitude in decimal degrees (e.g. -48.5480)
        name: Optional place name shown on the pin
        address: Optional address shown under the name

    Returns:
        A dictionary with success status, a status message and the message ID
    """
    return actions.send_location(recipient, latitude, longitude, name, address)


@mcp.tool()
def send_contact(recipient: str, name: str, phone_number: str) -> dict[str, Any]:
    """Send a contact card someone can save or open a chat with.

    Args:
        recipient: Phone number with country code (digits only) or a JID
        name: Name shown on the card
        phone_number: The contact's phone number with country code (e.g. 5511999999999)

    Returns:
        A dictionary with success status, a status message and the message ID
    """
    return actions.send_contact(recipient, name, phone_number)


@mcp.tool()
def send_sticker(recipient: str, media_path: str) -> dict[str, Any]:
    """Send an image as a sticker. Non-WebP images are converted to a 512x512 WebP with FFmpeg.

    Args:
        recipient: Phone number with country code (digits only) or a JID
        media_path: Absolute path to the image (WebP, PNG, JPEG...), inside an allowed media folder

    Returns:
        A dictionary with success status, a status message and the message ID
    """
    return actions.send_sticker(recipient, media_path)


@mcp.tool()
def create_poll(recipient: str, question: str, options: list[str], multiple_answers: bool = False) -> dict[str, Any]:
    """Create a poll in a chat or group.

    Args:
        recipient: Phone number with country code (digits only) or a JID (groups: ...@g.us)
        question: The poll question
        options: 2 to 12 distinct answer options
        multiple_answers: Allow voters to pick more than one option (default False)

    Returns:
        A dictionary with success status, the poll's message_id and chat_jid
    """
    return actions.create_poll(recipient, question, options, 0 if multiple_answers else 1)


@mcp.tool()
def vote_poll(chat_jid: str, message_id: str, options: list[str]) -> dict[str, Any]:
    """Vote in a poll. Pass the exact option texts; an empty list removes this account's vote.

    Works for polls the bridge saw arrive (or created) while running.

    Args:
        chat_jid: JID of the chat containing the poll
        message_id: ID of the poll message
        options: Option texts to vote for

    Returns:
        A dictionary with success status and a status message
    """
    return actions.vote_poll(chat_jid, message_id, options)


@mcp.tool()
def get_poll_results(chat_jid: str, message_id: str) -> dict[str, Any]:
    """Get a poll's question, options, vote counts and who voted for what.

    Votes are counted from the moment the bridge saw the poll; votes cast
    while it was offline before that are not known.

    Args:
        chat_jid: JID of the chat containing the poll
        message_id: ID of the poll message (polls appear in list_messages starting with "📊")

    Returns:
        A dictionary with the question, per-option counts and voters
    """
    result = actions.poll_results(chat_jid, message_id)
    if result.get("success"):
        names: dict[str, str] = {}

        def name_of(user: str) -> str:
            if user not in names:
                names[user] = whatsapp_get_sender_name(user) or user
            return names[user]

        for option in result.get("options", []):
            option["voters"] = [name_of(v) for v in option.get("voters", [])]
        result.pop("votes", None)
    return result


# --------------------------------------------------------------------------
# Groups


@mcp.tool()
def list_groups() -> dict[str, Any]:
    """List the groups this account is in, with JID, name, member count and whether it is admin."""
    return actions.list_groups()


@mcp.tool()
def get_group_info(group_jid: str) -> dict[str, Any]:
    """Get a group's name, description, settings and members (with admin flags).

    Args:
        group_jid: Group JID (e.g. "120363...@g.us")

    Returns:
        A dictionary with the group details
    """
    return actions.group_info(group_jid)


@mcp.tool()
def create_group(name: str, participants: list[str]) -> dict[str, Any]:
    """Create a WhatsApp group. This account becomes its admin. Confirm with the user first.

    People whose privacy settings block being added are reported per member;
    send them the invite link (get_group_invite_link) instead.

    Args:
        name: Group name (up to 100 characters)
        participants: Phone numbers with country code (digits only) or JIDs; may be empty

    Returns:
        A dictionary with success status and the new group's JID and members
    """
    return actions.create_group(name, participants)


@mcp.tool()
def update_group_participants(group_jid: str, action: str, participants: list[str]) -> dict[str, Any]:
    """Add, remove, promote to admin or demote members of a group (needs admin). Confirm with the user first.

    Args:
        group_jid: Group JID
        action: "add", "remove", "promote" or "demote"
        participants: Phone numbers with country code (digits only) or JIDs

    Returns:
        A dictionary with a per-member result
    """
    return actions.update_group_participants(group_jid, action, participants)


@mcp.tool()
def set_group_name(group_jid: str, name: str) -> dict[str, Any]:
    """Rename a group.

    Args:
        group_jid: Group JID
        name: New name

    Returns:
        A dictionary with success status and a status message
    """
    return actions.set_group_name(group_jid, name)


@mcp.tool()
def set_group_description(group_jid: str, description: str) -> dict[str, Any]:
    """Set a group's description. An empty string clears it.

    Args:
        group_jid: Group JID
        description: New description

    Returns:
        A dictionary with success status and a status message
    """
    return actions.set_group_description(group_jid, description)


@mcp.tool()
def set_group_photo(group_jid: str, media_path: str) -> dict[str, Any]:
    """Set a group's photo. The image is center-cropped to a square JPEG with FFmpeg.

    Args:
        group_jid: Group JID
        media_path: Absolute path to the image, inside an allowed media folder

    Returns:
        A dictionary with success status and a status message
    """
    return actions.set_group_photo(group_jid, media_path)


@mcp.tool()
def get_group_invite_link(group_jid: str, reset: bool = False) -> dict[str, Any]:
    """Get a group's invite link. reset=True revokes the current link and makes a new one.

    Args:
        group_jid: Group JID
        reset: Revoke the old link and create a new one (default False)

    Returns:
        A dictionary with the invite link
    """
    return actions.group_invite_link(group_jid, reset)


@mcp.tool()
def leave_group(group_jid: str) -> dict[str, Any]:
    """Leave a group. Confirm with the user first: rejoining needs an invite.

    Args:
        group_jid: Group JID

    Returns:
        A dictionary with success status and a status message
    """
    return actions.leave_group(group_jid)


# --------------------------------------------------------------------------
# Channel extras


@mcp.tool()
def react_to_channel_post(channel_jid: str, server_id: int, reaction: str = "👍") -> dict[str, Any]:
    """React to a channel post with an emoji. An empty reaction removes it.

    Args:
        channel_jid: Channel JID from list_channels
        server_id: The post's server_id from list_channel_messages
        reaction: Emoji (default 👍); "" removes the reaction

    Returns:
        A dictionary with success status and a status message
    """
    return actions.react_to_channel_post(channel_jid, server_id, reaction)


@mcp.tool()
def view_channel_media(
    channel_jid: str,
    server_id: int,
    max_dimension: PreviewDimension = media_preview.DEFAULT_MAX_DIMENSION,
    max_chars: int = document_reader.DEFAULT_MAX_CHARS,
) -> Any:
    """Open the media of a channel post: images and stickers as images, videos as their
    first frame, documents (PDF, DOCX...) as text.

    Args:
        channel_jid: Channel JID from list_channels
        server_id: The post's server_id from list_channel_messages
        max_dimension: Longest edge of a returned image (default 1024)
        max_chars: Maximum characters of document text (default 20000)

    Returns:
        Image content, or a dictionary with the document text
    """
    downloaded = actions.download_channel_media(channel_jid, server_id)
    if not downloaded.get("success"):
        return downloaded
    path, media_type = downloaded["path"], downloaded.get("media_type")
    if media_type == "document":
        try:
            doc = document_reader.read_document(path, max_chars=max_chars)
        except document_reader.DocumentError as exc:
            return {"success": False, "message": str(exc), "filename": downloaded.get("filename")}
        result: dict[str, Any] = {
            "success": True,
            "filename": downloaded.get("filename"),
            "caption": downloaded.get("caption"),
            "text": doc.text,
            "truncated": doc.truncated,
        }
        if doc.page_images:
            return [result, *(Image(data=png, format="png") for _page, png in doc.page_images)]
        return result
    if media_type == "audio":
        return {"success": False, "message": "This post is audio; it cannot be shown as an image.", "path": path}
    with tempfile.TemporaryDirectory() as work_dir:
        try:
            data, image_format = media_preview.render_preview(path, max_dimension=max_dimension, work_dir=work_dir)
        except media_preview.PreviewError as exc:
            return {"success": False, "message": str(exc)}
    return Image(data=data, format=image_format)


@mcp.tool()
def edit_channel_post(channel_jid: str, message_id: str, message: str) -> dict[str, Any]:
    """Edit the text of a post in a channel this account administers.

    Args:
        channel_jid: Channel JID from list_channels
        message_id: The post's message_id from list_channel_messages
        message: The new text

    Returns:
        A dictionary with success status and a status message
    """
    return actions.edit_channel_post(channel_jid, message_id, message)


@mcp.tool()
def delete_channel_post(channel_jid: str, message_id: str) -> dict[str, Any]:
    """Delete a post from a channel this account administers. Irreversible: confirm first.

    Args:
        channel_jid: Channel JID from list_channels
        message_id: The post's message_id from list_channel_messages

    Returns:
        A dictionary with success status and a status message
    """
    return actions.delete_channel_post(channel_jid, message_id)


@mcp.tool()
def follow_channel(channel: str, follow: bool = True) -> dict[str, Any]:
    """Follow or unfollow a channel.

    Args:
        channel: Channel JID ("...@newsletter") or invite link (https://whatsapp.com/channel/...)
        follow: True to follow, False to unfollow

    Returns:
        A dictionary with success status and the channel's details
    """
    return actions.follow_channel(channel, follow)


@mcp.tool()
def create_channel(name: str, description: str = "", picture_path: str = "") -> dict[str, Any]:
    """Create a new WhatsApp channel owned by this account. Confirm with the user first.

    Args:
        name: Channel name
        description: Optional description
        picture_path: Optional absolute path to a picture (converted to a square JPEG)

    Returns:
        A dictionary with success status and the new channel's JID and invite link
    """
    return actions.create_channel(name, description, picture_path)


def shutdown_handler(signum, frame):
    """Handle shutdown signals gracefully to prevent zombie processes."""
    sys.exit(0)


if __name__ == "__main__":
    # Capture before any await — os.getppid() is dynamic.
    parent_pid = os.getppid()
    # Register signal handlers for clean shutdown
    signal.signal(signal.SIGINT, shutdown_handler)
    signal.signal(signal.SIGTERM, shutdown_handler)

    # Resolve the transport first: host/port are only used (and validated) for the
    # network transports, so a bad WHATSAPP_MCP_PORT can't break a stdio launch.
    # The localhost default keeps a remote server unreachable until explicitly opened up.
    try:
        transport = resolve_transport(os.getenv("WHATSAPP_MCP_TRANSPORT"))
        if transport != "stdio":
            mcp.settings.host = resolve_host(os.getenv("WHATSAPP_MCP_HOST"))
            mcp.settings.port = resolve_port(os.getenv("WHATSAPP_MCP_PORT"))
            # stdout is reserved for the protocol on stdio; log startup to stderr.
            print(
                f"WhatsApp MCP server listening on {mcp.settings.host}:{mcp.settings.port} via {transport}",
                file=sys.stderr,
            )
    except ValueError as exc:
        raise SystemExit(str(exc)) from None

    if transport == "stdio":
        install_stdio_parent_watchdog("WHATSAPP_PARENT_WATCHDOG_S", parent_pid=parent_pid)
    mcp.run(transport=transport)
