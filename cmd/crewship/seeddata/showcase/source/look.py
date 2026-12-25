"""The look of www.crewship.ai for the files the demo makes in Python: colours, Manrope and the logo."""
import io, re, struct
from pathlib import Path
from fontTools.ttLib import TTFont as _Font
from fontTools.varLib.instancer import instantiateVariableFont

ROOT = Path(__file__).resolve().parents[5]
LOGO, ICON = (str(Path(__file__).parent / f"pictures/{n}.png") for n in ("crewship", "crewship-icon"))  # logo.mjs
with open(LOGO, "rb") as f: _w, _h = struct.unpack(">II", f.read(24)[16:])
LOGO_RATIO = _w / _h
INK, MUTE, SOFT, PAPER, LINE = "#0C0C0D", "#59544F", "#F3F2F1", "#FDFCFC", "#E7E4E1"
SAIL, ORANGE, GREEN, VIOLET, TEAL, PINK = "#1B75FE", "#D9571E", "#12805F", "#7A55E0", "#0F7F90", "#C93A62"
WASH = {SAIL: "#DCE9FD", ORANGE: "#FBE7DC", GREEN: "#DDEFE8", VIOLET: "#E9E3FB", TEAL: "#DAEEF0", PINK: "#F9E0E6"}


def manrope(weight):
    """One weight of the bundled variable font as TrueType."""
    font = _Font(ROOT / "public/fonts/manrope/ManropeVariable-latin.woff2"); font.flavor = None
    font = instantiateVariableFont(font, {"wght": weight}); out = io.BytesIO(); font.save(out); out.seek(0)
    return out


def logo_path():
    """The sail as absolute moves and curves in the 1024 box of the logo."""
    from fontTools.svgLib.path import parse_path
    from fontTools.pens.recordingPen import RecordingPen
    from fontTools.pens.transformPen import TransformPen
    pen = RecordingPen()
    for d in re.findall(r'<path d="([^"]+)"', (ROOT / "public/logo.svg").read_text()): parse_path(d, TransformPen(pen, (.7936, 0, 0, .7936, 194.6, 234.9)))
    return pen.value


def draw_logo(space, x, y, size, layer):
    """The logo in a drawing: a rounded square and three sails, bottom left corner at x, y."""
    k = size / 1024; px, py, start = 0, 0, None; r = size * .225; b = .41421356
    space.add_lwpolyline([(x + r, y, 0), (x + size - r, y, b), (x + size, y + r, 0), (x + size, y + size - r, b), (x + size - r, y + size, 0), (x + r, y + size, b), (x, y + size - r, 0), (x, y + r, b)], format="xyb", close=True, dxfattribs={"layer": layer})
    points = []
    def flush():
        if len(points) > 2:
            hatch = space.add_hatch(color=5, dxfattribs={"layer": layer}); hatch.paths.add_polyline_path(points, is_closed=True)
    for verb, args in logo_path():
        at = [(x + a * k, y + size - c * k) for a, c in args]
        if verb == "moveTo": flush(); points = [at[0]]
        elif verb == "lineTo": points.append(at[0])
        elif verb == "curveTo":
            p0, (p1, p2, p3) = points[-1], at
            points += [tuple((1 - t) ** 3 * p0[i] + 3 * (1 - t) ** 2 * t * p1[i] + 3 * (1 - t) * t * t * p2[i] + t ** 3 * p3[i] for i in (0, 1)) for t in (.33, .67, 1)]
        elif verb == "qCurveTo":
            p0, (p1, p2) = points[-1], at[-2:]
            points += [tuple((1 - t) ** 2 * p0[i] + 2 * (1 - t) * t * p1[i] + t * t * p2[i] for i in (0, 1)) for t in (.5, 1)]
    flush()


def slim(document):
    """Leave out what the python-docx template brings and no document here uses; it is most of the file."""
    from docx.oxml.ns import qn
    for key, rel in list(document.part.rels.items()):
        if rel.reltype.endswith(("/stylesWithEffects", "/customXml")): del document.part.rels[key]
    styles = document.styles.element
    for t in [t for t in styles.findall(qn("w:style")) if t.get(qn("w:type")) == "table" and t.get(qn("w:styleId")) not in ("TableNormal", "TableGrid")]: styles.remove(t)
