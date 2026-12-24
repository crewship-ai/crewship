#!/usr/bin/env python3
"""Writes internal/craftapps/blank/, the empty documents an agent starts a new Craft document from.

    python3 scripts/make-blank-documents.py [output directory]

The files are the same on every run. blank.pptx is the presentation "Blank" in New artifact starts
from (scripts/make-blank-presentation.py). blank.dxf is public/craft-samples/apartment.dxf without
its drawing: the header, the standard tables and the layouts stay, every entity, layer and block of
the sample goes. The rest is written here.
"""
import json
import struct
import sys
import zipfile
import zlib
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
SAMPLES = ROOT / "public" / "craft-samples"
HEAD = '<?xml version="1.0" encoding="UTF-8" standalone="yes"?>\n'
PKG = "http://schemas.openxmlformats.org/package/2006"
REL = "http://schemas.openxmlformats.org/officeDocument/2006/relationships"
SHEET = "http://schemas.openxmlformats.org/spreadsheetml/2006/main"
WORD = "http://schemas.openxmlformats.org/wordprocessingml/2006/main"
OFFICE = "application/vnd.openxmlformats-officedocument."


def package(path, parts):
    with zipfile.ZipFile(path, "w", zipfile.ZIP_DEFLATED) as out:
        for name, body in parts:
            info = zipfile.ZipInfo(name, (1980, 1, 1, 0, 0, 0))
            info.compress_type = zipfile.ZIP_DEFLATED
            info.external_attr = 0o644 << 16
            out.writestr(info, body)


def types(overrides):
    return (HEAD + f'<Types xmlns="{PKG}/content-types"><Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/>'
            '<Default Extension="xml" ContentType="application/xml"/>'
            + "".join(f'<Override PartName="{n}" ContentType="{OFFICE}{t}+xml"/>' for n, t in overrides) + "</Types>")


def rels(targets):
    return (HEAD + f'<Relationships xmlns="{PKG}/relationships">'
            + "".join(f'<Relationship Id="rId{i}" Type="{REL}/{t}" Target="{n}"/>' for i, (t, n) in enumerate(targets, 1)) + "</Relationships>")


def xlsx(path):
    package(path, [
        ("[Content_Types].xml", types([("/xl/workbook.xml", "spreadsheetml.sheet.main"), ("/xl/worksheets/sheet1.xml", "spreadsheetml.worksheet"), ("/xl/styles.xml", "spreadsheetml.styles")])),
        ("_rels/.rels", rels([("officeDocument", "xl/workbook.xml")])),
        ("xl/workbook.xml", HEAD + f'<workbook xmlns="{SHEET}" xmlns:r="{REL}"><sheets><sheet name="Sheet1" sheetId="1" r:id="rId1"/></sheets></workbook>'),
        ("xl/_rels/workbook.xml.rels", rels([("worksheet", "worksheets/sheet1.xml"), ("styles", "styles.xml")])),
        ("xl/worksheets/sheet1.xml", HEAD + f'<worksheet xmlns="{SHEET}"><sheetData/></worksheet>'),
        ("xl/styles.xml", HEAD + f'<styleSheet xmlns="{SHEET}"><fonts count="1"><font><sz val="11"/><name val="Calibri"/><family val="2"/></font></fonts>'
         '<fills count="2"><fill><patternFill patternType="none"/></fill><fill><patternFill patternType="gray125"/></fill></fills>'
         '<borders count="1"><border><left/><right/><top/><bottom/><diagonal/></border></borders>'
         '<cellStyleXfs count="1"><xf numFmtId="0" fontId="0" fillId="0" borderId="0"/></cellStyleXfs>'
         '<cellXfs count="1"><xf numFmtId="0" fontId="0" fillId="0" borderId="0" xfId="0"/></cellXfs>'
         '<cellStyles count="1"><cellStyle name="Normal" xfId="0" builtinId="0"/></cellStyles></styleSheet>'),
    ])


def docx(path):
    def heading(level, size):
        return (f'<w:style w:type="paragraph" w:styleId="Heading{level}"><w:name w:val="heading {level}"/><w:basedOn w:val="Normal"/><w:next w:val="Normal"/><w:qFormat/>'
                f'<w:pPr><w:keepNext/><w:spacing w:before="240" w:after="80"/><w:outlineLvl w:val="{level - 1}"/></w:pPr><w:rPr><w:b/><w:sz w:val="{size}"/></w:rPr></w:style>')
    package(path, [
        ("[Content_Types].xml", types([("/word/document.xml", "wordprocessingml.document.main"), ("/word/styles.xml", "wordprocessingml.styles")])),
        ("_rels/.rels", rels([("officeDocument", "word/document.xml")])),
        ("word/document.xml", HEAD + f'<w:document xmlns:w="{WORD}"><w:body><w:p/><w:sectPr><w:pgSz w:w="11906" w:h="16838"/>'
         '<w:pgMar w:top="1440" w:right="1440" w:bottom="1440" w:left="1440" w:header="708" w:footer="708" w:gutter="0"/></w:sectPr></w:body></w:document>'),
        ("word/_rels/document.xml.rels", rels([("styles", "styles.xml")])),
        ("word/styles.xml", HEAD + f'<w:styles xmlns:w="{WORD}"><w:docDefaults><w:rPrDefault><w:rPr><w:rFonts w:ascii="Calibri" w:hAnsi="Calibri" w:cs="Calibri"/><w:sz w:val="22"/></w:rPr></w:rPrDefault>'
         '<w:pPrDefault><w:pPr><w:spacing w:after="160" w:line="259" w:lineRule="auto"/></w:pPr></w:pPrDefault></w:docDefaults>'
         '<w:style w:type="paragraph" w:default="1" w:styleId="Normal"><w:name w:val="Normal"/><w:qFormat/></w:style>'
         '<w:style w:type="paragraph" w:styleId="Title"><w:name w:val="Title"/><w:basedOn w:val="Normal"/><w:next w:val="Normal"/><w:qFormat/><w:rPr><w:sz w:val="56"/></w:rPr></w:style>'
         + heading(1, 32) + heading(2, 26) + heading(3, 24) + "</w:styles>"),
    ])


def pdf(path):
    objects = [b"<< /Type /Catalog /Pages 2 0 R >>", b"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
               b"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 595 842] /Resources << >> /Contents 4 0 R >>", b"<< /Length 0 >>\nstream\n\nendstream"]
    out, at = b"%PDF-1.7\n%\xe2\xe3\xcf\xd3\n", []
    for n, body in enumerate(objects, 1):
        at.append(len(out))
        out += b"%d 0 obj\n%s\nendobj\n" % (n, body)
    table = len(out)
    out += b"xref\n0 5\n0000000000 65535 f \n" + b"".join(b"%010d 00000 n \n" % a for a in at)
    path.write_bytes(out + b"trailer\n<< /Size 5 /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n" % table)


def png(size):
    def chunk(kind, body):
        return struct.pack(">I", len(body)) + kind + body + struct.pack(">I", zlib.crc32(kind + body))
    rows = b"".join(b"\x00" + b"\xff" * (3 * size) for _ in range(size))
    return b"\x89PNG\r\n\x1a\n" + chunk(b"IHDR", struct.pack(">IIBBBBB", size, size, 8, 2, 0, 0, 0)) + chunk(b"IDAT", zlib.compress(rows, 9)) + chunk(b"IEND", b"")


def figcraft(path):
    white = {"r": 1.0, "g": 1.0, "b": 1.0, "a": 1.0}
    page = {"id": 1, "name": "Page 1", "type": "page", "background": white, "flows": [], "guides": [], "children": [], "width": 0.0, "height": 0.0,
            "prototype": {"device": "None", "background": white, "rotation": "portrait"}}
    # Everything else the sample's document holds besides its drawing stays as the app writes it.
    with zipfile.ZipFile(SAMPLES / "glass-and-vectors.figcraft") as sample:
        doc = json.loads(sample.read("document.json"))
    doc.update(name="Untitled", imageIndex=[], pages=[1], nodes={"1": page})
    if "nextId" in doc:
        doc["nextId"] = 2
    package(path, [("document.json", json.dumps(doc, separators=(",", ":"))), ("thumbnail.png", png(64))])


def dxf(path):
    lines = (SAMPLES / "apartment.dxf").read_text(encoding="cp1252").splitlines()
    pairs = [(int(lines[i]), lines[i + 1]) for i in range(0, len(lines) - 1, 2)]
    groups = []
    for pair in pairs:
        if pair[0] == 0:
            groups.append([])
        groups[-1].append(pair)
    first = lambda g, code: next((v for c, v in g if c == code), None)
    kept, section, block = [], None, False
    for g in groups:
        kind = g[0][1]
        if kind == "SECTION":
            section = first(g, 2)
        name = first(g, 2)
        drawing = section == "BLOCKS" and kind == "BLOCK" and not name.startswith(("*Model", "*Paper"))
        if drawing:
            block = True
        gone = (block or section == "ENTITIES" and kind not in ("SECTION", "ENDSEC") or kind == "LAYER" and name not in ("0", "Defpoints")
                or kind == "BLOCK_RECORD" and not name.startswith(("*Model", "*Paper")) or kind == "DIMASSOC"
                or kind == "DICTIONARY" and first(g, 3) == "ACAD_DIMASSOC")
        if block and kind == "ENDBLK":
            block = False
        if not gone:
            kept.append(g)
    size = {"LAYER": 0, "BLOCK_RECORD": 0}
    for g in kept:
        if g[0][1] in size:
            size[g[0][1]] += 1
    out = []
    for g in kept:
        if g[0][1] == "TABLE" and first(g, 2) in size:
            g = [(c, str(size[first(g, 2)])) if c == 70 else (c, v) for c, v in g]
        out += g
    # The extents of an empty drawing.
    for i, (code, value) in enumerate(out):
        if code == 9 and value in ("$EXTMIN", "$EXTMAX"):
            limit = "1e20" if value == "$EXTMIN" else "-1e20"
            out[i + 1:i + 4] = [(c, limit) for c in (10, 20, 30)]
    # The view it opens at: its limits (420 x 297), not the sample's.
    view = {12: "210.0", 22: "148.5", 40: "560.0"}
    at = out.index((2, "*Active"))
    end = next(i for i in range(at, len(out)) if out[i][0] == 0)
    out[at:end] = [(c, view.get(c, v)) for c, v in out[at:end]]
    path.write_bytes("".join(f"{c:>3}\n{v}\n" for c, v in out).encode("cp1252"))


def main():
    target = Path(sys.argv[1]) if len(sys.argv) > 1 else ROOT / "internal" / "craftapps" / "blank"
    target.mkdir(parents=True, exist_ok=True)
    xlsx(target / "blank.xlsx")
    docx(target / "blank.docx")
    pdf(target / "blank.pdf")
    figcraft(target / "blank.figcraft")
    dxf(target / "blank.dxf")
    (target / "blank.pptx").write_bytes((SAMPLES / "blank.pptx").read_bytes())


if __name__ == "__main__":
    main()
