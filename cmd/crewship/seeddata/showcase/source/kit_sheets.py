"""Workbooks of the demo: python3 kit_sheets.py <out dir>. GridCraft calculates them afterwards, so results are stored."""
import sys
from openpyxl import Workbook
from openpyxl.drawing.image import Image
from openpyxl.formatting.rule import CellIsRule
from openpyxl.styles import Alignment, Border, Font, PatternFill, Side
from openpyxl.worksheet.datavalidation import DataValidation
from look import *
out = sys.argv[1]; EUR, NUM, PCT = '#,##0.00" EUR"', "#,##0", "0.0%"; EDIT = "#FFF3BF"
fill = lambda c: PatternFill("solid", start_color=c[1:], end_color=c[1:]); side = lambda c, s="thin": Side(style=s, color=c[1:])


class Sheet:
    """Rows from B. A cell is a value, a formula, or (value, number format[, 'edit'])."""
    def __init__(s, title, lead, accent, widths):
        s.w = Workbook(); s.s = s.w.active; s.s.title = title[:31]; s.s.sheet_view.showGridLines = False; s.accent = accent; s.n = len(widths); s.edits = []; s.title = title
        for i, x in enumerate((3, *widths)): s.s.column_dimensions[chr(65 + i)].width = x
        for r in (1, 2, 3, 4):
            for i in range(s.n): s.s.cell(r, 2 + i).fill = fill(WASH[accent])
        for r, h in ((1, 12), (2, 36), (3, 22), (4, 12), (5, 14)): s.s.row_dimensions[r].height = h
        s.put(2, 0, title, size=22); s.put(3, 0, lead, color=MUTE); s.y = 6
    def put(s, r, i, v, size=11, color=INK, bold=False, right=False, fmt=None, bg=None, border=None):
        c = s.s.cell(r, 2 + i); c.value = v; c.font = Font(name="Calibri", size=size, color=color[1:], bold=bold); c.alignment = Alignment(horizontal="right" if right else "left", vertical="center", indent=0 if right else 1)
        if fmt: c.number_format = fmt
        if bg: c.fill = fill(bg)
        if border: c.border = border
        return c
    def head(s, *names, right=()):
        for i, n in enumerate(names): s.put(s.y, i, n, size=10, color=MUTE, bold=True, right=i in right, bg=SOFT)
        s.s.row_dimensions[s.y].height = 24; s.y += 1; s.first = s.y
    def row(s, *cells, bold=False, last=False):
        for i, c in enumerate(cells):
            v, fmt, edit = (*c, None)[:3] if isinstance(c, tuple) else (c, None, None)
            s.put(s.y, i, v, bold=bold, right=fmt is not None, fmt=fmt, bg=EDIT if edit else WASH[s.accent] if last else None, border=Border(top=side(s.accent, "medium")) if last else Border(bottom=side(LINE)))
            if edit: s.edits.append(f"{chr(66 + i)}{s.y}")
        s.s.row_dimensions[s.y].height = 23; s.y += 1
    def part(s, t): s.y += 1; s.put(s.y, 0, t, size=14); s.s.row_dimensions[s.y].height = 28; s.y += 1
    def save(s, name, low="0"):
        if s.edits:
            v = DataValidation(type="decimal", operator="greaterThanOrEqual", formula1=low, showErrorMessage=True, errorTitle="Not a number", error="Write zero or a positive number.")
            for a in s.edits: v.add(a)
            s.s.add_data_validation(v)
        g = Image(LOGO); g.height, g.width = 26, 26 * LOGO_RATIO; s.s.add_image(g, f"{chr(65 + s.n)}2")
        p = s.s; p.page_setup.orientation = "landscape"; p.page_setup.fitToWidth = 1; p.page_setup.fitToHeight = 0; p.sheet_properties.pageSetUpPr.fitToPage = True; p.print_area = f"A1:{chr(65 + s.n)}{s.y - 1}"
        s.w.properties.title = s.title; s.w.properties.creator = "Crewship sample"; s.w.save(f"{out}/{name}.xlsx")


HINT = "Change the yellow cells, the rest is calculated. All numbers are samples."

s = Sheet("Payment matching", "One client, one month. The last column says what does not fit.", GREEN, (12, 28, 17, 17, 17, 24)); s.head("Paid on", "Supplier", "Paid", "On the paper", "Difference", "Result", right=(2, 3, 4))
for d, n, a, b in (("4th", "Flour & Co", 412.5, None), ("6th", "Dairy North", 268.4, 268.4), ("9th", "Packaging Plus", 131.75, 131.75), ("12th", "City Parking", 18, None), ("17th", "Energy Supply", 540, 540), ("21st", "Sugar Trade", 226.3, 262.3), ("26th", "Oven Service", 260, None)):
    y = s.y; s.row(d, n, (a, EUR), (b, EUR, 1), (f'=IF(D{y}="","",D{y}-E{y})', EUR), f'=IF(E{y}="","Paper is missing",IF(ABS(F{y})<0.01,"Matches","Amounts differ"))')
a, b = s.first, s.y - 1; s.row("All", "", (f"=SUM(D{a}:D{b})", EUR), (f"=SUM(E{a}:E{b})", EUR), (f"=SUM(F{a}:F{b})", EUR), "", bold=True, last=True)
s.part("What is left"); s.row("Matched", "", (f'=COUNTIF(G{a}:G{b},"Matches")', NUM)); s.row("Missing", "", (f'=COUNTIF(G{a}:G{b},"Paper is missing")', NUM)); s.row("Different", "", (f'=COUNTIF(G{a}:G{b},"Amounts differ")', NUM)); s.row("Done", "", (f"=D{s.y - 3}/COUNTA(C{a}:C{b})", PCT), bold=True)
for t, c in (("Matches", GREEN), ("Paper is missing", ORANGE), ("Amounts differ", "#B3380A")): s.s.conditional_formatting.add(f"G{a}:G{b}", CellIsRule(operator="equal", formula=[f'"{t}"'], font=Font(color=c[1:], bold=True)))
s.save("payment-matching")

s = Sheet("Quote calculation", HINT, VIOLET, (34, 17, 17, 17, 17)); s.head("Bracket BR-120, batch", "Pieces", "Cost of one", "Total", "Share", right=(1, 2, 3, 4)); a = s.y
s.row("Pieces in the batch", (200, NUM, 1), "", "", ""); n = f"$C${a}"; first = s.y; end = first + 6
for t, one, fixed in (("Material, plate and boss", 3.4, 0), ("Laser cutting", 1.55, 0), ("Welding of the boss", 2, 0), ("Milling of the bearing seat", 4.3, 0), ("Zinc plating", 1.1, 0), ("Set-up and first piece", 235, 1)):
    y = s.y; s.row(t, (1 if fixed else f"={n}", NUM), (one, EUR, 1), (f"=C{y}*D{y}", EUR), (f"=E{y}/$E${end}", PCT))
s.row("Cost", (f"={n}", NUM), (f"=E{end}/C{end}", EUR), (f"=SUM(E{first}:E{end - 1})", EUR), (f"=SUM(F{first}:F{end - 1})", PCT), bold=True, last=True)
s.part("Price"); m = s.y; s.row("Margin", (.18, PCT, 1)); s.row("Price without VAT", (f"=E{end}/(1-C{m})", EUR)); s.row("Price of one piece", (f"=C{m + 1}/C{end}", EUR), bold=True); s.row("Lowest price you agreed on", (15.5, EUR, 1)); s.row("Can you send it?", (f'=IF(C{m + 2}>=C{m + 3},"Yes","No, under the lowest price")', "General"), bold=True); s.save("quote-calculation")

s = Sheet("Campaign budget", HINT, ORANGE, (31, 17, 17, 17, 14, 17, 22)); s.head("Channel", "Plan", "Spent", "Left", "Inquiries", "Per inquiry", "State", right=(1, 2, 3, 4, 5))
for t, p, x, q in (("Search", 2200, 2100, 71), ("Social", 1500, 1700, 42), ("Newsletter", 500, 400, 24), ("Fairs", 1000, 800, 12)):
    y = s.y; s.row(t, (p, EUR, 1), (x, EUR, 1), (f"=C{y}-D{y}", EUR), (q, NUM, 1), (f"=IF(F{y}=0,0,D{y}/F{y})", EUR), f'=IF(E{y}<0,"Over the plan",IF(D{y}>0.9*C{y},"Almost spent","In the plan"))')
a, b = s.first, s.y - 1; y = s.y; s.row("All channels", *[(f"=SUM({c}{a}:{c}{b})", f) for c, f in (("C", EUR), ("D", EUR), ("E", EUR), ("F", NUM))], (f"=D{y}/F{y}", EUR), "", bold=True, last=True)
s.s.conditional_formatting.add(f"H{a}:H{b}", CellIsRule(operator="equal", formula=['"Over the plan"'], font=Font(color="B3380A", bold=True)))
s.part("What if"); m = s.y; s.row("Move from social to search", (400, EUR, 1)); s.row("More inquiries from search", (f"=C{m}/G{a}", "0")); s.row("Fewer inquiries from social", (f"=C{m}/G{a + 1}", "0")); s.row("Difference", (f"=C{m + 1}-C{m + 2}", "+0;-0;0"), bold=True); s.save("campaign-budget")

s = Sheet("Cloud costs", HINT, TEAL, (30, 14, 17, 17, 17, 17)); s.head("Service", "Pieces", "Price a month", "Per month", "Per year", "Share", right=(1, 2, 3, 4, 5)); end = s.first + 5
for t, q, p in (("Server for the web shop", 2, 46), ("Server for accounting", 1, 58), ("File storage, 1 TB", 2, 21), ("Backup storage, 1 TB", 3, 9), ("Mailboxes", 24, 4.2)):
    y = s.y; s.row(t, (q, NUM, 1), (p, EUR, 1), (f"=C{y}*D{y}", EUR), (f"=E{y}*12", EUR), (f"=E{y}/$E${end}", PCT))
a, b = s.first, s.y - 1; s.row("All services", "", "", (f"=SUM(E{a}:E{b})", EUR), (f"=SUM(F{a}:F{b})", EUR), (f"=SUM(G{a}:G{b})", PCT), bold=True, last=True)
s.part("Larger backup disk"); m = s.y; s.row("One more TB of backup", (1, NUM, 1)); s.row("Per month after the change", (f"=E{end}+C{m}*D{a + 3}", EUR)); s.row("More per year", (f"=(C{m + 1}-E{end})*12", EUR)); s.row("Limit for one month", (400, EUR, 1)); s.row("Does it fit?", (f'=IF(C{m + 1}<=C{m + 3},"Yes","No, over the limit")', "General"), bold=True); s.save("cloud-costs")

s = Sheet("Margins and stock", HINT, PINK, (28, 15, 15, 15, 12, 13, 13, 22)); s.head("Product", "Price", "Cost", "Margin", "Margin", "Sold a day", "In stock", "What to do", right=(1, 2, 3, 4, 5, 6)); names = (("Desk lamp", 89, 41, 6, 34), ("Wall hooks", 12, 4.6, 41, 410), ("Oak shelf", 64, 38, 9, 98), ("Linen cushion", 29, 13.5, 22, 264)); w = s.first + len(names) + 2
for t, p, c, q, k in names: y = s.y; s.row(t, (p, EUR, 1), (c, EUR, 1), (f"=C{y}-D{y}", EUR), (f"=E{y}/C{y}", PCT), (q, NUM, 1), (k, NUM, 1), f'=IF(G{y}=0,"Does not sell",IF(H{y}/G{y}<$C${w},"Order now","Enough"))')
a, b = s.first, s.y - 1; s.s.conditional_formatting.add(f"I{a}:I{b}", CellIsRule(operator="equal", formula=['"Order now"'], font=Font(color="B3380A", bold=True)))
s.part("Rules"); assert s.y == w; s.row("Order when it lasts under", (7, '0" days"', 1)); s.row("Margin a day", (f"=SUMPRODUCT(E{a}:E{b},G{a}:G{b})", EUR), bold=True); s.save("margins-and-stock")
