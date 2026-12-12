"""Document text extraction and the read_document tool."""

import zipfile

import pypdfium2 as pdfium
import pytest

import document_reader
import main


def _pdf_with_text(text: str) -> bytes:
    """A minimal one-page PDF with a Helvetica text layer, offsets computed."""
    content = f"BT /F1 18 Tf 72 720 Td ({text}) Tj ET".encode()
    objects = [
        b"<< /Type /Catalog /Pages 2 0 R >>",
        b"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
        b"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 4 0 R /Resources << /Font << /F1 5 0 R >> >> >>",
        b"<< /Length " + str(len(content)).encode() + b" >>\nstream\n" + content + b"\nendstream",
        b"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
    ]
    out = bytearray(b"%PDF-1.4\n")
    offsets = []
    for number, body in enumerate(objects, start=1):
        offsets.append(len(out))
        out += f"{number} 0 obj\n".encode() + body + b"\nendobj\n"
    xref = len(out)
    out += f"xref\n0 {len(objects) + 1}\n0000000000 65535 f \n".encode()
    for offset in offsets:
        out += f"{offset:010d} 00000 n \n".encode()
    out += f"trailer\n<< /Size {len(objects) + 1} /Root 1 0 R >>\nstartxref\n{xref}\n%%EOF\n".encode()
    return bytes(out)


def _blank_pdf(path, pages=1):
    pdf = pdfium.PdfDocument.new()
    for _ in range(pages):
        pdf.new_page(200, 100)
    pdf.save(str(path))
    pdf.close()


def test_pdf_text_layer_is_extracted(tmp_path):
    path = tmp_path / "cartao.pdf"
    path.write_bytes(_pdf_with_text("Cartao Nacional de Saude 700 1234 5678 9012"))

    doc = document_reader.read_document(path)

    assert doc.page_count == 1
    assert "700 1234 5678 9012" in doc.text
    assert doc.image_only_pages == []
    assert doc.page_images == []


def test_pdf_without_extension_is_sniffed(tmp_path):
    path = tmp_path / "download"
    path.write_bytes(_pdf_with_text("Documento sem extensao com bastante texto"))

    assert "sem extensao" in document_reader.read_document(path).text


def test_image_only_pdf_pages_are_rendered_as_png(tmp_path):
    path = tmp_path / "scan.pdf"
    _blank_pdf(path, pages=5)

    doc = document_reader.read_document(path)

    assert doc.image_only_pages == [1, 2, 3, 4, 5]
    assert len(doc.page_images) == document_reader.MAX_RENDERED_PAGES
    number, png = doc.page_images[0]
    assert number == 1
    assert png.startswith(b"\x89PNG\r\n\x1a\n")

    skipped = document_reader.read_document(path, render_image_pages=False)
    assert skipped.page_images == [] and skipped.image_only_pages == [1, 2, 3, 4, 5]


def test_docx_text(tmp_path):
    path = tmp_path / "contrato.docx"
    ns = "http://schemas.openxmlformats.org/wordprocessingml/2006/main"
    xml = f'<w:document xmlns:w="{ns}"><w:body><w:p><w:r><w:t>Cláusula</w:t></w:r><w:r><w:tab/><w:t>1</w:t></w:r></w:p><w:p><w:r><w:t>Fim</w:t></w:r></w:p></w:body></w:document>'
    with zipfile.ZipFile(path, "w") as zf:
        zf.writestr("word/document.xml", xml)

    assert document_reader.read_document(path).text == "Cláusula\t1\nFim"


def test_xlsx_shared_and_inline_strings(tmp_path):
    path = tmp_path / "planilha.xlsx"
    ns = "http://schemas.openxmlformats.org/spreadsheetml/2006/main"
    with zipfile.ZipFile(path, "w") as zf:
        zf.writestr("xl/sharedStrings.xml", f'<sst xmlns="{ns}"><si><t>Aluguel</t></si></sst>')
        zf.writestr(
            "xl/worksheets/sheet1.xml",
            f'<worksheet xmlns="{ns}"><sheetData><row><c t="s"><v>0</v></c><c><v>2500</v></c>'
            f'<c t="inlineStr"><is><t>pago</t></is></c></row></sheetData></worksheet>',
        )

    assert "Aluguel\t2500\tpago" in document_reader.read_document(path).text


def test_pptx_slides_in_order(tmp_path):
    path = tmp_path / "deck.pptx"
    ns = "http://schemas.openxmlformats.org/drawingml/2006/main"
    with zipfile.ZipFile(path, "w") as zf:
        for n, word in ((10, "dez"), (2, "dois")):
            zf.writestr(f"ppt/slides/slide{n}.xml", f'<p:sld xmlns:p="x" xmlns:a="{ns}"><a:t>{word}</a:t></p:sld>')

    text = document_reader.read_document(path).text
    assert text.index("dois") < text.index("dez")


def test_text_is_truncated(tmp_path):
    path = tmp_path / "log.txt"
    path.write_text("a" * 50)

    doc = document_reader.read_document(path, max_chars=10)

    assert doc.text == "a" * 10 and doc.truncated


def test_unsupported_type_is_explained(tmp_path):
    path = tmp_path / "foto.jpg"
    path.write_bytes(b"\xff\xd8\xff")

    with pytest.raises(document_reader.DocumentError, match="view_media"):
        document_reader.read_document(path)


def test_read_document_tool_returns_text(tmp_path, monkeypatch):
    path = tmp_path / "cartao.pdf"
    path.write_bytes(_pdf_with_text("CNS 700 1234 5678 9012 do paciente"))
    monkeypatch.setattr(main, "whatsapp_download_media", lambda *_args: str(path))

    result = main.read_document("msg-1", "123@g.us")

    assert result["success"] is True
    assert result["file_name"] == "cartao.pdf"
    assert "700 1234 5678 9012" in result["text"]


def test_read_document_tool_appends_page_images(tmp_path, monkeypatch):
    path = tmp_path / "scan.pdf"
    _blank_pdf(path)
    monkeypatch.setattr(main, "whatsapp_download_media", lambda *_args: str(path))

    result = main.read_document("msg-1", "123@g.us")

    assert isinstance(result, list)
    assert result[0]["image_only_pages"] == [1]
    assert result[1].to_image_content().mimeType == "image/png"


def test_read_document_tool_reports_failed_download(monkeypatch):
    monkeypatch.setattr(main, "whatsapp_download_media", lambda *_args: None)

    result = main.read_document("msg-1", "123@g.us")

    assert result["success"] is False


def test_read_document_tool_validates_before_download(monkeypatch):
    def should_not_download(*_args):
        raise AssertionError("invalid input must not download")

    monkeypatch.setattr(main, "whatsapp_download_media", should_not_download)

    assert main.read_document("msg-1", "123@g.us", max_chars=0)["success"] is False
