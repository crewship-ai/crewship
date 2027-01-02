"""The design "Crewship on your phone": three screens in a FigCraft file."""
import sys
from fig_base import *
ROOT["name"]="Phone screens"
board=node(ROOT,"frame","Crewship on your phone",0,0,1500,1160,grad("#DCEBFF","#F7F3EA"))
text(board,"Crewship on your phone",90,64,900,44,"Bold"); text(board,"A sample design with three screens: what waits for you, a chat with an agent, and an approval.",90,126,1200,19,color=MUTE)
def phone(n,x,title,sub,tab):
    text(board,sub,x,186,390,15,"SemiBold",B)
    f=node(board,"frame",title,x,216,390,844,"#FFFFFF",44,"#CBD5E3",True)
    text(f,"9:41",34,20,80,15,"SemiBold"); node(f,"rectangle","Camera",145,14,100,28,"#0F1723",14); text(f,title,24,66,340,28,"Bold")
    bar=node(f,"frame","Tab bar",0,766,390,78,"#FFFFFF"); node(bar,"rectangle","Line",0,0,390,1,LINE)
    for i,t in enumerate(("Inbox","Chat","Artifacts")):
        on=t==tab; w={"Inbox":38,"Chat":32,"Artifacts":58}[t]; c=65+i*130
        node(bar,"rectangle","Icon",c-11,14,22,18,B if on else "#C5CEDB",6); text(bar,t,c-w/2,40,80,13,"SemiBold" if on else "Regular",B if on else MUTE)
    return f
f=phone(1,90,"Inbox","1. See what waits for you","Inbox")
for i,(a,c,h,s,t,new) in enumerate((("R","#D9663F","Approve the Friday report","Routine is waiting for you","3:12 PM",1),("C",B,"Casey finished a draft","Weekly orders, one page","3:04 PM",1),("E","#7B5CD6","Eva mentioned you","Can we add the late orders?","11:20 AM",0),("O","#0F766E","Backup finished","Operations, no action needed","6:00 AM",0))):
    y=126+i*92; new and node(f,"rectangle","New",12,y-8,366,82,SOFT,16); dot(f,24,y+10,44,c,a); text(f,h,82,y+10,210,16,"SemiBold"); text(f,s,82,y+34,250,14,color=MUTE); text(f,t,304,y+12,66,12,color=MUTE)
f=phone(2,555,"Casey","2. Ask an agent","Chat")
text(f,"Finance & Marketing",24,102,300,14,color=MUTE)
b=node(f,"frame","You",86,146,280,104,B,20); text(b,"Draft the Friday report from\nthese numbers.",18,14,244,16,color="#FFFFFF",lines=2); c=node(b,"rectangle","File",18,66,112,26,"#FFFFFF",8); c["fills"][0]["opacity"]=.2; text(b,"orders.xlsx",30,70,100,13,"SemiBold","#FFFFFF")
b=node(f,"frame","Casey",24,274,306,276,SOFT,20); text(b,"The draft is ready. I marked two\nchanges since last week.",18,14,270,16,lines=2)
c=node(b,"frame","Report",18,72,270,140,"#FFFFFF",14,LINE); text(c,"Orders this week",16,12,200,13,"SemiBold",MUTE)
for i,h in enumerate((38,52,44,62,56,74,86)): node(c,"rectangle",f"Day {i+1}",16+i*35,126-h,25,h,B if i==6 else "#A9C6F5",5)
node(b,"rectangle","Open",18,226,134,36,B,12); text(b,"Open the report",31,235,120,13.5,"SemiBold","#FFFFFF")
b=node(f,"frame","Message",24,694,342,50,"#FFFFFF",25,"#CBD5E3"); text(b,"Message Casey",20,15,200,15,color=MUTE); dot(b,300,8,34,B); text(b,"↑",310.5,13,20,17,"Bold","#FFFFFF")
f=phone(3,1020,"Sign off","3. Decide before it goes out","Inbox")
text(f,"The routine is waiting for you",24,102,320,14,color=MUTE); c=node(f,"frame","Request",24,142,342,410,"#FFFFFF",22,LINE)
node(c,"rectangle","Label",20,20,118,26,"#FFF1D6",13); text(c,"Friday report",32,24,100,13,"SemiBold","#8A5A00"); text(c,"Send the Friday report\nto sales?",20,60,300,22,"Bold",lines=2,lh=125)
for i,(k,v) in enumerate((("Prepared by","Casey"),("Data","orders.xlsx"),("Goes to","Sales team"),("Started","Friday 3:00 PM"))):
    y=138+i*44; node(c,"rectangle","Line",20,y,302,1,LINE); text(c,k,20,y+12,120,15,color=MUTE); text(c,v,150,y+12,172,15,"SemiBold")
node(c,"rectangle","Note",20,326,302,64,SOFT,14); text(c,"Nothing is sent until a manager\nor admin approves it.",36,338,270,14,color=INK,lines=2)
b=node(f,"frame","Approve",24,580,342,54,B,16); text(b,"Approve",137,16,120,17,"SemiBold","#FFFFFF"); b=node(f,"frame","Reject",24,646,342,54,"#FFFFFF",16,"#CBD5E3"); text(b,"Reject",145,16,120,17,"SemiBold")
save("Crewship on your phone",*sys.argv[1:3])
