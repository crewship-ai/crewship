"""Generate an exact-size inventory workbook and independently check every saved row."""

import argparse
import base64
import hashlib
import json
from io import BytesIO
from itertools import zip_longest
from pathlib import Path
from zipfile import ZIP_DEFLATED, ZipFile

from openpyxl import Workbook, load_workbook

SHEETS = ["Stock", "North", "South", "East", "West", "Central", "Depot", "Returns"]
HEADER = ("SKU", "Status", "Quantity", "Unit price", "Extended", "Inspection record")


def record(sheet, row):
    sku = f"{sheet}-{row:06d}"
    # A distinct synthetic instrument reading per lot.
    reading = base64.b64encode(hashlib.shake_256(sku.encode()).digest(3072)).decode()
    return sku, row % 73, 12, reading


def text(col, row, value):
    return f'<c r="{col}{row}" t="inlineStr"><is><t>{value}</t></is></c>'


def generate(path, target):
    # Stream worksheet rows into a normal XLSX template so we can measure
    # compressed bytes while writing. All values use the XML-safe alphabet above.
    template = BytesIO()
    workbook = Workbook(write_only=True)
    for name in SHEETS:
        workbook.create_sheet(name)
    workbook.save(template)
    counts = []
    with ZipFile(template) as source, path.open("wb") as stream, ZipFile(stream, "w", ZIP_DEFLATED) as book:
        for part in source.namelist():
            if not part.startswith("xl/worksheets/"):
                book.writestr(part, source.read(part))
        for i, name in enumerate(SHEETS, 1):
            with book.open(f"xl/worksheets/sheet{i}.xml", "w") as xml:
                xml.write(('<worksheet xmlns="http://schemas.openxmlformats.org/spreadsheetml/2006/main">'
                           '<sheetData><row r="1">'
                           + "".join(text(col, 1, title) for col, title in zip("ABCDEF", HEADER))
                           + '</row>').encode())
                row = 1
                # Allow for pending deflate output and the central directory.
                while stream.tell() < target * i // len(SHEETS) - 48 * 1024:
                    row += 1
                    sku, qty, price, reading = record(name, row)
                    xml.write((f'<row r="{row}">{text("A", row, sku)}{text("B", row, "Pending")}'
                               f'<c r="C{row}"><v>{qty}</v></c><c r="D{row}"><v>{price}</v></c>'
                               f'<c r="E{row}"><f>C{row}*D{row}</f><v>{qty*price}</v></c>'
                               f'{text("F", row, reading)}</row>').encode())
                xml.write(b'</sheetData></worksheet>')
                counts.append(row)
    # Fit the exact upload boundary with a short archive comment.
    gap = target - path.stat().st_size
    if not 0 <= gap <= 65535:
        raise ValueError(f"Unexpected ZIP size difference {gap}")
    with ZipFile(path, "a") as book:
        book.comment = b" " * gap
    if path.stat().st_size != target:
        raise ValueError("Wrong upload size")
    return counts


def verify(path, counts, marker):
    book = load_workbook(path, read_only=True, data_only=False)
    try:
        if book.sheetnames != SHEETS or len(counts) != len(SHEETS):
            raise ValueError("Unexpected worksheet list")
        for sheet, count in zip(book, counts):
            sheet.reset_dimensions()
            rows = sheet.iter_rows(values_only=True)
            if next(rows) != HEADER or count < 2:
                raise ValueError(f"Invalid header or empty sheet {sheet.title}")
            for row, actual in zip_longest(range(2, count + 1), rows):
                if row is None or actual is None:
                    raise ValueError(f"Wrong row count on {sheet.title}")
                status = marker if sheet.title == "Stock" and row == 2 else "Pending"
                sku, qty, price, reading = record(sheet.title, row)
                if actual != (sku, status, qty, price, f"=C{row}*D{row}", reading):
                    raise ValueError(f"Unexpected data or formula in {sheet.title} row {row}")
    finally:
        book.close()


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("path", type=Path)
    mode = parser.add_mutually_exclusive_group(required=True)
    mode.add_argument("--mib", type=int)
    mode.add_argument("--counts", type=json.loads)
    parser.add_argument("--marker", default="Pending")
    args = parser.parse_args()
    counts = generate(args.path, args.mib << 20) if args.mib is not None else args.counts
    verify(args.path, counts, args.marker)
    print(json.dumps(counts))
