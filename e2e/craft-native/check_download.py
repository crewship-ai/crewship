"""Open a downloaded Craft document with an independent library and compare it
with the uploaded original (Craft native agents QA, "Po stažení").

    python -I check_download.py --make-prefix-sample  # in the samples directory
    python -I check_download.py <app> <original> <downloaded>

Prints one JSON object: {"opens": bool, "error"?: str, ...facts}. The spec
decides what the facts must show for the change it asked for. Run it with
-I from an isolated venv holding openpyxl, python-docx, ezdxf and pypdf;
the files are untrusted and are only read.
"""

import hashlib
import io
import json
import re
import sys
import zipfile


def docx_digest(data):
    """WordCraft stamps each export. Compare every part except that timestamp."""
    with zipfile.ZipFile(io.BytesIO(data)) as archive:
        parts = {}
        for entry in archive.infolist():
            if entry.filename in parts:
                raise ValueError("duplicate DOCX part")
            body = archive.read(entry)
            if entry.filename == "docProps/core.xml":
                body = re.sub(rb'(<dcterms:modified(?: [^>]*)?>)[0-9T:.-]+Z(</dcterms:modified>)',
                              rb'\1\2', body, count=1)
            parts[entry.filename] = hashlib.sha256(body).hexdigest()
    return hashlib.sha256(json.dumps(parts, sort_keys=True).encode()).hexdigest()


def zip_parts(path):
    try:
        with zipfile.ZipFile(path) as z:
            return {i.filename: i.CRC for i in z.infolist()}
    except zipfile.BadZipFile:
        return None


def parts_facts(original, downloaded):
    a, b = zip_parts(original), zip_parts(downloaded)
    if a is None or b is None:
        return {}
    return {
        "parts_lost": sorted(set(a) - set(b)),
        "parts_added": sorted(set(b) - set(a)),
        "parts_changed": sorted(k for k in set(a) & set(b) if a[k] != b[k]),
    }


def xlsx(original, downloaded):
    import openpyxl

    prefix = str(original).endswith("formula-570.xlsx")

    def load(path):
        wb = openpyxl.load_workbook(path)
        charts = []
        for ws in wb.worksheets:
            for chart in ws._charts:
                rich = getattr(getattr(chart.title, "tx", None), "rich", None)
                label = "".join(run.t for par in getattr(rich, "p", []) for run in par.r)
                def ref(source):
                    target = getattr(source, "numRef", None) or getattr(source, "strRef", None)
                    return getattr(target, "f", "").replace("$", "").replace("'", "")
                charts.append((ws.title, getattr(chart, "type", None), label,
                               [(ref(series.cat), ref(series.val)) for series in chart.series]))
        cells = {}
        for ws in wb.worksheets:
            for row in ws.iter_rows(max_row=min(ws.max_row, 577 if prefix else 200), max_col=min(ws.max_column, 56 if prefix else 40)):
                for c in row:
                    if c.value is not None:
                        cells[f"{ws.title}!{c.coordinate}"] = str(c.value)
        return charts, cells, wb.sheetnames

    charts0, cells0, sheets0 = load(original)
    charts1, cells1, sheets1 = load(downloaded)
    with zipfile.ZipFile(downloaded) as z:
        chart_parts = [n for n in z.namelist() if n.startswith("xl/charts/chart")]
    operations = []
    added_graf = sheets0 == ["Sales"] and sheets1 == ["Sales", "Graf"]
    if added_graf and cells0 == cells1 and charts0 == charts1:
        operations.append("insert_sheet")
    copied = {f"Graf!{col}{row}": cells0.get(f"Sales!{col}{row}")
              for col in "ABCD" for row in range(1, 6)}
    if "Sales" in sheets1:
        expected = {
            "set_cell": {"Sales!H2": "QA-AGENT"},
            "write_range": {"Sales!H2": "71", "Sales!I2": "83"},
            "clear_range": {"Sales!A2": None, "Sales!A3": None},
            "replace_in_range": {"Sales!A2": "QA-North"},
        }
        for op, patch in expected.items():
            wanted = dict(cells0)
            for cell, value in patch.items():
                if value is None:
                    wanted.pop(cell, None)
                else:
                    wanted[cell] = value
            if cells1 == wanted and cells0 != wanted and charts1 == charts0:
                operations.append(op)
        if cells1 == cells0 and charts1 == charts0:
            with zipfile.ZipFile(downloaded) as archive:
                import xml.etree.ElementTree as ET
                root = ET.fromstring(archive.read("xl/worksheets/sheet1.xml"))
                # SpreadsheetML stores width with 5 px padding, truncated to 1/256
                # of a digit. The sample uses the standard 7 px digit width.
                stored_width = ((24 * 7 + 5) * 256 // 7) / 256
                if any(c.get("min") == c.get("max") == "8" and float(c.get("width", "0")) == stored_width for c in root.findall(".//{*}col")):
                    operations.append("set_column_width")
                if any(r.get("r") == "8" and float(r.get("ht", "0")) == 36 for r in root.findall(".//{*}row")):
                    operations.append("set_row_height")
    return {
        "operations": operations,
        "ceny_chart": sheets1 == ["Sales", "ceny"] and len(charts1) == 1
        and charts1[0][0] == "ceny" and bool(charts1[0][3])
        and all(value and value.startswith(("Sales!", "ceny!")) for _, value in charts1[0][3])
        and {k: v for k, v in cells1.items() if k.startswith("Sales!")} == cells0,
        "graf_chart": added_graf and cells1 == {**cells0, **copied} and charts1 == [
            ("Graf", "col", "Sales 2026", [("Graf!A2:A5", f"Graf!{col}2:{col}5") for col in "BCD"])],
        "sales_chart": ("Sales", "col", "Sales 2026",
                        [("Sales!A2:A5", f"Sales!{col}2:{col}5") for col in "BCD"]) in charts1,
        "prefix_replaced": prefix and all(
            cells0.get(f"L!B{row}") == f'="L_"&G{row}' and cells1.get(f"L!B{row}") == f'="P_"&G{row}'
            for row in range(8, 578)
        ) and sum(cells0.get(k) != cells1.get(k) for k in set(cells0) | set(cells1)) == 570,
        "charts_before": len(charts0), "charts_after": len(charts1), "chart_parts": len(chart_parts),
        "sheets_same": sheets0 == sheets1, "h2_matches": cells1.get("Sales!H2") == "QA-AGENT",
        "cells_changed": sorted(k for k in set(cells0) | set(cells1) if cells0.get(k) != cells1.get(k))[:50],
    }


def docx(original, downloaded):
    import docx as d

    doc0, doc1 = d.Document(original), d.Document(downloaded)
    p0 = [p.text for p in doc0.paragraphs]
    p1 = [p.text for p in doc1.paragraphs]

    def fmt(p):
        # The paragraph's formatting as a person sees it: style, alignment and the run formats used.
        runs = sorted({(r.bold, r.italic, r.underline, r.font.size.pt if r.font.size else None, r.font.name,
                       str(r.font.color.rgb) if r.font.color is not None and r.font.color.type is not None else None) for r in p.runs if r.text.strip()}, key=str)
        return {"style": p.style.name if p.style is not None else None, "alignment": str(p.alignment), "runs": [list(map(str, r)) for r in runs]}
    # Resolve the expected target from the input only. Never infer it from the changed paragraph.
    nonempty0 = [i for i, t in enumerate(p0) if t.strip()]
    second_reading = "second paragraph (heading counted)"
    changed = [i for i in range(max(len(p0), len(p1))) if (p0[i] if i < len(p0) else None) != (p1[i] if i < len(p1) else None)]
    return {
        "paragraphs_before": len(p0), "paragraphs_after": len(p1), "changed": changed[:50],
        # The "second paragraph" a person means: the second non-empty one.
        "second_paragraph_index": nonempty0[1] if len(nonempty0) > 1 else None,
        "second_reading": second_reading,
        "second_before": p0[nonempty0[1]] if len(nonempty0) > 1 else None,
        "second_after": p1[nonempty0[1]] if len(nonempty0) > 1 and nonempty0[1] < len(p1) else None,
        "second_format_before": fmt(doc0.paragraphs[nonempty0[1]]) if len(nonempty0) > 1 else None,
        "second_format_after": fmt(doc1.paragraphs[nonempty0[1]]) if len(nonempty0) > 1 and nonempty0[1] < len(doc1.paragraphs) else None,
    }


def dxf(original, downloaded):
    import ezdxf

    def doors(path):
        doc = ezdxf.readfile(path)
        out = {}
        for e in doc.modelspace():
            if e.dxf.layer.upper() != "A-DOOR":
                continue
            pts = []
            for attr in ("insert", "start", "center", "location"):
                if e.dxf.hasattr(attr):
                    pts.append(tuple(round(v, 4) for v in e.dxf.get(attr)))
            if e.dxftype() == "LWPOLYLINE":
                pts.extend(tuple(round(v, 4) for v in p[:2]) for p in e.get_points())
            out[e.dxf.handle] = (e.dxftype(), pts)
        units = doc.header.get("$INSUNITS", 0)
        return out, units, len(doc.modelspace())

    d0, units, n0 = doors(original)
    d1, _, n1 = doors(downloaded)
    moved = {}
    for h, (kind, pts) in d0.items():
        if h in d1 and d1[h][1] != pts and pts and d1[h][1]:
            dx = d1[h][1][0][0] - pts[0][0]
            dy = d1[h][1][0][1] - pts[0][1]
            moved[h] = {"type": kind, "dx": round(dx, 4), "dy": round(dy, 4)}
    return {"insunits": units, "entities_before": n0, "entities_after": n1, "doors": len(d0),
            "doors_lost": sorted(set(d0) - set(d1)), "doors_moved": moved}


def figcraft(original, downloaded):
    def nodes(path):
        with zipfile.ZipFile(path) as z:
            doc = json.loads(z.read("document.json"))
        ns = doc["nodes"]
        return ns if isinstance(ns, dict) else {str(n.get("id")): n for n in ns}

    n0, n1 = nodes(original), nodes(downloaded)
    recolored = []
    for k, node in n0.items():
        if k in n1 and json.dumps(node.get("fills"), sort_keys=True) != json.dumps(n1[k].get("fills"), sort_keys=True):
            recolored.append({"id": k, "name": node.get("name"), "type": node.get("type")})
    changed = [k for k in n0 if k in n1 and n0[k] != n1[k]]
    retexted = [{"id": k, "name": n0[k].get("name"), "before": n0[k].get("characters"), "after": n1[k].get("characters")}
                for k in n0 if k in n1 and n0[k].get("type") == "text" and n0[k].get("characters") != n1[k].get("characters")]

    def blue(fills):
        # A visible solid fill whose blue channel clearly leads: "modrá".
        for f in fills or []:
            c = f.get("color") or {}
            if f.get("type") == "solid" and f.get("visible", True) and c.get("b", 0) >= 0.5 and c.get("b", 0) > c.get("r", 0) + 0.2 and c.get("b", 0) > c.get("g", 0) + 0.1:
                return True
        return False
    for r in recolored:
        r["blue_after"] = blue(n1[r["id"]].get("fills"))

    # button-component.figcraft: component 99 "Button", instance 101 (label "Odeslat") and instance 103 "Zrušit".
    instance = None
    n101 = n1.get("101")
    if isinstance(n0.get("99"), dict) and n0["99"].get("type") == "component" and isinstance(n0.get("101"), dict):
        def colors(o):
            if isinstance(o, dict):
                if {"r", "g", "b"} <= set(o):
                    yield o
                for v in o.values():
                    yield from colors(v)
            elif isinstance(o, list):
                for v in o:
                    yield from colors(v)

        def texts(o):
            if isinstance(o, dict):
                for k, v in o.items():
                    if k in ("characters", "Label") and isinstance(v, str):
                        yield v
                    else:
                        yield from texts(v)
            elif isinstance(o, list):
                for v in o:
                    yield from texts(v)
        sub1 = [n1.get(k) for k in ("101", "102")]
        kind = (n101 or {}).get("kind") or {}
        instance = {
            "still_instance_of_99": kind.get("type") == "instance" and kind.get("component") == 99,
            "blue": any(c.get("b", 0) >= 0.5 and c.get("b", 0) > c.get("r", 0) + 0.2 and c.get("b", 0) > c.get("g", 0) + 0.1 for c in colors(sub1)),
            "texts_after": sorted(set(texts(sub1))),
            "unchanged_99_100_103_104": all(n0.get(k) == n1.get(k) for k in ("99", "100", "103", "104")),
            "changed_outside": sorted(k for k in changed if k not in ("101", "102")),
        }
        instance["text_ok"] = "Odeslat objednávku" in instance["texts_after"]
    return {"nodes_before": len(n0), "nodes_after": len(n1), "nodes_lost": sorted(set(n0) - set(n1))[:50],
            "recolored": recolored[:20], "retexted": retexted[:20], "changed": changed[:50], "instance": instance}


def pdf(original, downloaded):
    import pypdf

    def annots(path):
        r = pypdf.PdfReader(path)
        kinds, notes, highlights = [], [], []
        for number, page in enumerate(r.pages, 1):
            for a in page.get("/Annots") or []:
                item = a.get_object()
                kinds.append(str(item.get("/Subtype")))
                if kinds[-1] == "/Highlight":
                    highlights.append((number, *map(float, item["/Rect"])))
                if kinds[-1] in ("/Text", "/FreeText"):
                    notes.append(str(item.get("/Contents", "")).strip())
        text = "".join((p.extract_text() or "") for p in r.pages)
        return len(r.pages), kinds, text, notes, highlights

    pages0, a0, t0, notes0, old = annots(original)
    pages1, a1, t1, notes1, new = annots(downloaded)
    return {"pages_before": pages0, "pages_after": pages1, "annots_before": a0, "annots_after": a1,
            "highlights_added": a1.count("/Highlight") - a0.count("/Highlight"),
            "notes_added": len(notes1) - len(notes0),
            # smlouva-splatnost.pdf has a single payment line at baseline 652.
            # A highlight of the keyword alone misses the amount and deadline.
            "payment_line": any(n == 1 and 69 <= x <= 75 and 645 <= y <= 652
                                and 290 <= right <= 340 and 658 <= top <= 666
                                for n, x, y, right, top in new if (n, x, y, right, top) not in old),
            "due_note_added": notes1.count("Ověřit splatnost") - notes0.count("Ověřit splatnost") == 1,
            "text_same": t0 == t1 and pages0 == pages1}


CHECKS = {"gridcraft": xlsx, "wordcraft": docx, "cadcraft": dxf, "figcraft": figcraft, "pdfcraft": pdf}


def make_prefix_sample():
    """Synthetic five-sheet workbook for CRAFT_QA_GRIDCRAFT=prefix."""
    import random
    import openpyxl

    rng = random.Random(44)
    workbook = openpyxl.Workbook(write_only=True)
    with open("formula-570.xlsx", "xb") as target:
        for name in ("L", "Data2", "Data3", "Data4", "Data5"):
            sheet = workbook.create_sheet(name)
            for row in range(1, 578):
                values = [f"{rng.getrandbits(80):020x}" for _ in range(56)]
                if name == "L" and row >= 8:
                    values[1] = f'="L_"&G{row}'
                sheet.append(values)
        workbook.save(target)


def main():
    if sys.argv[1:] == ["--make-prefix-sample"]:
        make_prefix_sample()
        return
    if sys.argv[1:] == ["--docx-digest"]:
        print(docx_digest(sys.stdin.buffer.read()))
        return
    app, original, downloaded = sys.argv[1:4]
    out = {"app": app}
    try:
        out.update(CHECKS[app](original, downloaded))
        out["opens"] = True
    except Exception as e:  # The file did not open in the independent library.
        out["opens"] = False
        out["error"] = f"{type(e).__name__}: {e}"[:400]
    out.update(parts_facts(original, downloaded))
    print(json.dumps(out, ensure_ascii=False))


if __name__ == "__main__":
    main()
