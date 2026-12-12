"""Turn a WhatsApp document attachment into text a client can read.

``download_media`` hands back a local path, which a client without filesystem
access (Claude Desktop, a claude.ai chat, a cloud deployment) cannot open. For
PDFs and Office files that means the content is unreachable even though the
server has it on disk.

This module extracts the text:

- PDF via pypdfium2 (text layer). Pages with no text layer — scans and photos
  of paper — are rendered to PNG so the client can read them visually.
- DOCX, XLSX and PPTX by reading their XML parts with the standard library.
- Plain-text formats (txt, csv, md, json, xml, html, vcf…) as they are.
"""

import re
import struct
import zipfile
import zlib
from dataclasses import dataclass, field
from pathlib import Path
from xml.etree import ElementTree

DEFAULT_MAX_CHARS = 20_000
MAX_MAX_CHARS = 200_000
MAX_RENDERED_PAGES = 3
RENDER_SCALE = 1.5  # ~108 dpi: legible text, modest payload

PDF_SUFFIXES = frozenset({".pdf"})
TEXT_SUFFIXES = frozenset(
    {".txt", ".csv", ".tsv", ".md", ".json", ".xml", ".html", ".htm", ".vcf", ".log", ".ics", ".yaml", ".yml"}
)
OFFICE_SUFFIXES = frozenset({".docx", ".xlsx", ".pptx"})

# Below this many non-blank characters a PDF page is treated as image-only.
MIN_TEXT_CHARS_PER_PAGE = 20


class DocumentError(RuntimeError):
    """The file cannot be read as a document, with a reason worth showing."""


@dataclass
class DocumentContent:
    text: str
    page_count: int | None = None
    truncated: bool = False
    # (page_number, png_bytes) for PDF pages without a text layer.
    page_images: list[tuple[int, bytes]] = field(default_factory=list)
    image_only_pages: list[int] = field(default_factory=list)


def supported_suffixes() -> frozenset[str]:
    return PDF_SUFFIXES | TEXT_SUFFIXES | OFFICE_SUFFIXES


def validate_max_chars(max_chars: int) -> None:
    if not isinstance(max_chars, int) or isinstance(max_chars, bool) or not (1 <= max_chars <= MAX_MAX_CHARS):
        raise DocumentError(f"max_chars must be an integer from 1 to {MAX_MAX_CHARS}")


def _truncate(text: str, max_chars: int) -> tuple[str, bool]:
    text = text.strip()
    if len(text) <= max_chars:
        return text, False
    return text[:max_chars], True


# ---------------------------------------------------------------- PNG encoding


def _png_chunk(kind: bytes, data: bytes) -> bytes:
    return struct.pack(">I", len(data)) + kind + data + struct.pack(">I", zlib.crc32(kind + data) & 0xFFFFFFFF)


def encode_png_rgb(width: int, height: int, stride: int, buffer: bytes) -> bytes:
    """Encode a packed RGB buffer (rows may be padded to ``stride``) as PNG."""
    row_bytes = width * 3
    raw = bytearray()
    for y in range(height):
        start = y * stride
        raw.append(0)  # filter: none
        raw += buffer[start : start + row_bytes]
    header = struct.pack(">IIBBBBB", width, height, 8, 2, 0, 0, 0)
    return (
        b"\x89PNG\r\n\x1a\n"
        + _png_chunk(b"IHDR", header)
        + _png_chunk(b"IDAT", zlib.compress(bytes(raw), 6))
        + _png_chunk(b"IEND", b"")
    )


# ----------------------------------------------------------------------- PDF


def _render_pdf_page(page) -> bytes:
    import pypdfium2.raw as pdfium_c

    bitmap = page.render(scale=RENDER_SCALE, force_bitmap_format=pdfium_c.FPDFBitmap_BGR, rev_byteorder=True)
    try:
        return encode_png_rgb(bitmap.width, bitmap.height, bitmap.stride, bytes(bitmap.buffer))
    finally:
        bitmap.close()


def read_pdf(path: Path, max_chars: int, render_image_pages: bool = True) -> DocumentContent:
    try:
        import pypdfium2 as pdfium
    except ImportError as exc:  # pragma: no cover - dependency is declared
        raise DocumentError("PDF support needs the pypdfium2 package") from exc

    try:
        pdf = pdfium.PdfDocument(str(path))
    except pdfium.PdfiumError as exc:
        raise DocumentError(f"Could not open PDF (damaged or password-protected?): {exc}") from exc

    try:
        parts: list[str] = []
        image_pages: list[tuple[int, bytes]] = []
        image_only: list[int] = []
        total = 0
        for index in range(len(pdf)):
            page = pdf[index]
            try:
                textpage = page.get_textpage()
                try:
                    page_text = textpage.get_text_range().replace("\r\n", "\n").replace("\r", "\n")
                finally:
                    textpage.close()
                number = index + 1
                if len(re.sub(r"\s", "", page_text)) < MIN_TEXT_CHARS_PER_PAGE:
                    image_only.append(number)
                    if render_image_pages and len(image_pages) < MAX_RENDERED_PAGES:
                        image_pages.append((number, _render_pdf_page(page)))
                if total < max_chars:
                    chunk = f"--- Página {number} ---\n{page_text.strip()}\n"
                    parts.append(chunk)
                    total += len(chunk)
            finally:
                page.close()
        text, truncated = _truncate("\n".join(parts), max_chars)
        return DocumentContent(
            text=text,
            page_count=len(pdf),
            truncated=truncated,
            page_images=image_pages,
            image_only_pages=image_only,
        )
    finally:
        pdf.close()


# -------------------------------------------------------------------- Office

_W_NS = "{http://schemas.openxmlformats.org/wordprocessingml/2006/main}"
_A_NS = "{http://schemas.openxmlformats.org/drawingml/2006/main}"
_S_NS = "{http://schemas.openxmlformats.org/spreadsheetml/2006/main}"


def _xml(zf: zipfile.ZipFile, name: str) -> ElementTree.Element:
    with zf.open(name) as fh:
        return ElementTree.parse(fh).getroot()


def _read_docx(zf: zipfile.ZipFile) -> str:
    root = _xml(zf, "word/document.xml")
    lines = []
    for para in root.iter(f"{_W_NS}p"):
        pieces = []
        for node in para.iter():
            if node.tag == f"{_W_NS}t" and node.text:
                pieces.append(node.text)
            elif node.tag == f"{_W_NS}tab":
                pieces.append("\t")
            elif node.tag in (f"{_W_NS}br", f"{_W_NS}cr"):
                pieces.append("\n")
        lines.append("".join(pieces))
    return "\n".join(lines)


def _slide_number(name: str) -> int:
    match = re.search(r"(\d+)\.xml$", name)
    return int(match.group(1)) if match else 0


def _read_pptx(zf: zipfile.ZipFile) -> str:
    slides = sorted(
        (n for n in zf.namelist() if re.fullmatch(r"ppt/slides/slide\d+\.xml", n)),
        key=_slide_number,
    )
    out = []
    for name in slides:
        root = _xml(zf, name)
        texts = [t.text for t in root.iter(f"{_A_NS}t") if t.text]
        out.append(f"--- Slide {_slide_number(name)} ---\n" + "\n".join(texts))
    return "\n".join(out)


def _read_xlsx(zf: zipfile.ZipFile) -> str:
    shared: list[str] = []
    if "xl/sharedStrings.xml" in zf.namelist():
        for si in _xml(zf, "xl/sharedStrings.xml").iter(f"{_S_NS}si"):
            shared.append("".join(t.text or "" for t in si.iter(f"{_S_NS}t")))
    sheets = sorted(
        (n for n in zf.namelist() if re.fullmatch(r"xl/worksheets/sheet\d+\.xml", n)),
        key=_slide_number,
    )
    out = []
    for name in sheets:
        rows = []
        for row in _xml(zf, name).iter(f"{_S_NS}row"):
            cells = []
            for cell in row.iter(f"{_S_NS}c"):
                kind = cell.get("t")
                if kind == "inlineStr":
                    cells.append("".join(t.text or "" for t in cell.iter(f"{_S_NS}t")))
                    continue
                value = cell.find(f"{_S_NS}v")
                raw = value.text if value is not None and value.text is not None else ""
                if kind == "s" and raw.isdigit() and int(raw) < len(shared):
                    raw = shared[int(raw)]
                cells.append(raw)
            if any(cells):
                rows.append("\t".join(cells))
        out.append(f"--- Planilha {_slide_number(name)} ---\n" + "\n".join(rows))
    return "\n".join(out)


def read_office(path: Path, max_chars: int) -> DocumentContent:
    try:
        with zipfile.ZipFile(path) as zf:
            suffix = path.suffix.lower()
            if suffix == ".docx":
                text = _read_docx(zf)
            elif suffix == ".pptx":
                text = _read_pptx(zf)
            else:
                text = _read_xlsx(zf)
    except (zipfile.BadZipFile, KeyError, ElementTree.ParseError) as exc:
        raise DocumentError(f"Could not read {path.suffix} file: {exc}") from exc
    text, truncated = _truncate(text, max_chars)
    return DocumentContent(text=text, truncated=truncated)


# ---------------------------------------------------------------------- text


def read_text(path: Path, max_chars: int) -> DocumentContent:
    data = path.read_bytes()
    for encoding in ("utf-8-sig", "cp1252", "latin-1"):
        try:
            decoded = data.decode(encoding)
            break
        except UnicodeDecodeError:
            continue
    text, truncated = _truncate(decoded, max_chars)
    return DocumentContent(text=text, truncated=truncated)


def _sniff_suffix(path: Path) -> str:
    """Use the extension, falling back to magic bytes for unnamed downloads."""
    suffix = path.suffix.lower()
    if suffix in supported_suffixes():
        return suffix
    with path.open("rb") as fh:
        head = fh.read(8)
    if head.startswith(b"%PDF"):
        return ".pdf"
    return suffix


def read_document(
    path: str | Path, max_chars: int = DEFAULT_MAX_CHARS, render_image_pages: bool = True
) -> DocumentContent:
    validate_max_chars(max_chars)
    path = Path(path)
    if not path.is_file():
        raise DocumentError(f"File not found: {path}")
    suffix = _sniff_suffix(path)
    if suffix in PDF_SUFFIXES:
        return read_pdf(path, max_chars, render_image_pages)
    if suffix in OFFICE_SUFFIXES:
        return read_office(path, max_chars)
    if suffix in TEXT_SUFFIXES:
        return read_text(path, max_chars)
    raise DocumentError(
        f"Unsupported document type '{suffix or 'unknown'}'. Supported: "
        + ", ".join(sorted(supported_suffixes()))
        + ". Use view_media for images and video, transcribe_audio for voice notes."
    )
