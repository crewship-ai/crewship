"""The motor bracket BR-120 as a DXF drawing in millimetres: python3 bracket.py <showcase dir>"""
import shutil, sys
from pathlib import Path
import ezdxf
from look import draw_logo
from ezdxf.enums import TextEntityAlignment as TA
root = sys.argv[1]
d = ezdxf.new("R2010", setup=True); d.units = ezdxf.units.MM; d.header["$MEASUREMENT"] = 1; m = d.modelspace()
for n, c, w in (("PART", 7, 50), ("HIDDEN", 8, 25), ("AXES", 1, 18), ("DIMENSIONS", 30, 18), ("HATCH", 9, 13), ("TEXT", 7, 18), ("SHEET", 7, 35)): d.layers.add(n, color=c, lineweight=w)
d.layers.get("AXES").dxf.linetype = "CENTER"; d.layers.get("HIDDEN").dxf.linetype = "DASHED"; d.header["$LTSCALE"] = 8
L = lambda n: {"layer": n}
W, H, R = 120, 85, 8
# front view, centre at 0,0
b = .41421356; x, y = W / 2, H / 2
m.add_lwpolyline([(-x + R, -y, 0), (x - R, -y, b), (x, -y + R, 0), (x, y - R, b), (x - R, y, 0), (-x + R, y, b), (-x, y - R, 0), (-x, -y + R, b)], format="xyb", close=True, dxfattribs=L("PART"))
for r in (16, 24): m.add_circle((0, 0), r, dxfattribs=L("PART"))
HOLES = [(i, j) for i in (-47.5, 47.5) for j in (-30, 30)]
for i, j in HOLES:
    m.add_circle((i, j), 4.5, dxfattribs=L("PART"))
    m.add_line((i - 8, j), (i + 8, j), dxfattribs=L("AXES")); m.add_line((i, j - 8), (i, j + 8), dxfattribs=L("AXES"))
m.add_line((-68, 0), (68, 0), dxfattribs=L("AXES")); m.add_line((0, -50), (0, 50), dxfattribs=L("AXES"))
# section through the middle, to the right
s = 105
def cut(points):
    m.add_lwpolyline(points, close=True, dxfattribs=L("PART")); h = m.add_hatch(dxfattribs=L("HATCH")); h.set_pattern_fill("ANSI31", scale=1.2); h.paths.add_polyline_path(points, is_closed=True)
for k in (1, -1): cut([(s, 16 * k), (s, y * k), (s + 12, y * k), (s + 12, 24 * k), (s + 26, 24 * k), (s + 26, 16 * k)])
for px in (s, s + 26): m.add_line((px, -16), (px, 16), dxfattribs=L("PART"))
m.add_line((s - 8, 0), (s + 34, 0), dxfattribs=L("AXES"))
st = d.dimstyles.duplicate_entry("EZDXF", "PART")
for k, v in dict(dimtxt=4, dimasz=3, dimscale=1, dimlfac=1, dimdec=1, dimtad=1, dimexo=2, dimexe=2, dimgap=1, dimtxsty="OpenSans", dimzin=8, dimclrd=30, dimclre=30, dimclrt=30).items(): st.dxf.set(k, v)
def dim(a, c, base, angle, text="<>"): m.add_linear_dim(base=base, p1=a, p2=c, angle=angle, text=text, dimstyle="PART", dxfattribs=L("DIMENSIONS")).render()
dim((-x, -y), (x, -y), (0, -66), 0); dim((-47.5, -30), (47.5, -30), (0, -56), 0); dim((-x, -y), (-x, y), (-84, 0), 90); dim((-47.5, -30), (-47.5, 30), (-72, 0), 90)
dim((s, -y), (s + 12, -y), (s, -54), 0); dim((s, -y), (s + 26, -24), (s, -64), 0)
dim((s, -16), (s, 16), (s - 14, 0), 90, "%%c32 H7"); dim((s + 26, -24), (s + 26, 24), (s + 40, 0), 90, "%%c48")
def lead(a, c, text):
    e = (c[0] + 34, c[1]); m.add_lwpolyline([a, c, e], dxfattribs=L("DIMENSIONS")); m.add_text(text, height=4, dxfattribs={"layer": "DIMENSIONS", "style": "OpenSans"}).set_placement((c[0] + 1, c[1] + 1.5))
lead((50.7, 33.2), (64, 54), "4 x %%c9"); lead((-57.7, 40.2), (-52, 56), "R8")
# sheet with its title block
m.add_lwpolyline([(-105, -100), (170, -100), (170, 80), (-105, 80)], close=True, dxfattribs=L("SHEET")); m.add_lwpolyline([(50, -100), (170, -100), (170, -74), (50, -74)], close=True, dxfattribs=L("SHEET"))
m.add_line((50, -86), (170, -86), dxfattribs=L("SHEET")); m.add_line((128, -100), (128, -74), dxfattribs=L("SHEET"))
for t, h, tx, ty in (("Motor bracket BR-120", 5, 54, -82), ("Steel S355, zinc plated 8 um", 3.4, 54, -91), ("Sample, the company is made up", 3, 54, -97), ("Version C", 4.5, 132, -82), ("Scale 1:1, mm", 3.4, 132, -94), ("Front", 4, -100, 71), ("Section", 4, 101, 71)):
    m.add_text(t, height=h, dxfattribs={"layer": "TEXT", "style": "OpenSans"}).set_placement((tx, ty), align=TA.LEFT)
draw_logo(m, 37, -98, 10, "TEXT"); d.set_modelspace_vport(height=200, center=(32, -10)); a = d.audit(); assert not a.errors, a.errors
out = root + "/file/motor-bracket.dxf"; d.saveas(out)
for app in ("part-bracket", "app-blocks"): docs = Path(f"{root}/app/{app}/docs"); docs.mkdir(parents=True, exist_ok=True); shutil.copy(out, docs / "motor-bracket.dxf")
