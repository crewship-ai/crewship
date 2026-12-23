"""PDF files of the demo for lines of work: python3 kit_pdfs.py <showcase dir>. All amounts are made up."""
import shutil, sys
from pathlib import Path
from reportlab.lib.colors import HexColor as C
from reportlab.lib.pagesizes import A4
from reportlab.lib.utils import simpleSplit
from reportlab.pdfbase import pdfmetrics
from reportlab.pdfbase.ttfonts import TTFont
from reportlab.pdfgen.canvas import Canvas
from look import *
root = Path(sys.argv[1]); W, H = A4; L, X = 52, W - 52
for name, weight in (("P", 400), ("M", 500), ("S", 600)): pdfmetrics.registerFont(TTFont(name, manrope(weight)))
EUR = lambda v: f"€ {v:,.2f}"


class Sheet:
    def __init__(s, path, title, accent):
        path.parent.mkdir(parents=True, exist_ok=True)
        s.c = Canvas(str(path), pagesize=A4, invariant=1, initFontName="P"); s.accent = accent; s.c.setTitle(title); s.c.setAuthor("Crewship sample"); s.c.setCreator("Crewship demo"); s.paper()
    def paper(s): s.c.setFillColor(C(PAPER)); s.c.rect(0, 0, W, H, 0, 1)
    def page(s): s.c.showPage(); s.paper()
    def text(s, x, y, t, size=10, font="P", color=INK, right=False, tight=0):
        s.c.setFont(font, size); s.c.setFillColor(C(color)); w = pdfmetrics.stringWidth(t, font, size) + tight * len(t); s.c.drawString(x - w if right else x, y, t, charSpace=tight)
    def head(s, x, y, t, size=34, width=None):
        for line in simpleSplit(t, "M", size * .95, width or X - x): s.text(x, y, line, size, "M", tight=-size * .035); y -= size * 1.08
        return y
    def para(s, x, y, t, width, size=10, lead=15.5, color=MUTE):
        for line in simpleSplit(t, "P", size, width): s.text(x, y, line, size, color=color); y -= lead
        return y
    def card(s, x, y, w, h, color, r=16): s.c.setFillColor(C(color)); s.c.roundRect(x, y, w, h, r, 0, 1)
    def picture(s, file, x, y, w, h, r=18):
        from PIL import Image
        iw, ih = Image.open(file).size; k = max(w / iw, h / ih); s.c.saveState(); p = s.c.beginPath(); p.roundRect(x, y, w, h, r); s.c.clipPath(p, 0, 0)
        s.c.drawImage(str(file), x + (w - iw * k) / 2, y + (h - ih * k) / 2, iw * k, ih * k); s.c.restoreState()
    def line(s, y, color=LINE, a=L, b=X): s.c.setStrokeColor(C(color)); s.c.setLineWidth(.7); s.c.line(a, y, b, y)
    def table(s, y, heads, rows, at, step=27):
        for t, (x, r) in zip(heads, at): s.text(x, y, t, 8.5, "S", MUTE, r)
        s.line(y - 9, INK); y -= step
        for row in rows:
            for t, (x, r) in zip(row, at): s.text(x, y, t, 10, right=r)
            s.line(y - 9.5); y -= step
        return y
    def top(s, company, right, under): s.text(L, H - 60, company, 14, "S"); s.text(X, H - 58, right, 10.5, "S", right=True); s.text(X, H - 73, under, 9, color=MUTE, right=True)
    def foot(s, t): s.c.drawImage(LOGO, L, 33, 16 * LOGO_RATIO, 16, mask="auto"); s.text(L + 16 * LOGO_RATIO + 12, 38, t, 8.5, color=MUTE); s.text(X, 38, f"Page {s.c.getPageNumber()}", 8.5, color=MUTE, right=True)
    def save(s): s.c.save()


def quote(path):
    s = Sheet(path, "Quote: Motor bracket BR-120", VIOLET); s.top("Northlight Machining", "Quote Q-2027-031", "Valid for 30 days")
    s.head(L, H - 126, "Motor bracket BR-120", 30); s.para(L, H - 154, "200 pieces of drawing version C, steel S355, zinc plated. A sample, the company and all amounts are made up.", 280)
    s.picture(root / "app/part-bracket/pictures/bracket.jpg", 370, H - 232, X - 370, 128)
    items = [("Material, plate and boss", 200, 4.10), ("Laser cutting", 200, 1.85), ("Welding of the boss", 200, 2.40), ("Milling of the bearing seat", 200, 5.20), ("Zinc plating", 200, 1.30), ("Set-up and first piece", 1, 280), ("Transport", 1, 95)]
    y = s.table(H - 272, ("What", "Pieces", "Price for one", "Total"), [(n, str(q), EUR(p), EUR(q * p)) for n, q, p in items], ((L, 0), (330, 1), (430, 1), (X, 1)))
    net = round(sum(q * p for _, q, p in items), 2); s.card(300, y - 70, X - 300, 78, WASH[VIOLET]); s.text(318, y - 18, "Total without VAT", 10, color=MUTE); s.text(318, y - 50, EUR(net), 24, "M", tight=-.6); s.text(X - 16, y - 46, f"{EUR(net / 200)} for one piece", 9.5, color=MUTE, right=True)
    for h, t, x in (("Delivery", "Four weeks after you approve the quote and the drawing.", L), ("Included", "First piece with a measurement report and the material certificate.", L + 170), ("Payment", "30 days after delivery.", L + 340)): s.text(x, y - 112, h, 10.5, "S"); s.para(x, y - 129, t, 146, 9.5, 14)
    s.foot("Sample document from the Crewship demo"); s.save(); return net


def data_sheet(path):
    s = Sheet(path, "Desk lamp: data sheet", ORANGE); s.top("Harbour Goods", "Data sheet", "Desk lamp, blue")
    s.picture(root / "app/product-lamp/pictures/lamp.jpg", L, H - 400, X - L, 300); s.head(L, H - 446, "Desk lamp"); s.para(L, H - 472, "Two steel joints, a heavy base and a shade you turn with one finger.", 400, 11, 16)
    s.table(H - 520, ("What", "Value"), [("Material", "Steel, painted"), ("Size", "Height 58 cm, base 21 cm"), ("Weight", "2.4 kg"), ("Bulb", "E27, up to 9 W, not included"), ("Cable", "2 m, textile"), ("Warranty", "5 years")], ((L, 0), (240, 0)))
    s.foot("The company and the product are made up"); s.save()


def summary(path):
    s = Sheet(path, "Month in numbers: Corner Cycles", GREEN); s.top("Clear Ledger Accounting", "Corner Cycles", "Last month")
    s.card(L, H - 300, X - L, 200, WASH[GREEN], 24); y = s.head(L + 26, H - 150, "A good month. Sales are up, nothing is missing.", 28, 380); s.para(L + 26, y - 4, "All 38 papers are here and every payment has its receipt. The return is ready to file.", 330, 11, 16.5, INK)
    boxes = (("Sales", 42800, "+ 3,100 on the month before"), ("Costs", 29450, "+ 900 on the month before"), ("Left before tax", 42800 - 29450, "31 % of sales")); w = (X - L - 24) / 3
    for i, (n, v, t) in enumerate(boxes): x = L + i * (w + 12); s.card(x, H - 408, w, 92, SOFT); s.text(x + 16, H - 340, n, 9.5, color=MUTE); s.text(x + 16, H - 370, f"€ {v:,}", 21, "M", tight=-.6); s.text(x + 16, H - 392, t, 8.5, color=MUTE)
    costs = (("Goods", 18200), ("Wages", 7600), ("Rent and energy", 2350), ("Other", 1300)); assert sum(v for _, v in costs) == 29450
    y = H - 450; s.text(L, y, "Where the money went", 13, "S"); y -= 28
    for n, v in costs: s.text(L, y, n, 10); s.card(170, y - 4, 290, 13, SOFT, 6); s.card(170, y - 4, 290 * v / 18200, 13, GREEN, 6); s.text(X, y, f"€ {v:,}", 10, right=True); y -= 27
    y -= 18; s.text(L, y, "What we need from you", 13, "S")
    for t in ("Approve the return. It takes one click in the message we sent you.", "Tell us if you plan to buy a van this year. It changes the advance payments.", "Nothing else. See you next month."): y -= 22; s.card(L, y, 5, 5, GREEN, 2.5); s.text(L + 16, y - 1.5, t, 10)
    s.foot("Sample document. The companies and all numbers are made up."); s.save()


def catalogue(path):
    s = Sheet(path, "Spring catalogue", PINK); P = root / "source/pictures"
    s.picture(root / "app/product-lamp/pictures/lamp.jpg", 28, 250, W - 56, H - 278, 28); s.text(L, H - 74, "Harbour Goods", 14, "S"); s.head(L, 188, "Spring at home", 52); s.para(L, 150, "Four things for a room that works and rests.", 400, 13, 19)
    items = (("Desk lamp", 89, "Two joints and a heavy base. It stays where you put it.", root / "app/product-lamp/pictures/lamp.jpg", "Height 58 cm"), ("Oak shelf", 64, "Two boards on steel brackets, oiled by hand.", P / "shelf.jpg", "100 × 30 cm"), ("Wall hooks", 12, "Four hooks on an oak board, for coats and bags.", P / "hook.jpg", "Width 60 cm"), ("Linen cushion", 29, "A washable cover with a zip.", P / "cushion.jpg", "50 × 50 cm"))
    for page in (items[:2], items[2:]):
        s.page(); y = H - 52
        for n, price, t, f, size in page: s.picture(f, L, y - 250, X - L, 250, 22); s.text(L, y - 284, n, 22, "M", tight=-.6); s.text(X, y - 284, f"€ {price}", 22, "M", right=True, tight=-.6); s.para(L, y - 304, t, 340, 11, 16); s.text(X, y - 304, size, 10, color=MUTE, right=True); y -= 372
        s.foot("The shop, the products and the prices are made up")
    s.save()


net = quote(root / "app/part-bracket/docs/quote.pdf"); shutil.copy(root / "app/part-bracket/docs/quote.pdf", root / "app/app-blocks/docs/quote.pdf"); shutil.copy(root / "app/part-bracket/docs/quote.pdf", root / "file/bracket-quote.pdf")
data_sheet(root / "app/product-lamp/docs/data-sheet.pdf"); summary(root / "file/client-month-summary.pdf"); catalogue(root / "file/spring-catalogue.pdf"); print("quote", net)
