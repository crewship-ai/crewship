#!/usr/bin/env python3
"""Writes public/craft-samples/blank.pptx, the presentation "Blank" in New artifact starts from.

    python3 scripts/make-blank-presentation.py [output.pptx]

One empty title slide, 16:9, with six layouts. Everything in it is written here: no template,
picture or font of anybody else. The file is the same on every run, because the editor knows it by
its SHA-256 (`firstSave.blank` in lib/mooring/craft-apps.ts): change both together.
"""
import sys
import zipfile
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
A = 'http://schemas.openxmlformats.org/drawingml/2006/main'
P = 'http://schemas.openxmlformats.org/presentationml/2006/main'
R = 'http://schemas.openxmlformats.org/officeDocument/2006/relationships'
PKG = 'http://schemas.openxmlformats.org/package/2006'
OFFICE = 'application/vnd.openxmlformats-officedocument.'
NS = f'xmlns:a="{A}" xmlns:r="{R}" xmlns:p="{P}"'
HEAD = '<?xml version="1.0" encoding="UTF-8" standalone="yes"?>\n'
WIDTH, HEIGHT = 12192000, 6858000
LEFT, FULL = 838200, 10515600
TREE = ('<p:nvGrpSpPr><p:cNvPr id="1" name=""/><p:cNvGrpSpPr/><p:nvPr/></p:nvGrpSpPr><p:grpSpPr><a:xfrm><a:off x="0" y="0"/>'
        '<a:ext cx="0" cy="0"/><a:chOff x="0" y="0"/><a:chExt cx="0" cy="0"/></a:xfrm></p:grpSpPr>')
TITLE, BODY = 'Click to edit Master title style', 'Click to edit Master text styles'

# (type, idx, name, box or None to inherit it, body properties, list style)
SMALL = '<a:lstStyle><a:lvl1pPr marL="0" indent="0"{algn}><a:buNone/><a:defRPr sz="{sz}">{fill}</a:defRPr></a:lvl1pPr></a:lstStyle>'
GREY = '<a:solidFill><a:schemeClr val="tx2"/></a:solidFill>'
LAYOUTS = [
    ('title', 'Title Slide', [
        ('ctrTitle', None, 'Title', (1524000, 1122363, 9144000, 2387600), '<a:bodyPr anchor="b"/>', '<a:lstStyle><a:lvl1pPr algn="ctr"><a:defRPr sz="6000"/></a:lvl1pPr></a:lstStyle>'),
        ('subTitle', 1, 'Subtitle', (1524000, 3602038, 9144000, 1655762), '<a:bodyPr/>', SMALL.format(algn=' algn="ctr"', sz=2400, fill=GREY))]),
    ('obj', 'Title and Content', [
        ('title', None, 'Title', None, '<a:bodyPr/>', '<a:lstStyle/>'),
        (None, 1, 'Content', None, '<a:bodyPr/>', '<a:lstStyle/>')]),
    ('secHead', 'Section Header', [
        ('title', None, 'Title', (LEFT, 1709738, FULL, 2852737), '<a:bodyPr anchor="b"/>', '<a:lstStyle><a:lvl1pPr><a:defRPr sz="5400"/></a:lvl1pPr></a:lstStyle>'),
        ('body', 1, 'Text', (LEFT, 4589463, FULL, 1500187), '<a:bodyPr/>', SMALL.format(algn='', sz=2400, fill=GREY))]),
    ('twoObj', 'Two Content', [
        ('title', None, 'Title', None, '<a:bodyPr/>', '<a:lstStyle/>'),
        (None, 1, 'Content left', (LEFT, 1825625, 5181600, 4351338), '<a:bodyPr/>', '<a:lstStyle/>'),
        (None, 2, 'Content right', (6172200, 1825625, 5181600, 4351338), '<a:bodyPr/>', '<a:lstStyle/>')]),
    ('titleOnly', 'Title Only', [('title', None, 'Title', None, '<a:bodyPr/>', '<a:lstStyle/>')]),
    ('blank', 'Blank', []),
]
FOOTERS = [('dt', 10, 'Date', LEFT, 2743200, 'l', ''), ('ftr', 11, 'Footer', 4038600, 4114800, 'ctr', ''),
           ('sldNum', 12, 'Slide Number', 8610600, 2743200, 'r', '<a:fld id="{B6F15528-21DE-4FAA-801E-634DDDAF4B2B}" type="slidenum"><a:rPr lang="en-US"/><a:t>‹#›</a:t></a:fld>')]


def shape(number, name, kind, idx, box, body, style, text):
    ph = '<p:ph' + (f' type="{kind}"' if kind else '') + (f' idx="{idx}"' if idx is not None else '') + '/>'
    at = '<p:spPr/>' if box is None else f'<p:spPr><a:xfrm><a:off x="{box[0]}" y="{box[1]}"/><a:ext cx="{box[2]}" cy="{box[3]}"/></a:xfrm></p:spPr>'
    return (f'<p:sp><p:nvSpPr><p:cNvPr id="{number}" name="{name} {number - 1}"/><p:cNvSpPr><a:spLocks noGrp="1"/></p:cNvSpPr>'
            f'<p:nvPr>{ph}</p:nvPr></p:nvSpPr>{at}<p:txBody>{body}{style}<a:p>{text}<a:endParaRPr lang="en-US"/></a:p></p:txBody></p:sp>')


def run(text):
    return f'<a:r><a:rPr lang="en-US"/><a:t>{text}</a:t></a:r>'


def footers(first, placed):
    out = ''
    for i, (kind, idx, name, x, width, algn, text) in enumerate(FOOTERS):
        style = (f'<a:lstStyle><a:lvl1pPr algn="{algn}"><a:defRPr sz="1200">{GREY}</a:defRPr></a:lvl1pPr></a:lstStyle>' if placed else '<a:lstStyle/>')
        out += shape(first + i, name, kind, idx, (x, 6356350, width, 365125) if placed else None,
                     '<a:bodyPr anchor="ctr"/>' if placed else '<a:bodyPr/>', style, text)
    return out


def rels(*targets):
    return HEAD + f'<Relationships xmlns="{PKG}/relationships">' + ''.join(
        f'<Relationship Id="rId{i}" Type="{kind if "://" in kind else R + "/" + kind}" Target="{target}"/>' for i, (kind, target) in enumerate(targets, 1)) + '</Relationships>'


def level(n):
    size = (2800, 2400, 2000, 1800, 1800)[n]
    return (f'<a:lvl{n + 1}pPr marL="{228600 + 457200 * n}" indent="-228600" algn="l"><a:lnSpc><a:spcPct val="90000"/></a:lnSpc>'
            f'<a:spcBef><a:spcPts val="{1000 if n == 0 else 500}"/></a:spcBef><a:buFont typeface="Arial"/><a:buChar char="•"/>'
            f'<a:defRPr sz="{size}"><a:solidFill><a:schemeClr val="tx1"/></a:solidFill><a:latin typeface="+mn-lt"/></a:defRPr></a:lvl{n + 1}pPr>')


def theme():
    colors = {'dk1': '1F2328', 'lt1': 'FFFFFF', 'dk2': '57606A', 'lt2': 'F3F4F6', 'accent1': '2563EB', 'accent2': '0F9D8A', 'accent3': 'D97706',
              'accent4': '9333EA', 'accent5': 'DC2626', 'accent6': '64748B', 'hlink': '1D4ED8', 'folHlink': '6D28D9'}
    fill = '<a:solidFill><a:schemeClr val="phClr"/></a:solidFill>'
    line = '<a:ln w="{}">' + fill + '<a:prstDash val="solid"/></a:ln>'
    font = '<a:latin typeface="Arial"/><a:ea typeface=""/><a:cs typeface=""/>'
    return (HEAD + f'<a:theme xmlns:a="{A}" name="Crewship"><a:themeElements><a:clrScheme name="Crewship">'
            + ''.join(f'<a:{k}><a:srgbClr val="{v}"/></a:{k}>' for k, v in colors.items())
            + f'</a:clrScheme><a:fontScheme name="Crewship"><a:majorFont>{font}</a:majorFont><a:minorFont>{font}</a:minorFont></a:fontScheme>'
            + f'<a:fmtScheme name="Crewship"><a:fillStyleLst>{fill * 3}</a:fillStyleLst><a:lnStyleLst>'
            + ''.join(line.format(w) for w in (6350, 12700, 19050))
            + '</a:lnStyleLst><a:effectStyleLst>' + '<a:effectStyle><a:effectLst/></a:effectStyle>' * 3
            + f'</a:effectStyleLst><a:bgFillStyleLst>{fill * 3}</a:bgFillStyleLst></a:fmtScheme></a:themeElements></a:theme>')


def parts():
    n = len(LAYOUTS)
    overrides = [('/ppt/presentation.xml', 'presentationml.presentation.main'), ('/ppt/slideMasters/slideMaster1.xml', 'presentationml.slideMaster'),
                 ('/ppt/slides/slide1.xml', 'presentationml.slide'), ('/ppt/theme/theme1.xml', 'theme'), ('/docProps/app.xml', 'extended-properties')]
    overrides += [(f'/ppt/slideLayouts/slideLayout{i}.xml', 'presentationml.slideLayout') for i in range(1, n + 1)]
    yield '[Content_Types].xml', (HEAD + f'<Types xmlns="{PKG}/content-types"><Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/>'
                                  '<Default Extension="xml" ContentType="application/xml"/>'
                                  + ''.join(f'<Override PartName="{name}" ContentType="{OFFICE}{kind}+xml"/>' for name, kind in overrides)
                                  + '<Override PartName="/docProps/core.xml" ContentType="application/vnd.openxmlformats-package.core-properties+xml"/></Types>')
    yield '_rels/.rels', rels(('officeDocument', 'ppt/presentation.xml'), (PKG + '/relationships/metadata/core-properties', 'docProps/core.xml'), ('extended-properties', 'docProps/app.xml'))
    yield 'docProps/app.xml', HEAD + '<Properties xmlns="http://schemas.openxmlformats.org/officeDocument/2006/extended-properties"><Application>Crewship</Application><Slides>1</Slides></Properties>'
    yield 'docProps/core.xml', HEAD + (f'<cp:coreProperties xmlns:cp="{PKG}/metadata/core-properties" xmlns:dc="http://purl.org/dc/elements/1.1/"><dc:title></dc:title></cp:coreProperties>')
    yield 'ppt/presentation.xml', (HEAD + f'<p:presentation {NS}><p:sldMasterIdLst><p:sldMasterId id="2147483648" r:id="rId1"/></p:sldMasterIdLst>'
                                   f'<p:sldIdLst><p:sldId id="256" r:id="rId2"/></p:sldIdLst><p:sldSz cx="{WIDTH}" cy="{HEIGHT}"/><p:notesSz cx="{HEIGHT}" cy="9144000"/></p:presentation>')
    yield 'ppt/_rels/presentation.xml.rels', rels(('slideMaster', 'slideMasters/slideMaster1.xml'), ('slide', 'slides/slide1.xml'), ('theme', 'theme/theme1.xml'))
    yield 'ppt/theme/theme1.xml', theme()
    yield 'ppt/slideMasters/slideMaster1.xml', (
        HEAD + f'<p:sldMaster {NS}><p:cSld><p:bg><p:bgPr><a:solidFill><a:schemeClr val="bg1"/></a:solidFill><a:effectLst/></p:bgPr></p:bg><p:spTree>{TREE}'
        + shape(2, 'Title', 'title', None, (LEFT, 365125, FULL, 1325563), '<a:bodyPr anchor="ctr"><a:normAutofit/></a:bodyPr>', '<a:lstStyle/>', run(TITLE))
        + shape(3, 'Text', 'body', 1, (LEFT, 1825625, FULL, 4351338), '<a:bodyPr><a:normAutofit/></a:bodyPr>', '<a:lstStyle/>', run(BODY))
        + footers(4, True) + '</p:spTree></p:cSld><p:clrMap bg1="lt1" tx1="dk1" bg2="lt2" tx2="dk2" accent1="accent1" accent2="accent2" accent3="accent3" '
        'accent4="accent4" accent5="accent5" accent6="accent6" hlink="hlink" folHlink="folHlink"/><p:sldLayoutIdLst>'
        + ''.join(f'<p:sldLayoutId id="{2147483648 + i}" r:id="rId{i}"/>' for i in range(1, n + 1))
        + '</p:sldLayoutIdLst><p:txStyles><p:titleStyle><a:lvl1pPr algn="l"><a:lnSpc><a:spcPct val="90000"/></a:lnSpc><a:spcBef><a:spcPct val="0"/></a:spcBef><a:buNone/>'
        '<a:defRPr sz="4400"><a:solidFill><a:schemeClr val="tx1"/></a:solidFill><a:latin typeface="+mj-lt"/></a:defRPr></a:lvl1pPr></p:titleStyle><p:bodyStyle>'
        + ''.join(level(i) for i in range(5)) + '</p:bodyStyle><p:otherStyle/></p:txStyles></p:sldMaster>')
    yield 'ppt/slideMasters/_rels/slideMaster1.xml.rels', rels(*[('slideLayout', f'../slideLayouts/slideLayout{i}.xml') for i in range(1, n + 1)], ('theme', '../theme/theme1.xml'))
    for i, (kind, name, shapes) in enumerate(LAYOUTS, 1):
        body = ''.join(shape(j, label, ph, idx, box, props, style, run(TITLE if ph in ('title', 'ctrTitle') else BODY))
                       for j, (ph, idx, label, box, props, style) in enumerate(shapes, 2))
        yield f'ppt/slideLayouts/slideLayout{i}.xml', (HEAD + f'<p:sldLayout {NS} type="{kind}" preserve="1"><p:cSld name="{name}"><p:spTree>{TREE}{body}'
                                                       f'{footers(len(shapes) + 2, False)}</p:spTree></p:cSld><p:clrMapOvr><a:masterClrMapping/></p:clrMapOvr></p:sldLayout>')
        yield f'ppt/slideLayouts/_rels/slideLayout{i}.xml.rels', rels(('slideMaster', '../slideMasters/slideMaster1.xml'))
    slide = ''.join(shape(j, label, ph, idx, None, '<a:bodyPr/>', '<a:lstStyle/>', '') for j, (ph, idx, label, *_) in enumerate(LAYOUTS[0][2], 2))
    yield 'ppt/slides/slide1.xml', HEAD + f'<p:sld {NS}><p:cSld><p:spTree>{TREE}{slide}</p:spTree></p:cSld><p:clrMapOvr><a:masterClrMapping/></p:clrMapOvr></p:sld>'
    yield 'ppt/slides/_rels/slide1.xml.rels', rels(('slideLayout', '../slideLayouts/slideLayout1.xml'))


def write(output):
    # Stored, not compressed: the bytes then don't depend on the zlib of the machine.
    with zipfile.ZipFile(output, 'w', zipfile.ZIP_STORED) as z:
        for name, text in parts():
            info = zipfile.ZipInfo(name, (1980, 1, 1, 0, 0, 0))
            info.create_system, info.external_attr = 3, 0o644 << 16
            z.writestr(info, text.encode())


if __name__ == '__main__':
    write(sys.argv[1] if len(sys.argv) > 1 else ROOT / 'public/craft-samples/blank.pptx')
