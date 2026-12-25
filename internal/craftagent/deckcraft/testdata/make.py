"""The .pptx files the DeckCraft checks and the live trial open: python3 make.py [output folder]
A large one, too large to keep here, is made where it is needed: python3 make.py --large output.pptx

Everything in them is written here; no file of anybody else is used. The master and the layouts are those of
the blank presentation. The bytes are the same on every run.
"""
import importlib.util
import io
import struct
import sys
import zipfile
import zlib
from pathlib import Path

HERE = Path(__file__).resolve().parent
spec = importlib.util.spec_from_file_location("blank", HERE.parents[3] / "scripts/make-blank-presentation.py")
blank = importlib.util.module_from_spec(spec)
spec.loader.exec_module(blank)

P14 = "http://schemas.microsoft.com/office/powerpoint/2010/main"
MC = "http://schemas.openxmlformats.org/markup-compatibility/2006"
A14 = "http://schemas.microsoft.com/office/drawing/2010/main"
C = "http://schemas.openxmlformats.org/drawingml/2006/chart"
S = "http://schemas.openxmlformats.org/spreadsheetml/2006/main"
DGM = "http://schemas.openxmlformats.org/drawingml/2006/diagram"
MEDIA = {".xlsx": blank.OFFICE + "spreadsheetml.sheet", ".png": "image/png", ".mp4": "video/mp4"}
TITLE = (838200, 365125, 10515600, 1000000)


def pack(files):
    out = io.BytesIO()
    with zipfile.ZipFile(out, "w", zipfile.ZIP_STORED) as z:
        for name, content in files.items():
            info = zipfile.ZipInfo(name, (1980, 1, 1, 0, 0, 0))
            info.create_system, info.external_attr = 3, 0o644 << 16
            z.writestr(info, content if isinstance(content, bytes) else content.encode())
    return out.getvalue()


def text(number, name, box, lines, size=20, font=None, ph=None, link=None):
    x, y, w, h = box
    face = f'<a:latin typeface="{font}"/>' if font else ""
    click = f'<a:hlinkClick r:id="{link}"/>' if link else ""
    body = "".join(f'<a:p><a:r><a:rPr lang="cs-CZ" sz="{size * 100}">{face}{click}</a:rPr><a:t>{line}</a:t></a:r></a:p>' for line in lines)
    place = f'<p:ph type="{ph}"/>' if ph else ""
    return (f'<p:sp><p:nvSpPr><p:cNvPr id="{number}" name="{name}"/><p:cNvSpPr/><p:nvPr>{place}</p:nvPr></p:nvSpPr><p:spPr><a:xfrm><a:off x="{x}" y="{y}"/>'
            f'<a:ext cx="{w}" cy="{h}"/></a:xfrm><a:prstGeom prst="rect"><a:avLst/></a:prstGeom></p:spPr>'
            f'<p:txBody><a:bodyPr wrap="square"/><a:lstStyle/>{body}</p:txBody></p:sp>')


def frame(number, name, box, uri, content):
    x, y, w, h = box
    return (f'<p:graphicFrame><p:nvGraphicFramePr><p:cNvPr id="{number}" name="{name}"/><p:cNvGraphicFramePr/><p:nvPr/></p:nvGraphicFramePr>'
            f'<p:xfrm><a:off x="{x}" y="{y}"/><a:ext cx="{w}" cy="{h}"/></p:xfrm><a:graphic><a:graphicData uri="{uri}">{content}</a:graphicData></a:graphic></p:graphicFrame>')


def table(number, name, box, rows):
    wide = box[2] // len(rows[0])
    cell = lambda t, more="": f'<a:tc{more}><a:txBody><a:bodyPr/><a:lstStyle/><a:p>' + (f'<a:r><a:rPr lang="cs-CZ"/><a:t>{t}</a:t></a:r>' if t else "") + "</a:p></a:txBody><a:tcPr/></a:tc>"
    body = ""
    for row in rows:
        cells = "".join(cell(t[1:], f' gridSpan="{len(row)}"') if t.startswith("*") else cell("", ' hMerge="1"') if t == "<" else cell(t) for t in row)
        body += f'<a:tr h="{box[3] // len(rows)}">{cells}</a:tr>'
    return frame(number, name, box, "http://schemas.openxmlformats.org/drawingml/2006/table",
                 '<a:tbl><a:tblPr firstRow="1" bandRow="1"/><a:tblGrid>' + f'<a:gridCol w="{wide}"/>' * len(rows[0]) + f"</a:tblGrid>{body}</a:tbl>")


def workbook(rows):
    office = blank.OFFICE + "spreadsheetml."
    cells = "".join("<row>" + "".join(f"<c><v>{v}</v></c>" if isinstance(v, int) else f'<c t="inlineStr"><is><t>{v}</t></is></c>' for v in row) + "</row>" for row in rows)
    return pack({
        "[Content_Types].xml": blank.HEAD + f'<Types xmlns="{blank.PKG}/content-types"><Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/>'
                               f'<Override PartName="/xl/workbook.xml" ContentType="{office}sheet.main+xml"/><Override PartName="/xl/worksheets/sheet1.xml" ContentType="{office}worksheet+xml"/></Types>',
        "_rels/.rels": blank.rels(("officeDocument", "xl/workbook.xml")),
        "xl/workbook.xml": blank.HEAD + f'<workbook xmlns="{S}" xmlns:r="{blank.R}"><sheets><sheet name="Sheet1" sheetId="1" r:id="rId1"/></sheets></workbook>',
        "xl/_rels/workbook.xml.rels": blank.rels(("worksheet", "worksheets/sheet1.xml")),
        "xl/worksheets/sheet1.xml": blank.HEAD + f'<worksheet xmlns="{S}"><sheetData>{cells}</sheetData></worksheet>',
    })


def chart(names, values, title):
    points = lambda kind, items: f'<c:ptCount val="{len(items)}"/>' + "".join(f'<c:pt idx="{i}"><c:v>{v}</c:v></c:pt>' for i, v in enumerate(items))
    n = len(names) + 1
    return (blank.HEAD + f'<c:chartSpace xmlns:c="{C}" xmlns:a="{blank.A}" xmlns:r="{blank.R}"><c:chart><c:autoTitleDeleted val="1"/><c:plotArea><c:layout/><c:barChart><c:barDir val="col"/>'
            f'<c:grouping val="clustered"/><c:ser><c:idx val="0"/><c:order val="0"/><c:tx><c:strRef><c:f>Sheet1!$B$1</c:f><c:strCache>{points("s", [title])}</c:strCache></c:strRef></c:tx>'
            f'<c:cat><c:strRef><c:f>Sheet1!$A$2:$A${n}</c:f><c:strCache>{points("s", names)}</c:strCache></c:strRef></c:cat>'
            f'<c:val><c:numRef><c:f>Sheet1!$B$2:$B${n}</c:f><c:numCache><c:formatCode>General</c:formatCode>{points("n", values)}</c:numCache></c:numRef></c:val></c:ser>'
            '<c:axId val="1"/><c:axId val="2"/></c:barChart><c:catAx><c:axId val="1"/><c:scaling><c:orientation val="minMax"/></c:scaling><c:delete val="0"/><c:axPos val="b"/><c:crossAx val="2"/></c:catAx>'
            '<c:valAx><c:axId val="2"/><c:scaling><c:orientation val="minMax"/></c:scaling><c:delete val="0"/><c:axPos val="l"/><c:crossAx val="1"/></c:valAx></c:plotArea></c:chart>'
            '<c:externalData r:id="rId1"><c:autoUpdate val="0"/></c:externalData></c:chartSpace>')


def deck(slides, extra=None, presentation="", main=()):
    """slides: dicts with shapes and optionally notes, rels (type, target[, external]), attrs, tail"""
    files, noted = dict(blank.parts()), any("notes" in s for s in slides)
    kinds, defaults = [], ""
    for name, (content, kind) in (extra or {}).items():
        files[name] = content
        if not kind:
            continue
        if kind.startswith("."):
            defaults += f'<Default Extension="{kind[1:]}" ContentType="{MEDIA[kind]}"/>'
        else:
            kinds.append((name, kind))
    ids, links = "", [("slideMaster", "slideMasters/slideMaster1.xml"), ("theme", "theme/theme1.xml")]
    if noted:
        links.append(("notesMaster", "notesMasters/notesMaster1.xml"))
        files["ppt/theme/theme2.xml"] = blank.theme()
        files["ppt/notesMasters/notesMaster1.xml"] = (blank.HEAD + f'<p:notesMaster {blank.NS}><p:cSld><p:spTree>{blank.TREE}'
                                                      + text(2, "Notes", (685800, 4400550, 5486400, 3600450), ["Notes"], ph="body")
                                                      + '</p:spTree></p:cSld><p:clrMap bg1="lt1" tx1="dk1" bg2="lt2" tx2="dk2" accent1="accent1" accent2="accent2" accent3="accent3" accent4="accent4" '
                                                      'accent5="accent5" accent6="accent6" hlink="hlink" folHlink="folHlink"/></p:notesMaster>')
        files["ppt/notesMasters/_rels/notesMaster1.xml.rels"] = blank.rels(("theme", "../theme/theme2.xml"))
        kinds += [("ppt/theme/theme2.xml", "theme"), ("ppt/notesMasters/notesMaster1.xml", "presentationml.notesMaster")]
    links += main
    first = len(links)
    for i, s in enumerate(slides, 1):
        links.append(("slide", f"slides/slide{i}.xml"))
        ids += f'<p:sldId id="{255 + i}" r:id="rId{first + i}"/>'
        own = [("slideLayout", "../slideLayouts/slideLayout5.xml"), *s.get("rels", [])]
        if i > 1:
            kinds.append((f"ppt/slides/slide{i}.xml", "presentationml.slide"))
        if "notes" in s:
            own.append(("notesSlide", f"../notesSlides/notesSlide{i}.xml"))
            kinds.append((f"ppt/notesSlides/notesSlide{i}.xml", "presentationml.notesSlide"))
            files[f"ppt/notesSlides/notesSlide{i}.xml"] = (blank.HEAD + f'<p:notes {blank.NS}><p:cSld><p:spTree>{blank.TREE}'
                                                           + text(2, "Notes", (685800, 4400550, 5486400, 3600450), s["notes"], size=12, ph="body")
                                                           + '</p:spTree></p:cSld><p:clrMapOvr><a:masterClrMapping/></p:clrMapOvr></p:notes>')
            files[f"ppt/notesSlides/_rels/notesSlide{i}.xml.rels"] = blank.rels(("notesMaster", "../notesMasters/notesMaster1.xml"), ("slide", f"../slides/slide{i}.xml"))
            if "notes_link" in s:
                files[f"ppt/notesSlides/notesSlide{i}.xml"] = files[f"ppt/notesSlides/notesSlide{i}.xml"].replace('sz="1200"></a:rPr>', 'sz="1200"><a:hlinkClick r:id="rId3"/></a:rPr>', 1)
                files[f"ppt/notesSlides/_rels/notesSlide{i}.xml.rels"] = files[f"ppt/notesSlides/_rels/notesSlide{i}.xml.rels"].replace(
                    "</Relationships>", f'<Relationship Id="rId3" Type="{blank.R}/hyperlink" Target="{s["notes_link"]}" TargetMode="External"/></Relationships>')
        files[f"ppt/slides/slide{i}.xml"] = (blank.HEAD + f'<p:sld {blank.NS} xmlns:mc="{MC}" xmlns:p14="{P14}" xmlns:a14="{A14}"{s.get("attrs", "")}><p:cSld><p:spTree>{blank.TREE}{s["shapes"]}</p:spTree></p:cSld>'
                                             f'<p:clrMapOvr><a:masterClrMapping/></p:clrMapOvr>{s.get("tail", "")}</p:sld>')
        rels = blank.rels(*[r[:2] for r in own])
        for r in own:
            if len(r) == 3:
                rels = rels.replace(f'Target="{r[1]}"', f'Target="{r[1]}" TargetMode="External"')
        files[f"ppt/slides/_rels/slide{i}.xml.rels"] = rels
    notes = f'<p:notesMasterIdLst><p:notesMasterId r:id="rId3"/></p:notesMasterIdLst>' if noted else ""
    content = files["ppt/presentation.xml"]
    old = '<p:sldIdLst><p:sldId id="256" r:id="rId2"/></p:sldIdLst>'
    assert old in content
    files["ppt/presentation.xml"] = content.replace(old, f"{notes}<p:sldIdLst>{ids}</p:sldIdLst>").replace("</p:presentation>", presentation + "</p:presentation>")
    files["ppt/_rels/presentation.xml.rels"] = blank.rels(*links)
    types = files["[Content_Types].xml"]
    files["[Content_Types].xml"] = types.replace("</Types>", "".join(f'<Override PartName="/{n}" ContentType="{blank.OFFICE}{k}+xml"/>' for n, k in kinds) + "</Types>").replace(
        '<Default Extension="xml"', defaults + '<Default Extension="xml"')
    files["docProps/app.xml"] = files["docProps/app.xml"].replace("<Slides>1<", f"<Slides>{len(slides)}<")
    return pack(files)


def numbers():
    names, values = ["Leden", "Únor", "Březen", "Duben"], [12, 18, 9, 24]
    return deck([
        {"shapes": text(2, "Title", TITLE, ["Kolik zakázek přibylo"], 36, ph="title")
                   + table(3, "Orders", (838200, 1700000, 6000000, 2500000), [["*Zakázky v prvním čtvrtletí", "<", "<"], ["Měsíc", "Nové", "Hotové"], ["Leden", "12", "10"], ["Únor", "18", "15"], ["Březen", "9", "14"]])},
        {"shapes": text(2, "Title", TITLE, ["Zakázky po měsících"], 36, ph="title")
                   + frame(3, "Chart", (838200, 1700000, 8000000, 4300000), C, f'<c:chart xmlns:c="{C}" r:id="rId2"/>'),
         "rels": [("chart", "../charts/chart1.xml")]},
    ], {
        "ppt/charts/chart1.xml": (chart(names, values, "Zakázky"), "drawingml.chart"),
        "ppt/charts/_rels/chart1.xml.rels": (blank.rels(("package", "../embeddings/book1.xlsx")), ""),
        "ppt/embeddings/book1.xlsx": (workbook([["Měsíc", "Zakázky"], *map(list, zip(names, values))]), ".xlsx"),
    })


def notes():
    fade = '<p:transition spd="med"><p:fade/></p:transition>'
    build = ('<p:timing><p:tnLst><p:par><p:cTn id="1" dur="indefinite" restart="never" nodeType="tmRoot"><p:childTnLst><p:seq concurrent="1" nextAc="seek"><p:cTn id="2" dur="indefinite" nodeType="mainSeq"><p:childTnLst>'
             '<p:par><p:cTn id="3" fill="hold"><p:stCondLst><p:cond delay="indefinite"/></p:stCondLst><p:childTnLst><p:par><p:cTn id="4" fill="hold"><p:stCondLst><p:cond delay="0"/></p:stCondLst><p:childTnLst>'
             '<p:par><p:cTn id="5" presetID="1" presetClass="entr" presetSubtype="0" fill="hold" nodeType="clickEffect"><p:stCondLst><p:cond delay="0"/></p:stCondLst><p:childTnLst><p:set><p:cBhvr><p:cTn id="6" dur="1" fill="hold">'
             '<p:stCondLst><p:cond delay="0"/></p:stCondLst></p:cTn><p:tgtEl><p:spTgt spid="3"/></p:tgtEl><p:attrNameLst><p:attrName>style.visibility</p:attrName></p:attrNameLst></p:cBhvr><p:to><p:strVal val="visible"/></p:to></p:set>'
             '</p:childTnLst></p:cTn></p:par></p:childTnLst></p:cTn></p:par></p:childTnLst></p:cTn></p:par></p:childTnLst></p:cTn><p:prevCondLst><p:cond evt="onPrev" delay="0"><p:tgtEl><p:sldTgt/></p:tgtEl></p:cond></p:prevCondLst>'
             '<p:nextCondLst><p:cond evt="onNext" delay="0"><p:tgtEl><p:sldTgt/></p:tgtEl></p:cond></p:nextCondLst></p:seq></p:childTnLst></p:cTn></p:par></p:tnLst></p:timing>')
    sections = (f'<p:extLst><p:ext uri="{{521415D9-36F7-43E2-AB2F-B90AF26B5E84}}"><p14:sectionLst xmlns:p14="{P14}"><p14:section name="Úvod" id="{{11111111-1111-4111-8111-111111111111}}"><p14:sldIdLst><p14:sldId id="256"/></p14:sldIdLst></p14:section>'
                '<p14:section name="Zbytek" id="{22222222-2222-4222-8222-222222222222}"><p14:sldIdLst><p14:sldId id="257"/><p14:sldId id="258"/></p14:sldIdLst></p14:section></p14:sectionLst></p:ext></p:extLst>')
    return deck([
        {"shapes": text(2, "Title", TITLE, ["Co říct na začátku"], 36, ph="title"), "notes": ["Přivítat všechny.", "Připomenout, že porada končí v 10:30."], "tail": fade},
        {"shapes": text(2, "Title", TITLE, ["Tenhle snímek je skrytý"], 36, ph="title") + text(3, "Text", (838200, 1700000, 9000000, 1500000), ["Při promítání se přeskočí."]),
         "notes": ["Ukázat jen na dotaz."], "attrs": ' show="0"'},
        {"shapes": text(2, "Title", TITLE, ["Objeví se po kliknutí"], 36, ph="title") + text(3, "Text", (838200, 1700000, 9000000, 1500000), ["Text s animací"]), "tail": build},
    ], presentation=sections)


def czech():
    return deck([
        {"shapes": text(2, "Title", TITLE, ["Příliš žluťoučký kůň úpěl ďábelské ódy"], 36, "Calibri", "title")
                   + text(3, "Text", (838200, 1700000, 5000000, 1900000), ["Tenhle odstavec v písmu Calibri se do rámečku vejde na šest řádků. Když ho náhradní písmo vykreslí širší, přeteče dolů přes čáru pod ním a je to vidět na první pohled."], 20, "Calibri")
                   + text(4, "Line", (838200, 3700000, 5000000, 400000), ["Tady rámeček končí."], 14, "Cambria")},
        {"shapes": text(2, "Title", TITLE, ["Znaky a odkaz"], 36, "Calibri", "title")
                   + text(3, "Text", (838200, 1700000, 9000000, 2500000), ["ěščřžýáíéúůďťňó ĚŠČŘŽÝÁÍÉÚŮĎŤŇÓ", "„uvozovky“ – pomlčka … 1 250 Kč, 25 °C, m²"], 24, "Calibri")
                   + text(4, "Link", (838200, 4400000, 9000000, 500000), ["example.com"], 20, "Calibri", link="rId2"),
         "rels": [("hyperlink", "https://example.com/", True)]},
    ])


def equation():
    math = "http://schemas.openxmlformats.org/officeDocument/2006/math"
    inside = (f'<p:sp><p:nvSpPr><p:cNvPr id="3" name="Equation"/><p:cNvSpPr txBox="1"/><p:nvPr/></p:nvSpPr><p:spPr><a:xfrm><a:off x="838200" y="1700000"/><a:ext cx="4000000" cy="700000"/></a:xfrm><a:prstGeom prst="rect"><a:avLst/></a:prstGeom></p:spPr>'
              f'<p:txBody><a:bodyPr/><a:lstStyle/><a:p><a14:m><m:oMathPara xmlns:m="{math}"><m:oMath><m:r><m:t>a+b=c</m:t></m:r></m:oMath></m:oMathPara></a14:m></a:p></p:txBody></p:sp>')
    return deck([{"shapes": text(2, "Title", TITLE, ["Rovnice, kterou DeckCraft neumí"], 36, ph="title")
                            + f'<mc:AlternateContent><mc:Choice Requires="a14">{inside}</mc:Choice><mc:Fallback>' + text(3, "Equation", (838200, 1700000, 4000000, 700000), ["a+b=c"]) + "</mc:Fallback></mc:AlternateContent>"}])


def png(width, height, rgb):
    piece = lambda kind, data: struct.pack(">I", len(data)) + kind + data + struct.pack(">I", zlib.crc32(kind + data))
    rows = (b"\0" + bytes(rgb) * width) * height
    # Stored, so the bytes don't depend on the zlib of the machine.
    stored = b"\x78\x01\x01" + struct.pack("<HH", len(rows), len(rows) ^ 0xFFFF) + rows + struct.pack(">I", zlib.adler32(rows))
    return b"\x89PNG\r\n\x1a\n" + piece(b"IHDR", struct.pack(">IIBBBBB", width, height, 8, 2, 0, 0, 0)) + piece(b"IDAT", stored) + piece(b"IEND", b"")


def picture(number, name, box, image, more="", click=""):
    x, y, w, h = box
    return (f'<p:pic><p:nvPicPr><p:cNvPr id="{number}" name="{name}">{click}</p:cNvPr><p:cNvPicPr/><p:nvPr>{more}</p:nvPr></p:nvPicPr><p:blipFill><a:blip r:embed="{image}"/><a:stretch><a:fillRect/></a:stretch></p:blipFill>'
            f'<p:spPr><a:xfrm><a:off x="{x}" y="{y}"/><a:ext cx="{w}" cy="{h}"/></a:xfrm><a:prstGeom prst="rect"><a:avLst/></a:prstGeom></p:spPr></p:pic>')


def extras():
    """A comment, SmartArt, a video and an embedded workbook. The video is a file header only and does not play."""
    box = (838200, 1700000, 6000000, 3400000)
    point = lambda i, t, kind="": f'<dgm:pt modelId="{i}"{kind}><dgm:prSet/><dgm:spPr/><dgm:t><a:bodyPr/><a:lstStyle/><a:p>' + (f'<a:r><a:rPr lang="cs-CZ"/><a:t>{t}</a:t></a:r>' if t else "") + "</a:p></dgm:t></dgm:pt>"
    data = (blank.HEAD + f'<dgm:dataModel xmlns:dgm="{DGM}" xmlns:a="{blank.A}"><dgm:ptLst>{point(1, "", chr(32) + "type=" + chr(34) + "doc" + chr(34))}{point(2, "Zadat")}{point(3, "Zkontrolovat")}</dgm:ptLst>'
            '<dgm:cxnLst><dgm:cxn modelId="4" srcId="1" destId="2" srcOrd="0" destOrd="0"/><dgm:cxn modelId="5" srcId="1" destId="3" srcOrd="1" destOrd="0"/></dgm:cxnLst><dgm:bg/><dgm:whole/></dgm:dataModel>')
    layout = blank.HEAD + f'<dgm:layoutDef xmlns:dgm="{DGM}" uniqueId="urn:crewship:list"><dgm:title val=""/><dgm:desc val=""/><dgm:catLst/><dgm:layoutNode name="list"><dgm:alg type="lin"/></dgm:layoutNode></dgm:layoutDef>'
    style = blank.HEAD + f'<dgm:styleDef xmlns:dgm="{DGM}" uniqueId="urn:crewship:style"><dgm:title val=""/><dgm:desc val=""/><dgm:catLst/></dgm:styleDef>'
    colors = blank.HEAD + f'<dgm:colorsDef xmlns:dgm="{DGM}" uniqueId="urn:crewship:colors"><dgm:title val=""/><dgm:desc val=""/><dgm:catLst/></dgm:colorsDef>'
    film = f'<a:videoFile r:link="rId3"/><p:extLst><p:ext uri="{{DAA4B4D4-6D71-4841-9C94-3DE7FCFB9230}}"><p14:media r:embed="rId2"/></p:ext></p:extLst>'
    ole = f'<p:oleObj name="Worksheet" r:id="rId2" imgW="6000000" imgH="3400000" progId="Excel.Sheet.12"><p:embed/>{picture(4, "Preview", box, "rId3")}</p:oleObj>'
    title = lambda line: text(2, "Title", TITLE, [line], 36, ph="title")
    return deck([
        {"shapes": title("Snímek s komentářem"), "rels": [("comments", "../comments/comment1.xml")]},
        {"shapes": title("SmartArt") + frame(3, "Diagram", box, DGM, f'<dgm:relIds xmlns:dgm="{DGM}" r:dm="rId2" r:lo="rId3" r:qs="rId4" r:cs="rId5"/>'),
         "rels": [("diagramData", "../diagrams/data1.xml"), ("diagramLayout", "../diagrams/layout1.xml"), ("diagramQuickStyle", "../diagrams/quickStyle1.xml"), ("diagramColors", "../diagrams/colors1.xml")]},
        {"shapes": title("Video") + picture(3, "Film", box, "rId4", film, '<a:hlinkClick r:id="" action="ppaction://media"/>'),
         "rels": [("http://schemas.microsoft.com/office/2007/relationships/media", "../media/film1.mp4"), ("video", "../media/film1.mp4"), ("image", "../media/film1.png")]},
        {"shapes": title("Vložený sešit") + frame(3, "Workbook", box, "http://schemas.openxmlformats.org/presentationml/2006/ole", ole),
         "rels": [("package", "../embeddings/book1.xlsx"), ("image", "../media/sheet1.png")]},
    ], {
        "ppt/commentAuthors.xml": (blank.HEAD + f'<p:cmAuthorLst {blank.NS}><p:cmAuthor id="0" name="Jana Ukázková" initials="JU" lastIdx="1" clrIdx="0"/></p:cmAuthorLst>', "presentationml.commentAuthors"),
        "ppt/comments/comment1.xml": (blank.HEAD + f'<p:cmLst {blank.NS}><p:cm authorId="0" dt="2026-12-23T09:00:00.000" idx="1"><p:pos x="10" y="10"/><p:text>Doplnit čísla za prosinec.</p:text></p:cm></p:cmLst>', "presentationml.comments"),
        "ppt/diagrams/data1.xml": (data, "drawingml.diagramData"), "ppt/diagrams/layout1.xml": (layout, "drawingml.diagramLayout"),
        "ppt/diagrams/quickStyle1.xml": (style, "drawingml.diagramStyle"), "ppt/diagrams/colors1.xml": (colors, "drawingml.diagramColors"),
        "ppt/media/film1.mp4": (b"\0\0\0\x18ftypmp42\0\0\0\0mp42isom", ".mp4"), "ppt/media/film1.png": (png(160, 90, (38, 70, 83)), ".png"), "ppt/media/sheet1.png": (png(160, 90, (233, 196, 106)), ""),
        "ppt/embeddings/book1.xlsx": (workbook([["Položka", "Kusů"], ["Šroub", 40]]), ".xlsx"),
    }, main=[("commentAuthors", "commentAuthors.xml")])


def appear(*targets):
    """Each target, an object's number and optionally one of its paragraphs from 0, appears on its own click."""
    clicks, number, still = "", 3, '<p:stCondLst><p:cond delay="0"/></p:stCondLst>'
    for spid, *paragraph in targets:
        part = f'<p:txEl><p:pRg st="{paragraph[0]}" end="{paragraph[0]}"/></p:txEl>' if paragraph else ""
        clicks += (f'<p:par><p:cTn id="{number}" fill="hold"><p:stCondLst><p:cond delay="indefinite"/></p:stCondLst><p:childTnLst><p:par><p:cTn id="{number + 1}" fill="hold">{still}<p:childTnLst>'
                   f'<p:par><p:cTn id="{number + 2}" presetID="1" presetClass="entr" presetSubtype="0" fill="hold" grpId="0" nodeType="clickEffect">{still}<p:childTnLst><p:set><p:cBhvr><p:cTn id="{number + 3}" dur="1" fill="hold">{still}</p:cTn>'
                   f'<p:tgtEl><p:spTgt spid="{spid}">{part}</p:spTgt></p:tgtEl><p:attrNameLst><p:attrName>style.visibility</p:attrName></p:attrNameLst></p:cBhvr><p:to><p:strVal val="visible"/></p:to></p:set>'
                   '</p:childTnLst></p:cTn></p:par></p:childTnLst></p:cTn></p:par></p:childTnLst></p:cTn></p:par>')
        number += 4
    builds = "".join(f'<p:bldP spid="{n}" grpId="0"{" build=" + chr(34) + "p" + chr(34) if points else ""}/>' for n, points in dict((t[0], len(t) > 1) for t in targets).items())
    turn = lambda name, event: f'<p:{name}><p:cond evt="{event}" delay="0"><p:tgtEl><p:sldTgt/></p:tgtEl></p:cond></p:{name}>'
    return ('<p:timing><p:tnLst><p:par><p:cTn id="1" dur="indefinite" restart="never" nodeType="tmRoot"><p:childTnLst><p:seq concurrent="1" nextAc="seek"><p:cTn id="2" dur="indefinite" nodeType="mainSeq">'
            f'<p:childTnLst>{clicks}</p:childTnLst></p:cTn>{turn("prevCondLst", "onPrev")}{turn("nextCondLst", "onNext")}</p:seq></p:childTnLst></p:cTn></p:par></p:tnLst><p:bldLst>{builds}</p:bldLst></p:timing>')


def animated():
    """Points that appear one by one beside another animated object, and speaker notes with a link."""
    return deck([
        {"shapes": text(2, "Title", TITLE, ["Čtyři kroky"], 36, ph="title") + text(3, "Points", (838200, 1700000, 6000000, 2500000), ["První krok", "Druhý krok", "Třetí krok", "Čtvrtý krok"])
                   + text(4, "Aside", (7200000, 1700000, 4000000, 900000), ["Nakonec shrnutí"]),
         "tail": appear((3, 0), (3, 1), (3, 2), (3, 3), (4,))},
        {"shapes": text(2, "Title", TITLE, ["Zdroje"], 36, ph="title"), "notes": ["Podrobnosti jsou na webu.", "Ukázat jen na dotaz."], "notes_link": "https://example.com/zdroje"},
    ])


def large(slides=140):
    """An ordinary large company presentation: two pictures a slide, charts with their workbooks, tables, points
    that appear one by one and long speaker notes."""
    made, extra = [], {}
    say = "Tady je potřeba vysvětlit, proč se čísla proti minulému období změnila, co z toho plyne pro další práci a kdo to má na starosti."
    for i in range(1, slides + 1):
        rels = [("image", f"../media/photo{i}a.png"), ("image", f"../media/photo{i}b.png")]
        for k, side in enumerate("ab"):
            extra[f"ppt/media/photo{i}{side}.png"] = (png(160, 120, (i, 90 + 60 * k, 255 - i)), ".png" if len(extra) == 0 else "")
        shapes = (text(2, "Title", TITLE, [f"Oddělení {i}: výsledky a plán"], 32, ph="title") + text(3, "Points", (838200, 1500000, 5200000, 1600000), [f"Bod {n} oddělení {i}" for n in range(1, 6)], 16)
                  + picture(4, "Photo A", (838200, 4600000, 2400000, 1800000), "rId2") + picture(5, "Photo B", (3400000, 4600000, 2400000, 1800000), "rId3"))
        s = {"notes": [f"{n}. {say}" for n in range(1, 26)]}
        if i % 5 == 0:
            names, values = [f"Týden {n}" for n in range(1, 53)], [(i * n) % 97 for n in range(1, 53)]
            rels.append(("chart", f"../charts/chart{i}.xml"))
            shapes += frame(6, "Chart", (6300000, 1500000, 5200000, 4900000), C, f'<c:chart xmlns:c="{C}" r:id="rId4"/>')
            extra[f"ppt/charts/chart{i}.xml"] = (chart(names, values, f"Oddělení {i}"), "drawingml.chart")
            extra[f"ppt/charts/_rels/chart{i}.xml.rels"] = (blank.rels(("package", f"../embeddings/book{i}.xlsx")), "")
            extra[f"ppt/embeddings/book{i}.xlsx"] = (workbook([["Týden", "Kusů"], *map(list, zip(names, values))]), ".xlsx" if i == 5 else "")
        elif i % 5 == 1:
            shapes += table(6, "Table", (6300000, 1500000, 5200000, 4900000), [["Položka", "Plán", "Skutečnost", "Rozdíl"]] + [[f"Položka {n}", str(10 * n), str(9 * n), str(-n)] for n in range(1, 13)])
        elif i % 5 == 2:
            s["tail"] = appear(*[(3, n) for n in range(5)])
        made.append({"shapes": shapes, "rels": rels, **s})
    return deck(made, extra)


if __name__ == "__main__":
    if sys.argv[1:2] == ["--large"]:
        Path(sys.argv[2]).write_bytes(large())
        raise SystemExit(0)
    out = Path(sys.argv[1]) if len(sys.argv) > 1 else HERE
    for name, make in {"numbers": numbers, "notes": notes, "czech": czech, "equation": equation, "extras": extras, "animated": animated}.items():
        (out / f"{name}.pptx").write_bytes(make())
