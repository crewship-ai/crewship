"""Meet Crewship as a presentation: python3 deck.py <showcase dir> [output.pptx]

Text and pictures are those of the App Meet Crewship (apps.py, hero.py, scenes.html). The master and the
layouts are the ones of the blank presentation, so nothing here comes from another project. Arial is only
named, not embedded.
"""
import importlib.util
import sys
import zipfile
from pathlib import Path

from look import LOGO, LOGO_RATIO

showcase = Path(sys.argv[1]).resolve()
root = showcase.parents[3]
spec = importlib.util.spec_from_file_location("blank", root / "scripts/make-blank-presentation.py")
blank = importlib.util.module_from_spec(spec)
spec.loader.exec_module(blank)
PICTURES = showcase / "app/meet-crewship/pictures"
W, H = blank.WIDTH, blank.HEIGHT

STEPS = [
    ("ask", "Ask", "Write to your agent in chat and give it the file. It works in its crew's Linux workspace with your files and tools.",
     "A chat: Draft the Friday report from these numbers. Casey answers that the draft is ready."),
    ("remember", "Remember", "With memory on, the agent keeps your format and decisions as plain text on your server.",
     "A memory file with four notes on how to write the Friday report"),
    ("repeat", "Repeat", "Make it a routine. It starts every Friday at 3 PM and leaves a record of each run.",
     "A week with the Friday report planned for Friday"),
    ("own", "Own", "The report becomes an issue with a person and an agent on it, so nobody asks whose job it is.",
     "An issue owned by Eva, with the agent Casey doing the work"),
    ("check", "Check", "The routine stops and waits. The report goes out only after a manager or admin approves it.",
     "A request to approve the Friday report, with the buttons Approve and Reject"),
    ("share", "Share", "Save the finished work in Artifacts, next to your Apps, documents, sheets and drawings.",
     "The Artifacts library with an App, a sheet, a document and a PDF"),
]


def solid(color):
    return f'<a:solidFill><a:{"schemeClr" if color[0].islower() else "srgbClr"} val="{color}"/></a:solidFill>'


def text(number, name, box, paragraphs, anchor="t", ph=None):
    """paragraphs: (text, size in points, color, bold)"""
    x, y, w, h = box
    place = f"<p:ph type=\"{ph}\"/>" if ph else ""
    body = "".join(
        f'<a:p><a:pPr marL="0" indent="0" algn="l"><a:lnSpc><a:spcPct val="100000"/></a:lnSpc><a:spcBef><a:spcPts val="{0 if i == 0 else 600}"/></a:spcBef><a:buNone/></a:pPr>'
        f'<a:r><a:rPr lang="en-US" sz="{size * 100}" b="{int(bold)}">{solid(color)}</a:rPr><a:t>{t}</a:t></a:r></a:p>'
        for i, (t, size, color, bold) in enumerate(paragraphs))
    return (f'<p:sp><p:nvSpPr><p:cNvPr id="{number}" name="{name}"/><p:cNvSpPr{"" if ph else " txBox=" + chr(34) + "1" + chr(34)}/><p:nvPr>{place}</p:nvPr></p:nvSpPr>'
            f'<p:spPr><a:xfrm><a:off x="{x}" y="{y}"/><a:ext cx="{w}" cy="{h}"/></a:xfrm><a:prstGeom prst="rect"><a:avLst/></a:prstGeom></p:spPr>'
            f'<p:txBody><a:bodyPr wrap="square" lIns="0" tIns="0" rIns="0" bIns="0" anchor="{anchor}"><a:noAutofit/></a:bodyPr><a:lstStyle/>{body}</p:txBody></p:sp>')


def rect(number, name, box, color, round=0):
    x, y, w, h = box
    return (f'<p:sp><p:nvSpPr><p:cNvPr id="{number}" name="{name}"/><p:cNvSpPr/><p:nvPr/></p:nvSpPr><p:spPr><a:xfrm><a:off x="{x}" y="{y}"/><a:ext cx="{w}" cy="{h}"/></a:xfrm>'
            f'<a:prstGeom prst="{"roundRect" if round else "rect"}"><a:avLst>{f"""<a:gd name="adj" fmla="val {round}"/>""" if round else ""}</a:avLst></a:prstGeom>{solid(color)}<a:ln><a:noFill/></a:ln></p:spPr></p:sp>')


def picture(number, alt, box, link="rId2"):
    x, y, w, h = box
    return (f'<p:pic><p:nvPicPr><p:cNvPr id="{number}" name="Picture {number}" descr="{alt}"/><p:cNvPicPr><a:picLocks noChangeAspect="1"/></p:cNvPicPr><p:nvPr/></p:nvPicPr>'
            f'<p:blipFill><a:blip r:embed="{link}"/><a:stretch><a:fillRect/></a:stretch></p:blipFill>'
            f'<p:spPr><a:xfrm><a:off x="{x}" y="{y}"/><a:ext cx="{w}" cy="{h}"/></a:xfrm><a:prstGeom prst="rect"><a:avLst/></a:prstGeom></p:spPr></p:pic>')


def slides():
    left = 660400
    tall = W * 900 // 2060  # the whole picture, across the slide
    yield "ship", (picture(2, "A sailing ship heads for a green island with a lighthouse", (0, 0, W, tall))
                   + text(3, "Title", (left, tall + 270000, W - 2 * left, 600000), [("Build a team of AI agents. Keep what they learn.", 34, "0C0C0D", False)], ph="title")
                   + text(4, "Subtitle", (left, tall + 900000, W - 2 * left, 380000), [("People and agents work together in Crewship, on a server you run yourself.", 18, "59544F", False)]))
    yield None, (text(2, "Title", (left, 700000, W - 2 * left, 700000), [("How one Friday report becomes a routine", 34, "0C0C0D", False)], ph="title")
                 + text(3, "Text", (left, 1500000, 8800000, 800000), [("Somebody writes the same report every Friday. Follow it through Crewship, from the first question to a page the whole team can open.", 18, "59544F", False)])
                 + "".join(rect(10 + i * 3, f"Card {i + 1}", (left + (i % 3) * 3690000, 2750000 + (i // 3) * 1650000, 3490000, 1450000), "F3F2F1", 14000)
                           + text(11 + i * 3, f"Number {i + 1}", (left + (i % 3) * 3690000 + 230000, 2750000 + (i // 3) * 1650000, 600000, 1450000), [(str(i + 1), 34, "1B75FE", True)], "ctr")
                           + text(12 + i * 3, f"Step {i + 1}", (left + (i % 3) * 3690000 + 900000, 2750000 + (i // 3) * 1650000, 2450000, 1450000), [(s[1], 22, "0C0C0D", False)], "ctr")
                           for i, s in enumerate(STEPS)))
    for i, (name, title, body, alt) in enumerate(STEPS, 1):
        width = H  # the picture is 4:3, so it takes 3/4 of the slide's height
        height = width * 3 // 4
        yield name, (picture(2, alt, (W - width - left, (H - height) // 2, width, height))
                     + text(3, "Step", (left, 1050000, 3750000, 400000), [(f"Step {i} of {len(STEPS)}", 16, "1B75FE", True)])
                     + text(4, "Title", (left, 1500000, 3750000, 800000), [(title, 40, "0C0C0D", False)], ph="title")
                     + text(5, "Text", (left, 2450000, 3750000, 2900000), [(body, 20, "59544F", False)]))
    yield None, (text(2, "Title", (left, 700000, W - 2 * left, 700000), [("Good to know", 34, "0C0C0D", False)], ph="title")
                 + text(3, "Text", (left, 1750000, 9600000, 3800000), [
                     ("Crewship is an open beta. Parts marked beta work, but may still change.", 22, "0C0C0D", False),
                     ("The models and tools you connect receive the prompts and files that an agent sends them.", 22, "0C0C0D", False),
                     ("Agents in one crew share a workspace and can read each other's files, so put together only agents you would trust with the same secrets.", 22, "0C0C0D", False)])
                 + text(4, "Note", (left, H - 800000, W - 2 * left, 300000), [("Sample presentation from the Crewship demo. The people and the report are made up.", 12, "59544F", False)]))


def write(output, made=None, title="Meet Crewship", pictures=PICTURES):
    made = list(made or slides())
    files = {name: content.encode() for name, content in blank.parts()}
    override = '<Override PartName="/ppt/slides/slide1.xml" ContentType="' + blank.OFFICE + 'presentationml.slide+xml"/>'
    types = files["[Content_Types].xml"].decode()
    assert override in types
    files["[Content_Types].xml"] = types.replace(override, "".join(override.replace("slide1", f"slide{i}") for i in range(1, len(made) + 1))).replace(
        '<Default Extension="xml"', '<Default Extension="jpg" ContentType="image/jpeg"/><Default Extension="png" ContentType="image/png"/><Default Extension="xml"').encode()
    presentation = files["ppt/presentation.xml"].decode()
    first = '<p:sldId id="256" r:id="rId2"/>'
    assert first in presentation
    files["ppt/presentation.xml"] = presentation.replace(first, first + "".join(f'<p:sldId id="{255 + i}" r:id="rId{i + 2}"/>' for i in range(2, len(made) + 1))).encode()
    files["ppt/_rels/presentation.xml.rels"] = blank.rels(
        ("slideMaster", "slideMasters/slideMaster1.xml"), ("slide", "slides/slide1.xml"), ("theme", "theme/theme1.xml"),
        *[("slide", f"slides/slide{i}.xml") for i in range(2, len(made) + 1)]).encode()
    files["docProps/app.xml"] = files["docProps/app.xml"].replace(b"<Slides>1<", b"<Slides>%d<" % len(made))
    files["docProps/core.xml"] = files["docProps/core.xml"].replace(b"<dc:title></dc:title>", f"<dc:title>{title}</dc:title>".encode())
    files["ppt/media/crewship.png"] = Path(LOGO).read_bytes()
    tall = 266700
    for i, (image, shapes) in enumerate(made, 1):
        logo = picture(900, "Crewship", (W - 660400 - int(tall * LOGO_RATIO), H - 600000, int(tall * LOGO_RATIO), tall), "rId3" if image else "rId2")
        files[f"ppt/slides/slide{i}.xml"] = (blank.HEAD + f"<p:sld {blank.NS}><p:cSld><p:spTree>{blank.TREE}{shapes}{logo}</p:spTree></p:cSld><p:clrMapOvr><a:masterClrMapping/></p:clrMapOvr></p:sld>").encode()
        links = [("slideLayout", "../slideLayouts/slideLayout5.xml")]
        if image:
            links.append(("image", f"../media/{image}.jpg"))
            files[f"ppt/media/{image}.jpg"] = (pictures / f"{image}.jpg").read_bytes()
        links.append(("image", "../media/crewship.png"))
        files[f"ppt/slides/_rels/slide{i}.xml.rels"] = blank.rels(*links).encode()
    with zipfile.ZipFile(output, "w", zipfile.ZIP_STORED) as z:
        for name, content in files.items():
            info = zipfile.ZipInfo(name, (1980, 1, 1, 0, 0, 0))
            info.create_system, info.external_attr = 3, 0o644 << 16
            z.writestr(info, content)


if __name__ == "__main__":
    write(sys.argv[2] if len(sys.argv) > 2 else showcase / "file/meet-crewship.pptx")
