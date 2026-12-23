"""The sheet "Crew cost plan". GridCraft calculates it afterwards, so results are stored."""
import sys
from look import LOGO,LOGO_RATIO
from openpyxl.drawing.image import Image
from openpyxl import Workbook
from openpyxl.styles import Font,PatternFill,Alignment,Border,Side
from openpyxl.worksheet.datavalidation import DataValidation
w=Workbook(); s=w.active; s.title="Cost plan"; s.sheet_view.showGridLines=False
INK,MUTE="0C0C0D","59544F"; fill=lambda c:PatternFill("solid",start_color=c,end_color=c); F=lambda **k:Font(name="Calibri",**({"size":11,"color":INK}|k)); line=Side(style="thin",color="E7E4E1"); top=Side(style="medium",color="1B75FE")
for c,x in zip("ABCDEFG",(3,30,17,17,17,17,17)): s.column_dimensions[c].width=x
def put(a,v,font=None,fmt=None,bg=None,al="left",b=None):
    c=s[a]; c.value=v; c.font=font or F(); c.alignment=Alignment(horizontal=al,vertical="center",wrap_text=False)
    if fmt: c.number_format=fmt
    if bg: c.fill=fill(bg)
    if b: c.border=b
EUR,YEL='#,##0.00" EUR"',"FFF3BF"; under=Border(bottom=line)
put("B2","Crew cost plan",F(size=22)); put("B3","Change the yellow cells, the rest is calculated. All numbers are samples.",F(color=MUTE))
for c,h in zip("BCDEFG",("Crew","Runs per month","Price per run","Per month","Per year","Share of cost")): put(c+"5",h,F(bold=True,color=MUTE,size=10),bg="F3F2F1",al="left" if c=="B" else "right")
for i,(n,r,p) in enumerate((("Marketing",420,.18),("Support",160,.42),("Engineering",90,.95))):
    y=6+i; put(f"B{y}",n,b=under); put(f"C{y}",r,fmt="#,##0",bg=YEL,al="right",b=under); put(f"D{y}",p,fmt=EUR,bg=YEL,al="right",b=under)
    put(f"E{y}",f"=C{y}*D{y}",fmt=EUR,al="right",b=under); put(f"F{y}",f"=E{y}*12",fmt=EUR,al="right",b=under); put(f"G{y}",f"=E{y}/$E$9",fmt="0.0%",al="right",b=under)
B=F(bold=True); T=Border(top=top)
put("B9","All crews",B,b=T,bg="DCE9FD"); put("C9","=SUM(C6:C8)",B,"#,##0","DCE9FD","right",T); put("D9","=E9/C9",B,EUR,"DCE9FD","right",T)
for c,f in(("E",EUR),("F",EUR),("G","0.0%")): put(c+"9",f"=SUM({c}6:{c}8)",B,f,"DCE9FD","right",T)
put("B11","What if",F(size=14))
put("B12","More runs next year",b=under); put("C12",.2,fmt="0%",bg=YEL,al="right",b=under)
put("B13","Limit for one month",b=under); put("C13",300,fmt=EUR,bg=YEL,al="right",b=under)
put("B14","Cost of next year",b=under); put("C14","=F9*(1+C12)",fmt=EUR,al="right",b=under)
put("B15","One month next year",b=under); put("C15","=C14/12",fmt=EUR,al="right",b=under)
put("B16","Left under the limit",B,b=under); put("C16","=C13-C15",B,EUR,al="right",b=under)
put("B17","Does it fit?",B); put("C17",'=IF(C16>=0,"Yes","No, over the limit")',B,al="right")
for r,h in((2,34),(3,20),(5,24),(6,22),(7,22),(8,22),(9,26),(11,26),*((i,22) for i in range(12,18))): s.row_dimensions[r].height=h
v=DataValidation(type="decimal",operator="greaterThanOrEqual",formula1="0",showErrorMessage=True,errorTitle="Not a number",error="Write zero or a positive number."); v.add("C6:D8"); v.add("C12:C13"); s.add_data_validation(v)
s.page_setup.orientation="landscape"; s.page_setup.fitToWidth=1; s.page_setup.fitToHeight=0; s.sheet_properties.pageSetUpPr.fitToPage=True; s.print_area="A1:G17"
g=Image(LOGO); g.height=26; g.width=26*LOGO_RATIO; s.add_image(g,"G2"); w.properties.title="Crew cost plan"; w.properties.creator="Crewship sample"; w.save(sys.argv[1])
