"""The document "Your first week with Crewship". WordCraft converts it to its own format."""
import sys,io
from docx import Document
from docx.shared import Pt,Cm,RGBColor
from docx.enum.text import WD_ALIGN_PARAGRAPH
from docx.oxml.ns import qn
from docx.oxml import OxmlElement
from PIL import Image
from look import LOGO,slim
ship,out=sys.argv[1:3]; BLUE,INK,MUTE=RGBColor(0x1B,0x75,0xFE),RGBColor(0x0C,0x0C,0x0D),RGBColor(0x59,0x54,0x4F)
d=Document(); slim(d); s=d.sections[0]; s.page_width,s.page_height=Cm(21),Cm(29.7); s.left_margin=s.right_margin=Cm(2.2); s.top_margin=Cm(2); s.bottom_margin=Cm(1.5)
s.header_distance=Cm(.75); q=s.header.paragraphs[0].add_run().add_picture(LOGO,height=Cm(.62)); q._inline.docPr.set("descr","Crewship")
def style(n,size,color,bold=False,before=0,after=6,line=1.15):
    t=d.styles[n]; t.font.name="Calibri"; t.font.size=Pt(size); t.font.color.rgb=color; t.font.bold=bold; r=t.element.get_or_add_rPr().find(qn("w:rFonts"))
    for a in("asciiTheme","hAnsiTheme","eastAsiaTheme","cstheme"): r.attrib.pop(qn("w:"+a),None)
    for a in("ascii","hAnsi","eastAsia","cs"): r.set(qn("w:"+a),"Calibri")
    t.paragraph_format.space_before=Pt(before); t.paragraph_format.space_after=Pt(after); t.paragraph_format.line_spacing=line
style("Normal",11,INK); style("Title",28,INK,False,10,2,1); style("Heading 1",15,INK,True,16,5,1); style("List Bullet",11,INK,after=3)
b=d.styles["Title"].element.pPr.find(qn("w:pBdr")); b is not None and d.styles["Title"].element.pPr.remove(b)
im=Image.open(ship).convert("RGB"); h=round(im.width*.24); im=im.crop((0,(im.height-h)//2,im.width,(im.height-h)//2+h)).resize((1400,336),Image.LANCZOS); f=io.BytesIO(); im.save(f,"JPEG",quality=84); f.seek(0)
p=d.add_paragraph(); p.paragraph_format.space_after=Pt(0); shape=p.add_run().add_picture(f,width=Cm(16.6)); shape._inline.docPr.set("descr","A sailing ship heads for a green island with a lighthouse")
d.add_paragraph("Your first week with Crewship",style="Title")
p=d.add_paragraph("One small step a day. By Friday, a report you used to write by hand is a routine."); p.runs[0].font.color.rgb=MUTE; p.runs[0].font.size=Pt(12.5)
d.add_paragraph("Before you start",style="Heading 1")
d.add_paragraph("Pick one piece of work that comes back every week and that you know well. A short report is ideal: you can tell at once whether the result is right.")
d.add_paragraph("The week",style="Heading 1")
rows=[("Monday","Ask an agent for one real report. Attach the file you normally work from.","A draft in Chat"),
("Tuesday","Correct the format once and ask the agent to remember it. Check that its memory is on.","A note in the agent's memory"),
("Wednesday","Make it a routine. Describe it in chat, or open Routines.","A routine with a schedule"),
("Thursday","Add an approval step, so nothing goes out before a manager or admin has seen it.","A request in the Inbox"),
("Friday","Save the result in Artifacts and share it with the people who need it.","A page the team can open")]
t=d.add_table(rows=1,cols=3); t.style="Table Grid"; t.autofit=False; W=(Cm(2.8),Cm(9.0),Cm(4.8))
def shade(c,x): e=OxmlElement("w:shd"); [e.set(qn("w:"+k),v) for k,v in(("val","clear"),("color","auto"),("fill",x))]; c._tc.get_or_add_tcPr().append(e)
def cell(c,x,bold=False,color=INK):
    q=c.paragraphs[0]; q.paragraph_format.space_before=q.paragraph_format.space_after=Pt(2.5); r=q.add_run(x); r.bold=bold; r.font.color.rgb=color
for c,x in zip(t.rows[0].cells,("Day","What to do","What you have at the end")): cell(c,x,True,MUTE); shade(c,"F3F2F1")
for i,r in enumerate(rows):
    cs=t.add_row().cells
    for k,(c,x) in enumerate(zip(cs,r)): cell(c,x,k==0,BLUE if k==0 else INK)
for r in t.rows:
    for c,w in zip(r.cells,W): c.width=w
B=t._tbl.tblPr; e=OxmlElement("w:tblBorders")
for n in("top","left","bottom","right","insideH","insideV"):
    x=OxmlElement("w:"+n); [x.set(qn("w:"+k),v) for k,v in(("val","single" if n in("top","bottom","insideH") else "nil"),("sz","4"),("space","0"),("color","E7E4E1"))]; e.append(x)
B.append(e); i=OxmlElement('w:tblInd'); i.set(qn('w:w'),'108'); i.set(qn('w:type'),'dxa'); B.append(i)
g=t._tbl.tblGrid
for c,w in zip(g.findall(qn("w:gridCol")),W): c.set(qn("w:w"),str(int(w.twips)))
d.add_paragraph("What makes a good first request",style="Heading 1")
last=None
for x in("Say who the report is for and how long it should be.","Attach the file. Do not describe the numbers from memory.","Name one thing that must be right, for example the total."): last=d.add_paragraph(x,style="List Bullet")
d.add_paragraph("Good to know",style="Heading 1")
d.add_paragraph("Agents in one crew share a workspace and can read each other's files. The models and tools you connect receive the prompts and files that an agent sends them. Crewship is an open beta, so check important results yourself.")
d.add_comment(last.runs,text="I would name the total of the orders here. That is the number Eva checks first.",author="Casey (agent)",initials="C")
d.core_properties.title="Your first week with Crewship"; d.core_properties.author="Crewship sample"; d.core_properties.comments=""; d.core_properties.created=d.core_properties.modified=__import__("datetime").datetime(2026,12,23); d.save(out)
