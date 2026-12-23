"""The sheet "Price quote (estimate)": python3 quote.py <out.xlsx>. The dataset's chat reads these cells, so their places stay."""
import sys
from look import LOGO,LOGO_RATIO
from openpyxl import Workbook
from openpyxl.drawing.image import Image
from openpyxl.styles import Alignment,Border,Font,PatternFill,Side
w=Workbook(); s=w.active; s.title="Quote"; s.sheet_view.showGridLines=False
INK,MUTE="0C0C0D","59544F"; fill=lambda c:PatternFill("solid",start_color=c,end_color=c); F=lambda **k:Font(name="Calibri",**({"size":11,"color":INK}|k)); under=Border(bottom=Side(style="thin",color="E7E4E1"))
for c,x in zip("ABCDEF",(3,30,14,17,22,19)): s.column_dimensions[c].width=x
def put(a,v,font=None,fmt=None,bg=None,al="left",b=None):
    c=s[a]; c.value=v; c.font=font or F(); c.alignment=Alignment(horizontal=al,vertical="center")
    if fmt: c.number_format=fmt
    if bg: c.fill=fill(bg)
    if b: c.border=b
CZK='#,##0" CZK"'
put("B2","Price quote: Crewship for Acme Company",F(size=20))
for c,h in zip("BCDEF",("Item","Quantity","Unit price","Discount","Total price")): put(c+"4",h,F(size=10,bold=True,color=MUTE),bg="F3F2F1",al="left" if c=="B" else "right")
for y,(n,q,p,d) in enumerate((("Crewship Team license",25,2500,.1),("Sales crew",1,18000,0),("Finance crew",1,12000,0),("Onboarding and training",1,45000,.2),("Priority support",1,8000,0)),5):
    put(f"B{y}",n,b=under); put(f"C{y}",q,fmt="#,##0",al="right",b=under); put(f"D{y}",p,fmt=CZK,al="right",b=under); put(f"E{y}",d,fmt="0%",al="right",b=under); put(f"F{y}",f"=C{y}*D{y}*(1-E{y})",fmt=CZK,al="right",b=under)
put("E11","Subtotal",F(color=MUTE),al="right"); put("F11","=SUM(F5:F9)",fmt=CZK,al="right")
put("E12","VAT 21%",F(color=MUTE),al="right"); put("F12","=F11*0.21",fmt=CZK,al="right")
put("E13","Total including VAT",F(bold=True),bg="DCE9FD",al="right"); put("F13","=F11+F12",F(bold=True),CZK,"DCE9FD","right")
for r in range(4,14): s.row_dimensions[r].height=22
s.row_dimensions[2].height=34; s.row_dimensions[13].height=28
g=Image(LOGO); g.height=26; g.width=26*LOGO_RATIO; s.add_image(g,"F2")
s.page_setup.orientation="landscape"; s.page_setup.fitToWidth=1; s.page_setup.fitToHeight=0; s.sheet_properties.pageSetUpPr.fitToPage=True; s.print_area="A1:F13"
w.properties.title="Price quote (estimate)"; w.properties.creator="Crewship sample"; w.save(sys.argv[1])
