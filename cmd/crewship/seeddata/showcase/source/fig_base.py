"""What the FigCraft designs of the demo are made of."""
import json,zipfile
N={}; ROOT={"id":1,"name":"Page","type":"page","children":[],"width":0.0,"height":0.0}; N["1"]=ROOT
hexc=lambda h:{"r":int(h[1:3],16)/255,"g":int(h[3:5],16)/255,"b":int(h[5:7],16)/255,"a":1.0}
def fill(h,o=1.0): return {"type":"solid","color":hexc(h),"opacity":o,"visible":True,"blend":"normal"}
def grad(a,b): return {"type":"gradient","kind":"linear","stops":[{"position":0.0,"color":hexc(a)},{"position":1.0,"color":hexc(b)}],"from":[0.0,0.0],"to":[1.0,1.0],"width":[-.5,.5],"opacity":1.0,"visible":True,"blend":"normal"}
STROKE=lambda w:{"weight":w,"align":"inside","sides":None,"cap_start":"none","cap_end":"none","join":"miter","miter_limit":4.0,"dashes":[]}
def node(p,t,name,x,y,w,h,f=None,r=0,stroke=None,shadow=False,**k):
    i=len(N)+1; n={"id":i,"name":name,"type":t,"parent":p["id"],"transform":[1.0,0.0,0.0,1.0,float(x),float(y)],"width":float(w),"height":float(h),"fills":[f if isinstance(f,dict) else fill(f)] if f else []}
    if t=="frame": n|={"children":[],"clip":True}
    if r: n["corners"]={"radii":[float(r)]*4,"smoothing":0.0}
    if stroke: n|={"strokes":[fill(stroke)],"stroke":STROKE(1.0)}
    if shadow: n["effects"]=[{"type":"dropShadow","color":{"r":.05,"g":.09,"b":.17,"a":.22},"offset":[0.0,24.0],"radius":48.0,"spread":-8.0,"blend":"normal","show_behind":False,"visible":True}]
    n|=k; N[str(i)]=n; p["children"].append(i); return n
def text(p,s,x,y,w,size=15,weight="Regular",color="#0C0C0D",lines=1,lh=135):
    return node(p,"text",s.replace("\n"," ")[:40],x,y,w,size*lh/100*lines,color,characters=s,style={"font_family":"Inter","font_style":weight,"font_size":float(size),"line_height":{"unit":"percent","value":float(lh)},"letter_spacing":{"unit":"percent","value":0.0},"decoration":"none","case":"original","fills":None,"link":None},child_layout={"sizing_h":"fixed","sizing_v":"hug","absolute":False,"min_w":None,"max_w":None,"min_h":None,"max_h":None,"grid_column":None,"grid_row":None,"grid_column_span":0,"grid_row_span":0})
def dot(p,x,y,d,c,letter=None,lc="#FFFFFF"):
    node(p,"ellipse","Avatar",x,y,d,d,c,start=0.0,sweep=6.283185307179586,inner=0.0)
    if letter: text(p,letter,x+d/2-6.3,y+d/2-11,20,16,"SemiBold",lc)
B,INK,MUTE,LINE,SOFT="#1B75FE","#0C0C0D","#59544F","#E7E4E1","#F3F2F1"
def save(name,path,thumbnail=None):
    doc={"format":"figcraft","version":1,"imageIndex":[],"name":name,"pages":[1],"nodes":N,"next_id":len(N)+1,"styles":[],"variables":{"collections":[],"variables":[]},"current_page":1,"document_colors":[],"comments":[]}
    def put(z,n,b): i=zipfile.ZipInfo(n,(2026,12,23,0,0,0)); i.compress_type=zipfile.ZIP_DEFLATED; z.writestr(i,b)
    with zipfile.ZipFile(path,"w") as z:
        put(z,"document.json",json.dumps(doc,ensure_ascii=False,separators=(",",":")))
        if thumbnail: put(z,"thumbnail.png",open(thumbnail,"rb").read())
