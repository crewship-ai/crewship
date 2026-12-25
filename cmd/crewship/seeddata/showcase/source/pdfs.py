"""The two PDFs of the demo: the offer of the harbour office and Crewship on one page."""
import sys
from look import LOGO,LOGO_RATIO,manrope
from reportlab.pdfgen.canvas import Canvas
from reportlab.lib.pagesizes import A4
from reportlab.lib.colors import HexColor as C
from reportlab.pdfbase import pdfmetrics
from reportlab.pdfbase.ttfonts import TTFont
from reportlab.lib.utils import simpleSplit
showcase=sys.argv[1]; W,H=A4
for n,k in(("Regular",400),("SemiBold",600),("Bold",500)): pdfmetrics.registerFont(TTFont("P-"+n,manrope(k)))
def logo(c,x,y,h=16): c.drawImage(LOGO,x,y,h*LOGO_RATIO,h,mask="auto"); return x+h*LOGO_RATIO+12
INK,MUTE,LINE=C("#0C0C0D"),C("#59544F"),C("#E7E4E1")
def canvas(path,title,subject):
    c=Canvas(path,pagesize=A4,invariant=1,initFontName="P-Regular"); c.setTitle(title); c.setSubject(subject); c.setAuthor("Crewship sample"); c.setCreator("Crewship demo"); return c
def text(c,x,y,s,size=10,font="Regular",color=INK,right=False):
    c.setFont("P-"+font,size); c.setFillColor(color); (c.drawRightString if right else c.drawString)(x,y,s)
def para(c,x,y,s,w,size=10,lead=14.5,color=MUTE):
    for l in simpleSplit(s,"P-Regular",size,w): text(c,x,y,l,size,color=color); y-=lead
    return y
def offer(path):
    R=C("#D9571E"); c=canvas(path,"Price offer: Harbour office","Sample, all amounts are made up"); L=56; X=W-56
    c.setFillColor(R); c.rect(0,H-12,W,12,0,1)
    text(c,L,H-64,"Quayside Studio",15,"Bold",R); text(c,L,H-80,"A made-up company",9.5,color=MUTE)
    text(c,X,H-64,"Offer 2027-014",11,"SemiBold",right=True); text(c,X,H-80,"Valid for 30 days",9.5,color=MUTE,right=True)
    text(c,L,H-136,"Harbour office",30,"Bold"); para(c,L,H-160,"Fit-out of one floor, 14 by 8 metres: a crew room, a meeting room, a server room and a kitchen. This is a sample. All amounts are made up.",W-2*L-90,10.5,15.5)
    y=H-222
    cols=[L,330,392,466,X]
    for s,x,r in(("WHAT",cols[0],0),("QUANTITY",cols[2],1),("UNIT PRICE",cols[3],1),("TOTAL",cols[4],1)): text(c,x,y,s,8,"SemiBold",MUTE,bool(r))
    c.setStrokeColor(INK); c.setLineWidth(1); c.line(L,y-8,X,y-8); y-=28
    # areas come from the plan: crew room 57.0, meeting room 21.1, server room 10.5, kitchen 8.1 m2
    items=[("Inner walls, 15 cm, with plaster and paint","55.4 m²",55.4,95),("Oak floor, crew room and meeting room","78.1 m²",78.1,82),("Tiles, kitchen","8.1 m²",8.1,68),("Antistatic floor, server room","10.5 m²",10.5,90),
           ("Doors: one at the entrance, three inside","4",4,640),("Windows with fitting","7",7,980),("Desks and chairs","6",6,720),("Meeting table with six chairs","1",1,2450),("Server room: cooling and a separate circuit","1",1,6900),("Kitchen with worktop","1",1,5200)]
    net=0; f=lambda v:f"€{v:,.2f}"
    for n,q,a,p in items:
        t=round(a*p,2); net+=t; text(c,cols[0],y,n,10); text(c,cols[2],y,q,10,right=True); text(c,cols[3],y,f(p),10,right=True); text(c,cols[4],y,f(t),10,right=True); c.setStrokeColor(LINE); c.setLineWidth(.6); c.line(L,y-9,X,y-9); y-=25
    vat=round(net*.21,2); y-=8
    for n,v,b in(("Without VAT",net,0),("VAT 21%",vat,0)): text(c,cols[3],y,n,10,color=MUTE,right=True); text(c,X,y,f(v),10,right=True); y-=19
    y-=10; c.setFillColor(C("#FBE7DC")); c.roundRect(330,y-14,X-330+10,36,6,0,1); text(c,344,y,"Total",12,"Bold"); text(c,X,y,f(net+vat),14,"Bold",R,True); y-=62
    for h,s,x in(("Included","Work, material, transport and cleaning at the end.",L),("Not included","Computers, network equipment and the building permit.",L+170),("Time","Nine weeks from the day you approve this offer.",L+340)): text(c,x,y,h,10,"SemiBold"); para(c,x,y-16,s,145,9.5,13.5)
    text(c,logo(c,L,39),44,"Sample document from the Crewship demo",8.5,color=MUTE); text(c,X,44,"Page 1 of 1",8.5,color=MUTE,right=True); c.save(); print(net,vat,net+vat)
def onepage(path):
    B=C("#1B75FE"); c=canvas(path,"Crewship on one page","What Crewship is, with a short form to fill in"); L=48; X=W-48; top=250
    c.saveState(); p=c.beginPath(); p.rect(0,H-top,W,top); c.clipPath(p,0,0); iw,ih=1600,None
    from PIL import Image
    im=Image.open(showcase+"/app/meet-crewship/pictures/ship.jpg"); k=max(W/im.width,top/im.height); c.drawImage(showcase+"/app/meet-crewship/pictures/ship.jpg",(W-im.width*k)/2,H-top+(top-im.height*k)/2,im.width*k,im.height*k); c.restoreState()
    text(c,L,H-top-46,"Crewship on one page",28,"Bold"); para(c,L,H-top-68,"A workspace where people and AI agents work together. You run it on your own server, with the agent tools you already use.",W-2*L-60,11.5,16.5,INK)
    y=H-top-128; cw=(X-L-24)/2
    for i,(h,s) in enumerate([("Chat","Ask an agent for a piece of work and give it the files. Come back to the conversation later."),("Routines","Turn work that repeats into a routine. It runs on a schedule, from a webhook or from chat."),("Memory","Agents keep your formats and decisions as plain text on your server. You can read and correct it."),("Vault (beta)","Keys and passwords are stored encrypted, and you decide which agents may use them.")]):
        x=L+(i%2)*(cw+24); yy=y-(i//2)*92; c.setFillColor(C("#F3F2F1")); c.roundRect(x,yy-66,cw,80,14,0,1); text(c,x+18,yy-6,h,12.5,"SemiBold",B); para(c,x+18,yy-23,s,cw-34,9.5,13.5,INK)
    y-=206; c.setStrokeColor(LINE); c.line(L,y+14,X,y+14); text(c,L,y-10,"Plan a first look together",15,"Bold"); text(c,L,y-27,"Fill it in here in the browser and save. The answers stay in this file.",9.5,color=MUTE)
    a=c.acroForm; o=dict(borderStyle="solid",borderWidth=1,borderColor=C("#B8C2D0"),fillColor=C("#FFFFFF"),textColor=INK,forceBorder=True,fontName="Helvetica",fontSize=11,height=26)
    for n,l,x,yy in(("name","Name",L,y-78),("company","Company",L+cw+24,y-78)): text(c,x,yy+32,l,9.5,"SemiBold"); a.textfield(name=n,tooltip=l,x=x,y=yy,width=cw,**o)
    text(c,L,y-100,"Preferred day",9.5,"SemiBold")
    for i,d in enumerate(("Monday","Tuesday","Wednesday","Thursday","Friday")):
        x=L+i*98; a.radio(name="day",tooltip="Preferred day",value=d,selected=False,x=x,y=y-126,size=15,buttonStyle="circle",borderColor=C("#7C889A"),fillColor=C("#FFFFFF"),textColor=B,borderWidth=1,forceBorder=False); text(c,x+21,y-122,d,10)
    text(c,logo(c,L,31),36,"Crewship is an open beta. Parts marked beta work, but may still change.",8.5,color=MUTE); c.save()
offer(showcase+"/app/harbour-office/docs/offer.pdf"); onepage(showcase+"/file/crewship-on-one-page.pdf")
