"""The design "Spring banners": one campaign in three sizes. python3 fig_banners.py <out.figcraft> [thumbnail.png]"""
import math,sys
from fig_base import *
ROOT["name"]="Spring at home"
def turn(n,deg): a=math.radians(deg); n["transform"][:4]=[math.cos(a),math.sin(a),-math.sin(a),math.cos(a)]; return n
def bar(p,x0,y0,x1,y1,w,c):
    """A round bar between two points; a node turns around its top left corner."""
    d=math.hypot(x1-x0,y1-y0); a=math.atan2(y1-y0,x1-x0); turn(node(p,"rectangle","Arm",x0+math.sin(a)*w/2,y0-math.cos(a)*w/2,d,w,c,w/2),math.degrees(a))
def lamp(p,x,y,k):
    """The desk lamp of the shop, drawn from simple shapes. x, y is the middle of its base."""
    P=lambda a,b:(x+a*k,y+b*k); blue,dark="#1B75FE","#0E1729"
    node(p,"ellipse","Shadow",x-130*k,y-14*k,260*k,46*k,fill("#0C0C0D",.1),start=0.0,sweep=6.283185307179586,inner=0.0)
    a,b,c=P(0,-20),P(-84,-250),P(80,-400); bar(p,*a,*b,18*k,dark); bar(p,*b,*c,18*k,dark)
    node(p,"rectangle","Base",x-96*k,y-32*k,192*k,34*k,grad("#4A93FF",blue),17*k); 
    d=230*k; q=turn(node(p,"ellipse","Shade",0,0,d,d,grad("#5B9DFF",blue),start=math.pi,sweep=math.pi,inner=0.0),40); m=math.radians(40); hx,hy=P(112,-330)
    q["transform"][4]=hx-(math.cos(m)-math.sin(m))*d/2; q["transform"][5]=hy-(math.sin(m)+math.cos(m))*d/2
    for (u,v),z in ((b,40*k),(c,36*k)): node(p,"ellipse","Joint",u-z/2,v-z/2,z,z,blue,start=0.0,sweep=6.283185307179586,inner=0.0)
def button(p,x,y,k): b=node(p,"frame","Button",x,y,230*k,64*k,"#0C0C0D",32*k); text(b,"See the shop",42*k,18*k,170*k,22*k,"SemiBold","#FFFFFF",lh=130)
board=node(ROOT,"frame","Spring banners",0,0,2060,1420,"#FDFCFC")
text(board,"Spring at home",70,56,900,46,"Medium"); text(board,"One campaign in three sizes. Change the text once and ask an agent to redo the rest.",70,120,1200,20,color=MUTE)
f=node(board,"frame","Square 1080 x 1080",70,220,1080,1080,grad("#FBD9C6","#FEF4EF"),28)
text(f,"Harbour Goods",72,66,400,28,"SemiBold"); text(f,"A lamp that\nstays put",72,150,760,104,"Medium",lines=2,lh=104); text(f,"Two joints, a heavy base, € 89",72,392,600,30,color=MUTE); button(f,72,934,1.15); lamp(f,730,960,1.35)
f=node(board,"frame","Wide 1200 x 628",1220,220,770,403,grad("#D3E4FD","#F2F7FE"),24)
text(f,"Harbour Goods",40,34,260,18,"SemiBold"); text(f,"Light where\nyou work",40,92,430,54,"Medium",lines=2,lh=106); text(f,"Free delivery this week",40,220,300,19,color=MUTE); button(f,40,302,.78); lamp(f,560,350,.66)
f=node(board,"frame","Story 1080 x 1920",1220,693,341,607,grad("#E4DCFB","#F8F6FE"),24)
text(f,"Harbour Goods",28,28,200,15,"SemiBold"); text(f,"Spring\nat home",28,66,290,52,"Medium",lines=2,lh=104); lamp(f,150,478,.66); button(f,28,518,.8)
f=node(board,"frame","Notes",1601,693,389,607,SOFT,24); text(f,"Before you use them",28,28,330,24,"Medium")
for i,(a,b) in enumerate((("One idea","The same lamp and one sentence\nin every size."),("Check the price","It is the price from Margins and stock."),("A person approves","An agent prepares the sizes,\nyou decide what goes out."),("Sample","The shop and the products are made up."))): text(f,a,28,92+i*118,330,17,"SemiBold"); text(f,b,28,120+i*118,330,16,color=MUTE,lines=2)
save("Spring banners",*sys.argv[1:3])
