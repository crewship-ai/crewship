"""Word documents of the demo: python3 kit_docs.py <out dir>. WordCraft converts them to its own format.

Calibri, because Manrope is not one of the fonts the editor has. The colours are those of www.crewship.ai.
"""
import datetime, sys
from docx import Document
from docx.enum.table import WD_ROW_HEIGHT_RULE
from docx.oxml import OxmlElement
from docx.oxml.ns import qn
from docx.shared import Cm, Pt, RGBColor
from look import *
out = sys.argv[1]; WIDTH = 16.6
rgb = lambda h: RGBColor.from_string(h[1:])


class Doc:
    def __init__(s, title, lead, accent):
        s.d = Document(); slim(s.d); s.accent = accent; s.title = title; p = s.d.sections[0]; p.page_width, p.page_height = Cm(21), Cm(29.7); p.left_margin = p.right_margin = Cm(2.2); p.top_margin = Cm(1.8); p.bottom_margin = Cm(1.8)
        p.top_margin, p.header_distance = Cm(2), Cm(.75); mark = p.header.paragraphs[0].add_run().add_picture(LOGO, height=Cm(.62)); mark._inline.docPr.set("descr", "Crewship")
        for name, size, color, bold, before, after in (("Normal", 11, INK, False, 0, 6), ("Title", 28, INK, False, 6, 4), ("Heading 1", 15, INK, True, 18, 6), ("List Bullet", 11, INK, False, 0, 3), ("List Number", 11, INK, False, 0, 3)):
            t = s.d.styles[name]; t.font.name = "Calibri"; t.font.size = Pt(size); t.font.color.rgb = rgb(color); t.font.bold = bold; f = t.element.get_or_add_rPr().find(qn("w:rFonts"))
            for a in ("asciiTheme", "hAnsiTheme", "eastAsiaTheme", "cstheme"): f.attrib.pop(qn("w:" + a), None)
            for a in ("ascii", "hAnsi", "eastAsia", "cs"): f.set(qn("w:" + a), "Calibri")
            t.paragraph_format.space_before = Pt(before); t.paragraph_format.space_after = Pt(after); t.paragraph_format.line_spacing = 1 if name == "Title" else 1.15
        border = s.d.styles["Title"].element.pPr.find(qn("w:pBdr"))
        if border is not None: s.d.styles["Title"].element.pPr.remove(border)
        # The coloured block at the top, as the cards of the website
        t = s.grid(1, (WIDTH,)); c = t.rows[0].cells[0]; s.shade(c, WASH[accent]); t.rows[0].height = Cm(3.6); t.rows[0].height_rule = WD_ROW_HEIGHT_RULE.AT_LEAST
        p = c.paragraphs[0]; p.style = s.d.styles["Title"]; p.add_run(title); p.paragraph_format.space_before = Pt(18); q = c.add_paragraph(lead); q.paragraph_format.space_after = Pt(16); q.runs[0].font.size = Pt(12.5); q.runs[0].font.color.rgb = rgb(MUTE)
        for x in (p, q): x.paragraph_format.left_indent = Cm(.45)
    def gap(s): s.d.add_paragraph().paragraph_format.space_after = Pt(0); return s
    def grid(s, n, widths, lines=False):
        t = s.d.add_table(rows=n, cols=len(widths)); t.style = "Table Grid"; t.autofit = False; b = OxmlElement("w:tblBorders")
        for side in ("top", "left", "bottom", "right", "insideH", "insideV"):
            x = OxmlElement("w:" + side)
            for k, v in (("val", "single" if lines and side in ("bottom", "insideH") else "nil"), ("sz", "4"), ("space", "0"), ("color", LINE[1:])): x.set(qn("w:" + k), v)
            b.append(x)
        t._tbl.tblPr.append(b); i = OxmlElement("w:tblInd"); i.set(qn("w:w"), "108"); i.set(qn("w:type"), "dxa"); t._tbl.tblPr.append(i)
        for column, w in zip(t._tbl.tblGrid.findall(qn("w:gridCol")), widths): column.set(qn("w:w"), str(int(Cm(w).twips)))
        for row in t.rows:
            for c, w in zip(row.cells, widths): c.width = Cm(w)
        return t
    def shade(s, cell, color):
        e = OxmlElement("w:shd")
        for k, v in (("val", "clear"), ("color", "auto"), ("fill", color[1:])): e.set(qn("w:" + k), v)
        cell._tc.get_or_add_tcPr().append(e)
    def h(s, t): s.d.add_paragraph(t, style="Heading 1"); return s
    def p(s, *ts):
        for t in ts: s.last = s.d.add_paragraph(t)
        return s
    def bullets(s, *ts, style="List Bullet"):
        for t in ts: s.last = s.d.add_paragraph(t, style=style)
        return s
    def steps(s, *ts): return s.bullets(*ts, style="List Number")
    def table(s, widths, heads, *rows):
        t = s.grid(1 + len(rows), widths, True)
        for i, row in enumerate((heads, *rows)):
            for k, (c, text) in enumerate(zip(t.rows[i].cells, row)):
                q = c.paragraphs[0]; q.paragraph_format.space_before = q.paragraph_format.space_after = Pt(3.5); r = q.add_run(text); r.bold = i == 0 or k == 0; r.font.color.rgb = rgb(MUTE if i == 0 else INK); r.font.size = Pt(9.5 if i == 0 else 11)
                if i == 0: s.shade(c, SOFT)
        s.d.add_paragraph().paragraph_format.space_after = Pt(0); return s
    def comment(s, text, author="Casey (agent)", initials="C"): s.d.add_comment(s.last.runs, text=text, author=author, initials=initials); return s
    def save(s, name):
        c = s.d.core_properties; c.title = s.title; c.author = "Crewship sample"; c.comments = ""; c.created = c.modified = datetime.datetime(2026, 12, 23); s.d.save(f"{out}/{name}.docx")


Doc("How to share your work", "Everything you make starts private to you. You decide who sees it next.", SAIL) \
    .h("Who should see it").table((4.4, 5.4, 6.8), ("Who", "What to choose in Share", "What they can do"),
        ("One colleague", "Add the person", "Read, comment or edit, as you choose"), ("A crew", "Add the crew", "Its members open it from their library"), ("The whole company", "Everyone in this workspace", "Find it in Artifacts and read it"), ("Your client", "Client link", "Open one page, without an account")) \
    .h("Share in three steps").steps("Open the document and choose Share at the top.", "Add a person, a crew or the workspace and choose what they can do.", "Send them the link. It opens only for the people you added.") \
    .h("Before you share").bullets("Read the page once as the other person. Would they understand the first sentence?", "People with Read see the version you shared, not your later changes. Share again when the next version is ready.", "A client link is for an App. An owner or admin of the workspace turns client links on first, in Settings. Turn it off in Share when the job is done.") \
    .h("Agents and sharing").p("An agent can prepare a document and tell you it is ready. Only a person can share it.").save("how-to-share")

Doc("Handover protocol", "Harbour office, ground floor. Quayside Studio hands the finished office over to the client.", ORANGE) \
    .h("What we hand over").table((5.2, 7.2, 4.2), ("Part", "State", "Checked together"), ("Crew room, 57 m²", "Oak floor, six desks, sofa", "Yes / No"), ("Meeting room, 21 m²", "Table with six chairs", "Yes / No"), ("Server room, 10.5 m²", "Two racks, cooling, separate circuit", "Yes / No"), ("Kitchen, 8 m²", "Worktop, tiles, table", "Yes / No")) \
    .h("What is left to finish").table((9.4, 3.6, 3.6), ("What", "Who", "Until"), ("Paint a scratch by the kitchen door", "Studio", ""), ("Second key to the server room", "Studio", ""), ("", "", "")) \
    .h("Papers and keys").bullets("Floor plan and photos are on the client page Harbour office.", "Instructions for the cooling unit, printed and in the kitchen drawer.", "Keys: 4 × entrance, 2 × server room.") \
    .h("Signatures").table((8.3, 8.3), ("For the studio", "For the client"), ("Name:", "Name:"), ("Date:", "Date:"), ("Signature:", "Signature:")) \
    .p("A sample. The studio, the office and the people are made up.").save("handover-protocol")

Doc("Papers we still need", "A message to Bright Bakery about last month. An accountant approves it before it goes out.", GREEN) \
    .gap().p("Hello,", "thank you for 61 papers from last month. Three payments still have no receipt. When we have them, we can close the month and file your return.") \
    .table((3, 6.4, 3.4, 3.8), ("Paid on", "Supplier", "Amount", "What we need"), ("4th", "Flour & Co", "€ 412.50", "Invoice"), ("12th", "City Parking", "€ 18.00", "Receipt"), ("26th", "Oven Service", "€ 260.00", "Invoice")) \
    .h("How to send them").bullets("Take a photo with your phone, all four corners visible.", "Reply to this message and attach the photos. One message is enough.", "If a receipt is lost, write us what it was for. We will tell you what to do.") \
    .p("Could you send them by Friday? The return has to be filed in the last week of the month.").comment("I took the date from the checklist in Month close. Please check it before you approve.") \
    .p("Thank you, Clear Ledger Accounting").p("A sample. The companies and the amounts are made up.").save("papers-request")

Doc("Incident: backup did not finish", "What happened to the backup of Files, what it meant and what we changed.", TEAL) \
    .h("In short").p("The nightly backup of Files stopped at 3:05 AM because the backup disk was full. No data was lost. The previous backup is complete, so the service was one day behind its plan.") \
    .h("What happened").table((3, 13.6), ("Time", "Event"), ("3:05 AM", "The backup stopped, the disk had no free space."), ("3:06 AM", "The night check noticed it and an agent read the log."), ("3:10 AM", "The agent listed copies older than 90 days and asked for approval to remove them."), ("8:20 AM", "Jana approved it. 380 GB were freed."), ("9:45 AM", "The backup finished and one folder was restored as a test.")) \
    .h("Why it happened").p("The check watched whether a backup finished, not how much space was left. The disk had been filling for five weeks.").comment("The length of the nightly backup grew from 41 to 61 minutes in the last week. That was the first sign.", "Riley (agent)", "R") \
    .h("What we changed").bullets("The night check now warns at 80 % of the disk.", "Copies older than 90 days are listed every month and a person decides about them.", "A larger disk is ordered.") \
    .p("A sample. The services, the people and the times are made up.").save("incident-report")

Doc("Weekly report", "A template. Copy it, or ask an agent to fill it from your numbers every Friday.", VIOLET) \
    .h("The week in one sentence").p("Write what changed and whether it is good. Everything else on this page explains it.") \
    .h("Numbers").table((6.4, 3.4, 3.4, 3.4), ("What", "This week", "Last week", "Plan"), ("", "", "", ""), ("", "", "", ""), ("", "", "", "")) \
    .h("What went well").bullets("One result and why it happened") \
    .h("What needs a decision").table((8.4, 4.1, 4.1), ("Decision", "Who", "Until"), ("", "", ""), ("", "", "")) \
    .h("Next week").steps("The most important thing", "The second one").save("template-weekly-report")

Doc("Meeting notes", "A template. Paste your raw notes into chat and ask an agent to sort them into this page.", PINK) \
    .gap().table((4, 12.6), ("About", ""), ("Topic", ""), ("Date", ""), ("Who was there", "")) \
    .h("What we decided").steps("One decision in one sentence") \
    .h("What happens next").table((8.4, 4.1, 4.1), ("Task", "Who", "Until"), ("", "", ""), ("", "", ""), ("", "", "")) \
    .h("Open questions").bullets("What we could not answer today, and who finds out").save("template-meeting-notes")
