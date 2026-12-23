"""The Apps for the people a demo is shown to: python3 kits.py <app dir>

Three Apps for everybody (what a crew watches, a 3D showroom, every App block) and one page to open first for
each line of work. All of them use the look of www.crewship.ai. Pictures and models come from models.mjs, the
drawing from bracket.py and the PDFs from kit_pdfs.py. Every company, person and number is made up.
"""
import shutil
import json, os, re, sys
from datetime import date, timedelta
A = sys.argv[1]
SAIL, ORANGE, GREEN, VIOLET, TEAL, PINK = "#1B75FE", "#D9571E", "#12805F", "#7A55E0", "#0F7F90", "#C93A62"


# Rows are written around Wednesday 23 December 2026. The seed moves dates so that Monday 12 April 2027 is today.
MOVE = date(2027, 4, 12) - date(2026, 12, 21)
moved = lambda text: re.sub(r'(?<=")20\d\d-\d\d-\d\d(?=["T])', lambda d: str(date.fromisoformat(d[0]) + MOVE), text)


def app(slug, title, accent, screens, rows):
    os.makedirs(f"{A}/{slug}/rows", exist_ok=True); os.makedirs(f"{A}/{slug}/brand", exist_ok=True); shutil.copy(f"{A}/../source/pictures/crewship.png", f"{A}/{slug}/brand")
    def write(path, value):
        with open(f"{A}/{slug}/{path}", "w") as f: f.write(moved(json.dumps(value, indent=2, ensure_ascii=False)) + "\n")
    write("app.json", {"schema_version": 1, "lang": "en", "title": title, "logo": {"file": "brand/crewship.png", "alt": "Crewship"}, "theme": {"style": "crewship", "accent": accent}, "screens": screens})
    write("dashboard.json", {"schema_version": 1, "collections": list(rows)})
    for name, items in rows.items():
        documents = [{"id": i, "ifVersion": 0, "value": v} for i, v in (items.items() if isinstance(items, dict) else ((f"r{k + 1:02}", {"order": k + 1, **v}) for k, v in enumerate(items)))]
        write(f"rows/{name}.json", {"base_version": 1, "documents": documents})


screen = lambda i, title, *blocks: {"id": i, "title": title, "blocks": list(blocks)}
hero = lambda i, title, subtitle, picture=None, alt=None: {"id": i, "type": "hero", "title": title, "subtitle": subtitle, **({"image": {"file": f"pictures/{picture}.jpg", "alt": alt}} if picture else {})}
head = lambda i, text, level=1: {"id": i, "type": "heading", "level": level, "text": text}
say = lambda i, *text: {"id": i, "type": "text", "content": [{"list": t} if isinstance(t, list) else {"paragraph": t} for t in text]}
section = lambda i, title, *blocks: {"id": i, "type": "section", "title": title, "blocks": list(blocks)}
note = lambda i, title, *text: section(i, title, say(i + "-text", *text))
columns = lambda i, *cols: {"id": i, "type": "columns", "columns": [{"width": c[0], "blocks": list(c[1:])} if isinstance(c, tuple) else {"width": 1, "blocks": [c]} for c in cols]}
tabs = lambda i, *t: {"id": i, "type": "tabs", "tabs": [{"id": k, "title": n, "blocks": list(b)} for k, n, *b in t]}
metric = lambda i, label, source, fields, **k: {"id": i, "type": "metric", "label": label, "source": {"collection": source[0], "document": source[1]}, "fields": fields, **k}
rows = lambda name, sort="order", limit=None: {"collection": name, "sort": sort, **({"limit": limit} if limit else {})}
chart = lambda i, title, kind, name, label, series, **k: {"id": i, "type": "chart", "kind": kind, "title": title, "source": rows(name), "label": label, "series": [{"field": f, "name": n} for f, n in series], **k}
table = lambda i, title, name, *cols, sort="order": {"id": i, "type": "table", "title": title, "source": rows(name, sort), "columns": [dict(field=f, label=l, **({"format": x[0]} if x else {}), **({"align": "right"} if x and x[0] in ("number", "percent") else {})) for f, l, *x in cols]}
cards = lambda i, heading, name, sort="order", **fields: {"id": i, "type": "cards", "title": heading, "source": rows(name, sort), "fields": fields}
tasks = lambda i, title, name, due=True: {"id": i, "type": "tasks", "title": title, "source": rows(name), "fields": {"title": "task", "note": "note", **({"due": "due"} if due else {})}, "done": name + "-done"}
model = lambda i, title, name, description: {"id": i, "type": "model", "title": title, "file": f"models/{name}.glb", "image": {"file": f"pictures/{name}.jpg", "alt": f"The 3D model: {title}"}, "description": description}
field = lambda name, label, kind, **k: {"name": name, "label": label, "kind": kind, **k}
form = lambda i, title, submit, *fields, **k: {"id": i, "type": "form", "title": title, "submit": submit, **k, "fields": list(fields)}
T = lambda task, text, due=None: {"task": task, "note": text, **({"due": due} if due else {})}
ONE = {"done": True}
SAMPLE = "The company, the people and all numbers on this page are made up."

# ---------------------------------------------------------------- for everybody
app("crew-watch", "What your crew watches", SAIL, [
    screen("today", "Today",
        hero("cover", "Nothing goes quiet without you knowing.", "Deadlines, unanswered offers, missing papers. A routine looks every morning, an agent prepares the next step and you decide."),
        columns("numbers", metric("checked", "Checked this morning", ("today", "now"), {"value": "checked"}), metric("quiet", "In order", ("today", "now"), {"value": "ok"}), metric("open", "Need a person", ("today", "now"), {"value": "open", "delta": "change"}, good="down")),
        cards("found", "What went quiet", "found", title="what", subtitle="crew", text="next", status="status", state="state", date="day")),
    screen("how", "How it works",
        head("how-head", "Four steps, the same for every job"),
        columns("steps", note("s1", "1. Watch", "A routine starts on a schedule and compares dates and files. Most mornings it finds nothing and stops there."), note("s2", "2. Judge", "Only when something is wrong does an agent read the case and prepare the next step: a reminder, an offer, a list."),
            note("s3", "3. Decide", "The draft waits in your Inbox. Nothing leaves the company before a person approves it."), note("s4", "4. Show", "The result is a page, a sheet or a document that your client can open.")),
        table("last", "One case from start to end", "case", ("time", "Time"), ("step", "Step"), ("who", "Who"), ("result", "Result")),
        note("cost", "Why it stays cheap", "The morning check is a small script. The model you pay for is asked only about the few cases that need judgement.")),
    screen("work", "Your line of work",
        head("work-head", "What people ask a crew to watch"), table("watch", "Six examples", "work", ("field", "Line of work"), ("silent", "What goes quiet"), ("does", "What the crew does"), ("open", "Open in Artifacts")),
        note("sample", "Good to know", SAMPLE + " Tell an agent what you would hate to forget and ask for a routine that watches it.")),
], {
    "today": {"now": {"checked": 46, "ok": 42, "open": 4, "change": -2}},
    "found": [
        {"what": "Offer for the Miller garden has no answer", "crew": "Client jobs", "next": "Sent nine days ago. A short reminder is ready to send.", "status": "Waiting for you", "state": "warning", "day": "2026-12-22"},
        {"what": "Three receipts are missing for last month", "crew": "Finance", "next": "The list and a message for the client are ready.", "status": "Waiting for you", "state": "warning", "day": "2026-12-22"},
        {"what": "Last night's backup did not finish", "crew": "IT", "next": "The disk was full. The agent proposes which old copies to remove.", "status": "Decide today", "state": "critical", "day": "2026-12-23"},
        {"what": "Desk lamp sells faster than it arrives", "crew": "Shop", "next": "Stock ends in five days. An order for 120 pieces is prepared.", "status": "Waiting for you", "state": "warning", "day": "2026-12-23"}],
    "case": [{"time": "6:00 AM", "step": "Compare sent offers with replies", "who": "Routine", "result": "1 of 14 has no answer"}, {"time": "6:01 AM", "step": "Read the offer and the last messages", "who": "Agent Casey", "result": "Client asked about the terrace"},
        {"time": "6:02 AM", "step": "Write a reminder with the answer", "who": "Agent Casey", "result": "Draft ready"}, {"time": "8:15 AM", "step": "Read the draft and approve it", "who": "Eva", "result": "Approved"}, {"time": "8:15 AM", "step": "Send it and write it down", "who": "Routine", "result": "Sent"}],
    "work": [{"field": "Jobs for clients", "silent": "Offers without an answer, decisions the client owes you", "does": "Reminds, updates the client page", "open": "Harbour office"}, {"field": "Accounting", "silent": "Missing receipts, dates of returns", "does": "Matches payments, asks for papers", "open": "Month close"},
        {"field": "Manufacturing", "silent": "Late material, old drawing versions", "does": "Compares versions, prepares the quote", "open": "Motor bracket"}, {"field": "Agencies", "silent": "Campaigns over budget, late reports", "does": "Collects numbers, writes the report", "open": "Client report"},
        {"field": "IT", "silent": "Backups, certificates, updates", "does": "Checks every night, prepares the fix", "open": "Service status"}, {"field": "Online shops", "silent": "Stock, returns, unanswered questions", "does": "Watches stock, prepares orders", "open": "Shop this morning"}],
})

app("showroom", "3D showroom", TEAL, [
    screen("machine", "Machine",
        head("machine-head", "Planetary gearbox"), say("machine-text", "Turn it with your finger or mouse. The second tab shows every part along the shaft."),
        tabs("gear", ("whole", "Assembled", model("gear-whole", "Planetary gearbox, assembled", "gearbox", "Ring with 36 teeth, three planet gears and a sun gear.")), ("apart", "Taken apart", model("gear-parts", "Planetary gearbox, taken apart", "gearbox-parts", "The carrier, the ring, the planet gears and the sun gear with its shaft."))),
        table("parts", "Parts", "parts", ("part", "Part"), ("pieces", "Pieces", "number"), ("material", "Material"), ("teeth", "Teeth", "number")),
        note("machine-crew", "What a crew does here", "Keeps the parts list, versions and drawings together and prepares the quote. Your customer turns the part around without a CAD program.")),
    screen("house", "House",
        head("house-head", "Lakeside house"), model("house-model", "Lakeside house", "house", "Two floors, a terrace and a small pool."),
        columns("house-info", note("house-crew", "What a crew does here", "Files the site photos, writes the diary and watches the schedule."), note("house-client", "What the client sees", "The house from every side, the drawings and the questions that wait for an answer."))),
    screen("game", "Game world",
        head("game-head", "Lighthouse island"), model("game-model", "Lighthouse island", "island", "A level with a lighthouse, a boat and a chest."),
        columns("game-info", note("game-crew", "What a crew does here", "Collects feedback from testers, sorts it into issues and writes the release notes."), note("game-client", "What the publisher sees", "The new level in the browser, before there is a build to install."))),
    screen("product", "Product",
        head("product-head", "Desk lamp"), model("product-model", "Desk lamp", "lamp", "Two joints, a heavy base and a turning shade."),
        columns("product-info", note("product-crew", "What a crew does here", "Writes the product texts, fills the price list and prepares the catalogue."), note("product-client", "What a buyer sees", "The lamp from every side, on a phone as well."))),
    screen("yours", "Add yours", head("yours-head", "Show your own model"), say("yours-text", "Export it as GLB, attach the file in chat and ask an agent to put it on a page. Models in other formats, such as STEP, have to be converted to GLB first.", "The four models here were drawn for this demo.")),
], {"parts": [{"part": "Ring gear", "pieces": 1, "material": "Steel, painted", "teeth": 36}, {"part": "Planet gear", "pieces": 3, "material": "Bronze", "teeth": 12}, {"part": "Sun gear", "pieces": 1, "material": "Hardened steel", "teeth": 12}, {"part": "Carrier with pins", "pieces": 1, "material": "Steel"}, {"part": "Bolt M8", "pieces": 8, "material": "Steel 8.8"}]})

app("app-blocks", "Everything an App can do", VIOLET, [
    screen("read", "Read",
        hero("cover", "Everything an App can do", "An agent builds a page from these blocks. Tell it what the page is for, it chooses and fills them.", "ship", "A sailing ship heads for a green island with a lighthouse"),
        columns("words", note("text", "Text", "Headings, paragraphs and lists. This card is a section, and three sections stand next to each other in columns."), note("list", "Lists", ["Sections group what belongs together", "Columns put it side by side", "Tabs hide what you need less often"]), note("theme", "One look", "A page has a style, one colour, rounded or sharp corners, and a light and a dark version.")),
        tabs("tabs", ("one", "First tab", say("tab-1", "Tabs keep a long page short.")), ("two", "Second tab", say("tab-2", "Each tab can hold any other block: a chart, a photo or a form.")))),
    screen("numbers", "Numbers",
        head("numbers-head", "Numbers that stay current"), say("numbers-text", "Numbers are rows of data, kept apart from the design. New rows change the page without a new version."),
        columns("metrics", metric("value", "Value with a change", ("now", "week"), {"value": "runs", "delta": "change"}, good="up"), metric("target", "Value with a target", ("now", "week"), {"value": "closed", "target": "planned"}, good="up"), metric("share", "Share", ("now", "week"), {"value": "share"}, format="percent")),
        columns("charts", chart("bars", "Bars", "bar", "days", "day", [("done", "Done"), ("stopped", "Stopped")]), chart("lines", "Lines", "line", "days", "day", [("done", "Done"), ("stopped", "Stopped")])),
        table("table", "Table", "formats", ("what", "What"), ("count", "Number", "number"), ("part", "Percent", "percent"), ("day", "Date", "date"), ("at", "Time where you are", "datetime"))),
    screen("see", "Pictures and files",
        head("see-head", "Pictures, 3D, drawings and files"),
        {"id": "strip", "type": "gallery", "title": "Gallery", "layout": "strip", "images": [{"file": f"pictures/{f}.jpg", "alt": a, "caption": c} for f, a, c in (("ask", "A chat with an agent", "Tap a picture to see it large"), ("repeat", "A week with a planned report", "A gallery can be a strip"), ("share", "A library of artifacts", "or a grid"))]},
        cards("cards", "Cards", "cards", title="name", date="day", text="text", image="picture", image_alt="alt", status="status", state="state"),
        model("model", "3D model", "house", "A GLB file. Turn it, zoom in, open it over the whole screen."),
        {"id": "drawing", "type": "drawing", "title": "Drawing", "file": "docs/motor-bracket.dxf", "description": "A DXF file with layers and dimensions"},
        {"id": "file", "type": "file", "title": "File to open", "file": "docs/quote.pdf", "description": "A PDF opens right here"}),
    screen("together", "Work together",
        head("together-head", "Things people do on the page"), tasks("tasks", "Tasks to tick off", "todo"),
        cards("entries", "Messages", "messages", "-sent_at", title="what", date="sent_at", text="note"),
        form("message", "A form that adds a row", "Add a message", field("what", "In a few words", "text", required=True), field("note", "Details", "long_text"), collection="messages", author=True),
        form("answers", "Questions, one set of answers for each person", "Send answers", field("first", "What would you build first?", "choice", options=["A page for a client", "A report", "A list to watch"]), field("team", "Would your team use it?", "yes_no"), field("why", "What for?", "long_text"), answers=True)),
], {
    "now": {"week": {"runs": 148, "change": 12, "closed": 31, "planned": 35, "share": 0.932}},
    "days": [{"day": d, "done": a, "stopped": b} for d, a, b in (("Mon", 17, 1), ("Tue", 24, 2), ("Wed", 30, 1), ("Thu", 21, 3), ("Fri", 32, 2))],
    "formats": [{"what": "Report", "count": 1240, "part": 0.62, "day": "2026-12-18", "at": "2026-12-18T15:12:00Z"}, {"what": "Price offer", "count": 86, "part": 0.38, "day": "2026-12-21", "at": "2026-12-21T09:30:00Z"}],
    "cards": [{"name": "A card with a picture", "day": "2026-12-21", "text": "Good for news, products and people.", "picture": "pictures/ask.jpg", "alt": "A chat with an agent", "status": "In order", "state": "ok"}, {"name": "A card with a state", "day": "2026-12-22", "text": "The words say what is going on, the colour how urgent it is.", "picture": "pictures/share.jpg", "alt": "A library of artifacts", "status": "Take a look", "state": "warning"}],
    "todo": {"open": T("Open every screen of this page", "The bar at the top"), "turn": T("Turn the 3D model", "Pictures and files"), "ask": T("Ask an agent for a page like this", "Say what it is for and attach your files", "2026-12-30")}, "todo-done": {"open": ONE},
    "messages": [{"what": "The first message", "note": "Fill in the form below and yours appears here.", "sent_at": "2026-12-22T09:00:00Z"}],
})

# ---------------------------------------------------------------- accounting
papers = [("Bright Bakery", 64, 61), ("Corner Cycles", 38, 38), ("Fern Studio", 27, 25), ("North Dental", 52, 52), ("Old Mill Cafe", 71, 66)]
received, expected = sum(p[2] for p in papers), sum(p[1] for p in papers)
app("month-close", "Month close", GREEN, [
    screen("month", "Last month",
        hero("cover", "Last month, five clients, one page.", "What is done, what is missing and whose turn it is. The crew updates it every morning."),
        columns("numbers", metric("received", "Papers received", ("month", "last"), {"value": "received", "target": "expected"}, good="up"), metric("matched", "Payments matched", ("month", "last"), {"value": "matched"}, format="percent"), metric("closed", "Clients closed", ("month", "last"), {"value": "closed", "target": "clients"}, good="up")),
        cards("clients", "Clients", "clients", title="name", subtitle="papers", text="next", status="status", state="state")),
    screen("missing", "Missing papers",
        head("missing-head", "Ten papers are missing"), table("missing-list", "Payments without a receipt", "missing", ("client", "Client"), ("day", "Paid on"), ("supplier", "Supplier"), ("amount", "Amount in €", "number"), ("asked", "Asked", "date")),
        note("missing-next", "What happens next", "The agent has written one short message for each client. Nothing is sent before an accountant approves it.")),
    screen("steps", "Closing steps", head("steps-head", "Before the return goes out"), tasks("close", "Checklist", "close"), chart("speed", "Days to closed books, month before last", "bar", "speed", "client", [("days", "Days")], unit="days")),
    screen("about", "How it is done", head("about-head", "Who does what"), columns("about-columns", note("crew", "The crew", "Collects papers, matches them with payments and lists what does not fit."), note("person", "The accountant", "Decides on every unclear item and approves each message and each return."), note("client", "The client", "Gets one short list instead of ten e-mails.")), note("sample", "Good to know", SAMPLE + " The samples Payment matching, Client summary and Request for documents belong to the same story.")),
], {
    "month": {"last": {"received": received, "expected": expected, "matched": 0.94, "closed": 2, "clients": 5}},
    "clients": [{"name": n, "papers": f"{g} of {e} papers", "next": t, "status": s, "state": q} for (n, e, g), (t, s, q) in zip(papers, (("Three receipts are missing", "Waiting for client", "warning"), ("Return is ready to file", "Closed", "ok"), ("Two invoices have no payment", "Waiting for client", "warning"), ("Return is ready to file", "Closed", "ok"), ("Five receipts, cash does not add up", "Accountant decides", "critical")))],
    "missing": [{"client": c, "day": d, "supplier": s, "amount": a, "asked": "2026-12-21"} for c, d, s, a in (("Bright Bakery", "4th", "Flour & Co", 412.5), ("Bright Bakery", "12th", "City Parking", 18), ("Bright Bakery", "26th", "Oven Service", 260), ("Fern Studio", "9th", "Print House", 184.9), ("Fern Studio", "23rd", "Rail tickets", 67.4),
        ("Old Mill Cafe", "2nd", "Green Market", 96.2), ("Old Mill Cafe", "8th", "Green Market", 88.1), ("Old Mill Cafe", "15th", "Coffee Roasters", 540), ("Old Mill Cafe", "19th", "Glassware Shop", 132.6), ("Old Mill Cafe", "28th", "Green Market", 101.3))],
    "close": {"collect": T("Collect papers", "A list of what is missing for each client", "2026-12-21"), "match": T("Match payments", "The sheet Payment matching", "2026-12-23"), "ask": T("Ask clients for the rest", "An accountant approves each message", "2026-12-28"), "review": T("Go through unclear items", "Cash of Old Mill Cafe first", "2026-12-30"), "file": T("File the returns", "Always a person", "2027-01-08")}, "close-done": {"collect": ONE},
    "speed": [{"client": c[0], "days": d} for c, d in zip(papers, (11, 6, 9, 5, 14))],
})
assert expected - received == 10

# ---------------------------------------------------------------- manufacturing
app("part-bracket", "Motor bracket", VIOLET, [
    screen("part", "Part",
        head("head", "Motor bracket BR-120"), say("text", "One page for one part: the model, the drawing, the versions and the quote. This is what the customer opens."),
        model("model", "Motor bracket BR-120", "bracket", "Plate 120 × 85 × 12 mm with a bearing seat Ø32 H7."),
        columns("numbers", metric("weight", "Weight", ("part", "br-120"), {"value": "weight"}, unit="kg"), metric("batch", "Pieces in a batch", ("part", "br-120"), {"value": "batch"}), metric("time", "Delivery", ("part", "br-120"), {"value": "weeks"}, unit="weeks")),
        table("data", "Data", "data", ("what", "What"), ("value", "Value"))),
    screen("drawing", "Drawing",
        head("drawing-head", "Drawing, version C"), {"id": "dxf", "type": "drawing", "title": "Motor bracket BR-120", "file": "docs/motor-bracket.dxf", "description": "Dimensions in millimetres"},
        table("versions", "Versions", "versions", ("version", "Version"), ("day", "Day", "date"), ("change", "What changed"), ("who", "Approved by"), sort="-day")),
    screen("making", "Making it", head("making-head", "From order to delivery"), cards("operations", "Operations", "operations", title="step", subtitle="machine", text="note", status="status", state="state"), tasks("checks", "Checks before delivery", "checks", due=False)),
    screen("quote", "Quote", head("quote-head", "Quote for 200 pieces"), {"id": "pdf", "type": "file", "title": "Quote Q-2027-031", "file": "docs/quote.pdf", "description": "One page. All amounts are made up."},
        form("answer", "Your answer", "Send answer", field("version", "Is version C the right one?", "yes_no", required=True), field("pieces", "How many pieces do you need?", "choice", options=["50", "200", "500"]), field("surface", "Which surface?", "choice", options=["Plain", "Zinc plated", "Painted"]), field("note", "Anything else?", "long_text"), answers=True), note("sample", "Good to know", SAMPLE)),
], {
    "part": {"br-120": {"weight": 0.92, "batch": 200, "weeks": 4}},
    "data": [{"what": w, "value": v} for w, v in (("Material", "Steel S355"), ("Plate", "120 × 85 × 12 mm, corners R8"), ("Bearing seat", "Ø32 H7, boss Ø48 × 14 mm"), ("Holes", "4 × Ø9, spacing 95 × 60 mm"), ("Surface", "Zinc plated, 8 µm"))],
    "versions": [{"version": "A", "day": "2026-10-05", "change": "First drawing", "who": "Martin"}, {"version": "B", "day": "2026-11-09", "change": "Hole spacing 90 changed to 95 mm", "who": "Martin"}, {"version": "C", "day": "2026-12-07", "change": "Bearing seat Ø30 changed to Ø32 H7", "who": "Jana"}],
    "operations": [{"step": s, "machine": m, "note": n, "status": t, "state": q} for s, m, n, t, q in (("Cut the plate", "Laser", "200 of 200 pieces", "Done", "ok"), ("Weld the boss", "Welding cell", "200 of 200 pieces", "Done", "ok"), ("Mill the bearing seat", "Mill 2", "140 of 200 pieces, tool changed after 100", "Running", "ok"), ("Zinc plating", "Partner company", "Truck is booked for Tuesday", "Planned", "warning"))],
    "checks": {"seat": T("Measure the bearing seat", "Every tenth piece, limits 32.000 and 32.025 mm"), "holes": T("Check hole spacing", "95 × 60 mm, first and last piece"), "version": T("Compare the version on the order with the drawing", "The crew does this for every order"), "papers": T("Add the material certificate", "PDF from the supplier")}, "checks-done": {"version": ONE},
})

# ---------------------------------------------------------------- agencies
months = [("Jul", 4200, 96), ("Aug", 4100, 101), ("Sep", 4600, 118), ("Oct", 4800, 131), ("Nov", 5000, 149)]
channels = [("Search", 2100, 71), ("Social", 1700, 42), ("Newsletter", 400, 24), ("Fairs", 800, 12)]
assert (sum(c[1] for c in channels), sum(c[2] for c in channels)) == months[-1][1:]
app("client-report", "Client report", ORANGE, [
    screen("month", "November",
        hero("cover", "Corner Cycles in November", "149 inquiries, 18 more than in October. Search brought almost half of them."),
        columns("numbers", metric("inquiries", "Inquiries", ("month", "now"), {"value": "inquiries", "delta": "change"}, good="up"), metric("spent", "Spent", ("month", "now"), {"value": "spent", "target": "budget"}, unit="€", good="down"), metric("price", "Cost of one inquiry", ("month", "now"), {"value": "each", "delta": "each_change"}, unit="€", good="down")),
        columns("charts", chart("trend", "Inquiries by month", "line", "months", "month", [("inquiries", "Inquiries")]), chart("channels-chart", "Inquiries by channel", "bar", "channels", "channel", [("inquiries", "Inquiries")])),
        note("words", "In plain words", "The new pages about city bikes work: people who come from search stay longer and ask more often. Social posts cost more per inquiry than in October, so we propose to move part of that budget.")),
    screen("detail", "Channels", head("detail-head", "Where the money went"), table("channels", "Channels", "channels", ("channel", "Channel"), ("spent", "Spent in €", "number"), ("inquiries", "Inquiries", "number"), ("each", "€ per inquiry", "number"))),
    screen("next", "Next month", head("next-head", "What we propose for December"), tasks("plan", "Plan", "plan", due=False),
        form("decision", "Your decision", "Send decision", field("move", "Move € 400 from social to search?", "yes_no", required=True), field("topic", "Which topic should we write about next?", "choice", options=["Winter service", "Cargo bikes", "Bikes for children"]), field("note", "Anything else?", "long_text"), answers=True)),
    screen("made", "How it is made", head("made-head", "A report nobody has to write by hand"), columns("made-columns", note("collect", "Collected", "On the first working day a routine reads the exports of every channel."), note("written", "Written", "An agent compares months and writes the summary in the words of your agency."), note("approved", "Approved", "An account manager reads it. Only then does the client get the link.")), note("sample", "Good to know", SAMPLE)),
], {
    "month": {"now": {"inquiries": 149, "change": 18, "spent": 5000, "budget": 5200, "each": round(5000 / 149, 1), "each_change": round(5000 / 149 - 4800 / 131, 1)}},
    "months": [{"month": m, "spent": s, "inquiries": n} for m, s, n in months], "channels": [{"channel": c, "spent": s, "inquiries": n, "each": round(s / n, 1)} for c, s, n in channels],
    "plan": {"winter": T("Write the page about winter service", "Draft is ready to read"), "photos": T("New photos of cargo bikes", "Half a day in the shop"), "budget": T("Set the budget for January", "After your decision below")}, "plan-done": {"winter": ONE},
})

# ---------------------------------------------------------------- IT teams
app("service-status", "Service status", TEAL, [
    screen("now", "Now",
        hero("cover", "Three services fine, one needs you.", "Backups, certificates and versions, checked every night at two."),
        columns("numbers", metric("backups", "Backups finished", ("night", "last"), {"value": "backups", "target": "backups_all"}, good="up"), metric("certificates-ok", "Certificates in order", ("night", "last"), {"value": "certificates", "target": "certificates_all"}, good="up"), metric("updates", "Updates waiting", ("night", "last"), {"value": "updates", "delta": "change"}, good="down")),
        cards("services", "Services", "services", title="name", subtitle="where", text="note", status="status", state="state")),
    screen("checks", "Checks", head("checks-head", "What was checked last night"), table("certificates", "Certificates", "certificates", ("name", "Name"), ("ends", "Ends", "date"), ("renews", "Renewal")), table("backups-table", "Backups", "backups", ("service", "Service"), ("at", "Finished", "datetime"), ("size", "Size in GB", "number"), ("restore", "Last tested restore", "date")), chart("nights", "Length of the nightly backup", "line", "nights", "night", [("minutes", "Minutes")], unit="min")),
    screen("incident", "Last incident", head("incident-head", "The backup disk was full"), table("timeline", "Timeline", "timeline", ("time", "Time"), ("event", "What happened"), ("who", "Who")), tasks("after", "So it does not happen again", "after")),
    screen("about", "How it works", head("about-head", "A night watch that asks first"), columns("about-columns", note("watch", "Watch", "A routine runs the checks and writes the rows you see here."), note("fix", "Prepare", "When a check fails, an agent reads the log and prepares a fix."), note("ask", "Ask", "A person approves it. The crew changes nothing on your servers on its own.")), note("sample", "Good to know", "The services, dates and numbers on this page are made up.")),
], {
    "night": {"last": {"backups": 3, "backups_all": 4, "certificates": 2, "certificates_all": 3, "updates": 5, "change": -3}},
    "services": [{"name": n, "where": w, "note": t, "status": s, "state": q} for n, w, t, s, q in (("Web shop", "Server A", "Answers in 180 ms", "Fine", "ok"), ("Accounting", "Server B", "Update 14.2 is waiting", "Fine", "ok"), ("Files", "Server B", "Last night's backup stopped, disk full", "Decide today", "critical"), ("Mail", "Partner company", "Certificate ends in about two weeks", "Take a look", "warning"))],
    "certificates": [{"name": "mail.example.com", "ends": "2027-01-04", "renews": "By hand, reminder sent"}, {"name": "shop.example.com", "ends": "2027-02-19", "renews": "Automatic"}, {"name": "files.example.com", "ends": "2027-03-02", "renews": "Automatic"}],
    "backups": [{"service": "Web shop", "at": "2026-12-23T02:14:00Z", "size": 38.2, "restore": "2026-12-06"}, {"service": "Accounting", "at": "2026-12-23T02:31:00Z", "size": 12.7, "restore": "2026-12-06"}, {"service": "Files", "at": "2026-12-22T03:05:00Z", "size": 412, "restore": "2026-11-08"}, {"service": "Mail", "at": "2026-12-23T02:40:00Z", "size": 54.9, "restore": "2026-12-06"}],
    "nights": [{"night": d, "minutes": m} for d, m in (("Wed", 41), ("Thu", 42), ("Fri", 44), ("Sat", 43), ("Sun", 47), ("Mon", 52), ("Tue", 61))],
    "timeline": [{"time": t, "event": e, "who": w} for t, e, w in (("3:05 AM", "The backup of Files stopped", "Routine"), ("3:06 AM", "Read the log: the disk is full", "Agent Riley"), ("3:09 AM", "Listed copies older than 90 days, 380 GB", "Agent Riley"), ("3:10 AM", "Asked for approval to remove them", "Agent Riley"), ("Now", "Waiting for a person", "Inbox"))],
    "after": {"approve": T("Decide about the old copies", "The list is in the Inbox", "2026-12-23"), "limit": T("Warn at 80 % of the disk", "One more line in the nightly check", "2026-12-28"), "disk": T("Order a larger disk", "The offer is in the sheet Cloud costs", "2027-01-08")}, "after-done": {"limit": ONE},
})

# ---------------------------------------------------------------- online shops
sales = [("Desk lamp", 6, 89, 34), ("Wall hook", 41, 12, 410), ("Oak shelf", 9, 64, 98), ("Linen cushion", 22, 29, 264)]
revenue = sum(n * p for _, n, p, _ in sales)
app("shop-morning", "Shop this morning", PINK, [
    screen("today", "Today",
        hero("cover", "Good morning. The lamp is almost gone.", "Orders, stock and questions from yesterday, ready before you open."),
        columns("numbers", metric("orders", "Orders yesterday", ("day", "yesterday"), {"value": "orders", "delta": "change"}, good="up"), metric("revenue", "Revenue", ("day", "yesterday"), {"value": "revenue"}, unit="€"), metric("returns", "Returns", ("day", "yesterday"), {"value": "returns", "delta": "returns_change"}, good="down")),
        cards("attention", "Needs you", "attention", title="what", subtitle="why", text="next", status="status", state="state"),
        chart("week", "Orders in the last seven days", "bar", "week", "day", [("orders", "Orders")])),
    screen("stock", "Stock", head("stock-head", "What sells and what is left"), table("products", "Products yesterday", "products", ("name", "Product"), ("sold", "Sold", "number"), ("price", "Price in €", "number"), ("stock", "In stock", "number"), ("days", "Days left", "number")), note("stock-note", "How the crew counts", "Days left is the stock divided by what sold yesterday, rounded down.")),
    screen("questions", "Questions", head("questions-head", "Answers ready to send"), table("answers", "Customer questions", "questions", ("customer", "Customer"), ("question", "Question"), ("answer", "Prepared answer"), ("state", "State")), note("sample", "Good to know", SAMPLE + " An agent writes the answers, a person sends them.")),
], {
    "day": {"yesterday": {"orders": 62, "change": 10, "revenue": revenue, "returns": 3, "returns_change": -2}},
    "attention": [{"what": "Desk lamp ends in five days", "why": "6 sold yesterday, 34 left in stock", "next": "An order for 120 more pieces is prepared.", "status": "Approve", "state": "critical"}, {"what": "Oak shelf has a wrong price", "why": "€ 64 in the shop, € 69 in the price list", "next": "Say which one is right and the crew fixes the other.", "status": "Decide", "state": "warning"}, {"what": "Two reviews mention the packaging", "why": "Linen cushion", "next": "The summary is ready for your supplier.", "status": "Take a look", "state": "warning"}],
    "week": [{"day": d, "orders": n} for d, n in (("Wed", 48), ("Thu", 45), ("Fri", 59), ("Sat", 71), ("Sun", 66), ("Mon", 52), ("Tue", 62))],
    "products": [{"name": n, "sold": s, "price": p, "stock": q, "days": q // s} for n, s, p, q in sales],
    "questions": [{"customer": c, "question": q, "answer": a, "state": s} for c, q, a, s in (("Anna", "Does the lamp work with a smart bulb?", "Yes, any bulb with an E27 socket up to 9 W.", "Ready"), ("Petr", "How long can I return a shelf?", "30 days, if it is unused.", "Ready"), ("Lucie", "Is the cushion washable?", "The cover is, at 30 degrees.", "Sent"))],
})

app("product-lamp", "Desk lamp", ORANGE, [
    screen("lamp", "The lamp",
        head("head", "A lamp that stays where you put it."), say("text", "Two steel joints, a heavy base and a shade you turn with one finger. Look at it from every side."),
        model("model", "Desk lamp", "lamp", "Turn it, zoom in, open it over the whole screen."),
        columns("numbers", metric("price", "Price", ("lamp", "blue"), {"value": "price"}, unit="€"), metric("height", "Height", ("lamp", "blue"), {"value": "height"}, unit="cm"), metric("warranty", "Warranty", ("lamp", "blue"), {"value": "years"}, unit="years"))),
    screen("details", "Details", head("details-head", "Details"), table("data", "Data", "data", ("what", "What"), ("value", "Value")), {"id": "sheet", "type": "file", "title": "Data sheet", "file": "docs/data-sheet.pdf", "description": "One page to print"}),
    screen("ask", "Ask us", form("question", "Ask about the lamp", "Send question", field("question", "Your question", "long_text", required=True), field("colour", "Which colour would you like?", "choice", options=["Blue", "Black", "White"]), answers=True), note("sample", "Good to know", "The lamp and its price are made up. The page shows what an online shop can send to a customer or a reseller.")),
], {"lamp": {"blue": {"price": 89, "height": 58, "years": 5}}, "data": [{"what": w, "value": v} for w, v in (("Material", "Steel, painted"), ("Size", "Height 58 cm, base 21 cm"), ("Weight", "2.4 kg"), ("Bulb", "E27, up to 9 W, not included"), ("Cable", "2 m, textile"))]})
