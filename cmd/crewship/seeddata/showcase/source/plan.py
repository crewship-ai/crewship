"""One floor plan, the harbour office of the demo, as a DXF drawing and a 3D model."""
from look import draw_logo
import sys,json,struct,math
import numpy as np, ezdxf
from ezdxf.enums import TextEntityAlignment as TA
W,D=14.0,8.0
# x0,y0,x1,y1 and the openings along the longer side: from, to, kind
WALLS=[(0,0,14,.3,[(1.2,3.2,"win"),(5.6,6.6,"door"),(9.2,12.4,"win")]),(0,7.7,14,8,[(1,3,"win"),(4.6,6.6,"win"),(11.9,13.1,"win")]),
(0,.3,.3,7.7,[(2.2,5.8,"win")]),(13.7,.3,14,7.7,[(1.2,3.2,"win")]),(8,.3,8.15,7.7,[(2.4,3.3,"door"),(5.2,6.1,"door")]),(8.15,4.1,13.7,4.25,[(12.3,13.2,"door")]),(11.2,4.25,11.35,7.7,[])]
# hinge, radius, start and end angle, open leaf angle
DOORS=[((5.6,.3),1.0,0,90,90),((8,2.4),.9,90,180,180),((8.15,6.1),.9,270,360,0),((12.3,4.25),.9,0,90,90)]
DESKS=[(1.2,5.2),(2.8,5.2),(1.2,4.45),(2.8,4.45),(4.9,5.2),(4.9,4.45)]  # 1.5 x 0.7
ROOMS=[("Crew room",4.1,3.2,"57.0 m²" ),("Meeting room",10.9,.75,None),("Server room",9.65,4.75,None),("Kitchen",12.2,5.62,None)]
AREA={"Crew room":(.3,.3,8,7.7),"Meeting room":(8.15,.3,13.7,4.1),"Server room":(8.15,4.25,11.2,7.7),"Kitchen":(11.35,4.25,13.7,7.7)}
def pieces(w):
    x0,y0,x1,y1,op=w; h=x1-x0>y1-y0; a,b=(x0,x1) if h else (y0,y1); out=[]; p=a
    r=lambda s,e:(s,y0,e,y1) if h else (x0,s,x1,e)
    for s,e,k in op: out+=[(r(p,s),"wall"),(r(s,e),k)]; p=e
    return out+[(r(p,b),"wall")]
def dxf(path):
    d=ezdxf.new("R2010",setup=True); d.units=ezdxf.units.MM; d.header["$MEASUREMENT"]=1; m=d.modelspace()
    for n,c,lw in[("WALLS",7,50),("WINDOWS",150,25),("DOORS",3,25),("FURNITURE",252,18),("SERVER",1,35),("DIMENSIONS",30,18),("TEXT",7,18),("SHEET",7,35)]: d.layers.add(n,color=c,lineweight=lw)
    k=1000; P=lambda x,y:(x*k,y*k)
    def rect(l,x0,y0,x1,y1): m.add_lwpolyline([P(x0,y0),P(x1,y0),P(x1,y1),P(x0,y1)],close=True,dxfattribs={"layer":l})
    for w in WALLS:
        for r,t in pieces(w):
            if t=="wall":
                rect("WALLS",*r); h=m.add_hatch(dxfattribs={"layer":"WALLS","color":9}); h.paths.add_polyline_path([P(r[0],r[1]),P(r[2],r[1]),P(r[2],r[3]),P(r[0],r[3])],is_closed=True)
            elif t=="win":
                rect("WINDOWS",*r); x0,y0,x1,y1=r
                a,b=((x0,(y0+y1)/2),(x1,(y0+y1)/2)) if x1-x0>y1-y0 else (((x0+x1)/2,y0),((x0+x1)/2,y1)); m.add_line(P(*a),P(*b),dxfattribs={"layer":"WINDOWS"})
    for (x,y),r,s,e,o in DOORS:
        m.add_arc(P(x,y),r*k,s,e,dxfattribs={"layer":"DOORS"}); m.add_line(P(x,y),P(x+r*math.cos(math.radians(o)),y+r*math.sin(math.radians(o))),dxfattribs={"layer":"DOORS"})
    F={"layer":"FURNITURE"}
    for i,(x,y) in enumerate(DESKS): rect("FURNITURE",x,y,x+1.5,y+.7); m.add_circle(P(x+.75,y+(1.0 if y>5 else -.3)),250,dxfattribs=F)
    rect("FURNITURE",.7,.7,1.5,2.7); rect("FURNITURE",1.9,1.2,2.7,2.1)            # sofa, table
    m.add_ellipse(P(10.9,2.2),(1300,0),.5,dxfattribs=F)
    for x,y in CHAIRS: m.add_circle(P(x,y),230,dxfattribs=F)
    rect("FURNITURE",13.1,4.6,13.7,7.7); m.add_circle(P(12.15,6.85),450,dxfattribs=F)
    for x in(8.9,9.7): rect("SERVER",x,6.6,x+.6,7.6); m.add_line(P(x,6.6),P(x+.6,7.6),dxfattribs={"layer":"SERVER"})
    m.add_text("Crewship server",height=150,dxfattribs={"layer":"SERVER","style":"OpenSans"}).set_placement(P(9.6,6.3),align=TA.MIDDLE_CENTER)
    for n,x,y,_ in ROOMS:
        a=AREA[n]; m.add_text(n,height=230,dxfattribs={"layer":"TEXT","style":"OpenSans"}).set_placement(P(x,y),align=TA.MIDDLE_CENTER)
        m.add_text(f"{(a[2]-a[0])*(a[3]-a[1]):.1f} m2",height=150,dxfattribs={"layer":"TEXT","style":"OpenSans"}).set_placement(P(x,y-.33),align=TA.MIDDLE_CENTER)
    s=d.dimstyles.duplicate_entry("EZDXF","OFFICE"); s.dxf.dimtxt=180; s.dxf.dimasz=120; s.dxf.dimscale=1; s.dxf.dimlfac=.001; s.dxf.dimdec=2; s.dxf.dimtad=1; s.dxf.dimexo=150; s.dxf.dimexe=100; s.dxf.dimgap=60; s.dxf.dimtxsty="OpenSans"; s.dxf.dimzin=0; s.dxf.dimtsz=0; s.dxf.dimclrd=30; s.dxf.dimclre=30; s.dxf.dimclrt=30
    def dim(a,b,base,ang): m.add_linear_dim(base=P(*base),p1=P(*a),p2=P(*b),angle=ang,dimstyle="OFFICE",dxfattribs={"layer":"DIMENSIONS"}).render()
    dim((0,8),(14,8),(0,9.4),0); dim((0,8),(8,8),(0,8.7),0); dim((8.15,8),(14,8),(0,8.7),0); dim((14,0),(14,8),(15.4,0),90); dim((14,0),(14,4.1),(14.7,0),90); dim((14,4.25),(14,8),(14.7,0),90); dim((5.6,0),(6.6,0),(0,-.7),0)
    rect("SHEET",-1.4,-3.2,16.6,10.4); rect("SHEET",9.6,-3.0,16.4,-1.2); m.add_line(P(9.6,-2.1),P(16.4,-2.1),dxfattribs={"layer":"SHEET"})
    for t,h,x,y in[("Harbour office",320,9.9,-1.65),("Ground floor plan. Dimensions in metres.",160,9.9,-2.4),("Sample drawing. Quayside Studio is made up.",160,9.9,-2.75)]: m.add_text(t,height=h,dxfattribs={"layer":"TEXT","style":"OpenSans"}).set_placement(P(x,y),align=TA.MIDDLE_LEFT)
    draw_logo(m,*P(8.7,-2.75),800,"TEXT"); d.set_modelspace_vport(height=14500,center=(7600,3600)); a=d.audit(); assert not a.errors,a.errors; d.saveas(path)
CHAIRS=[(10.2,1.3),(10.9,1.2),(11.6,1.3),(10.2,3.1),(10.9,3.2),(11.6,3.1)]
MAT={"wall":("#F4F1EA",.9),"floor":("#C99B6A",.8),"tile":("#D7DDE3",.8),"dark":("#5A6678",.8),"ground":("#9CB2A0",1),"glass":("#8CC4E8",.2),"desk":("#E7C79A",.7),"screen":("#253043",.4),"blue":("#1667E0",.7),"navy":("#1D2839",.5),"led":("#7CF0B0",.4),"white":("#FFFFFF",.6),"green":("#4F8F5B",.9),"pot":("#C76A3F",.9),"sofa":("#D9663F",.9)}
class M:
    def __init__(s): s.t={}
    def tri(s,m,p): s.t.setdefault(m,[]).append(np.array(p,float))
    def box(s,m,x0,y0,x1,y1,z0,z1):
        c=lambda x,y,z:(x-W/2,z,D/2-y)
        q=[[c(x0,y0,z1),c(x1,y0,z1),c(x1,y1,z1),c(x0,y1,z1)],[c(x0,y1,z0),c(x1,y1,z0),c(x1,y0,z0),c(x0,y0,z0)],[c(x0,y0,z0),c(x1,y0,z0),c(x1,y0,z1),c(x0,y0,z1)],[c(x1,y1,z0),c(x0,y1,z0),c(x0,y1,z1),c(x1,y1,z1)],[c(x1,y0,z0),c(x1,y1,z0),c(x1,y1,z1),c(x1,y0,z1)],[c(x0,y1,z0),c(x0,y0,z0),c(x0,y0,z1),c(x0,y1,z1)]]
        for a,b,e,f in q: s.tri(m,[a,b,e]); s.tri(m,[a,e,f])
    def disc(s,m,x,y,rx,ry,z0,z1,n=28,top=None):
        t=1 if top is None else top; c=lambda a,z,k:(x+rx*k*math.cos(a)-W/2,z,D/2-(y+ry*k*math.sin(a)))
        for i in range(n):
            a,b=2*math.pi*i/n,2*math.pi*(i+1)/n; s.tri(m,[c(a,z0,1),c(b,z0,1),c(b,z1,t)]); s.tri(m,[c(a,z0,1),c(b,z1,t),c(a,z1,t)]); s.tri(m,[(x-W/2,z1,D/2-y),c(a,z1,t),c(b,z1,t)])
    def save(s,path):
        rgb=lambda h:[((int(h[i:i+2],16)/255)/12.92 if int(h[i:i+2],16)/255<=.04045 else ((int(h[i:i+2],16)/255+.055)/1.055)**2.4) for i in(1,3,5)]
        g={"asset":{"version":"2.0","generator":"harbour office demo"},"scene":0,"scenes":[{"nodes":[0]}],"nodes":[{"mesh":0,"name":"Harbour office"}],"meshes":[{"primitives":[]}],"materials":[],"accessors":[],"bufferViews":[],"buffers":[{}]}; b=bytearray()
        for i,(m,t) in enumerate(s.t.items()):
            p=np.array(t); n=np.cross(p[:,1]-p[:,0],p[:,2]-p[:,0]); n/=np.linalg.norm(n,axis=1)[:,None]; v=p.reshape(-1,3).astype("<f4"); n=np.repeat(n,3,0).astype("<f4"); h,r=MAT[m]
            mat={"name":m,"pbrMetallicRoughness":{"baseColorFactor":rgb(h)+[.45 if m=="glass" else 1],"metallicFactor":0,"roughnessFactor":r}}
            if m=="glass": mat|={"alphaMode":"BLEND"}
            if m=="led": mat|={"emissiveFactor":rgb(h)}
            g["materials"].append(mat); at={}
            for k,a in(("POSITION",v),("NORMAL",n)):
                g["bufferViews"].append({"buffer":0,"byteOffset":len(b),"byteLength":a.nbytes,"target":34962}); b+=a.tobytes()
                A={"bufferView":len(g["bufferViews"])-1,"componentType":5126,"count":len(a),"type":"VEC3"}
                if k=="POSITION": A|={"min":[float(x) for x in a.min(0)],"max":[float(x) for x in a.max(0)]}
                at[k]=len(g["accessors"]); g["accessors"].append(A)
            g["meshes"][0]["primitives"].append({"attributes":at,"material":i})
        g["buffers"][0]["byteLength"]=len(b); j=json.dumps(g,separators=(",",":")).encode(); j+=b" "*(-len(j)%4); b+=b"\0"*(-len(b)%4)
        open(path,"wb").write(struct.pack("<III",0x46546C67,2,28+len(j)+len(b))+struct.pack("<II",len(j),0x4E4F534A)+j+struct.pack("<II",len(b),0x004E4942)+bytes(b)); return sum(map(len,s.t.values()))
def glb(path,stage=3):
    m=M(); H=1.7; m.box("ground",-1.2,-1.2,15.2,9.2,-.35,-.12); m.box("dark" if stage<2 else "wall",0,0,W,D,-.12,0)
    for w in WALLS:
        for r,t in pieces(w):
            if t=="wall": m.box("wall",*r,0,H)
            elif t=="win":
                m.box("wall",*r,0,.8)
                if stage>1: x0,y0,x1,y1=r; m.box("glass",*((x0,(y0+y1)/2-.02,x1,(y0+y1)/2+.02) if x1-x0>y1-y0 else ((x0+x1)/2-.02,y0,(x0+x1)/2+.02,y1)),.8,H)
    if stage<2: return m.save(path)
    for n,a in AREA.items(): m.box({"Crew room":"floor","Meeting room":"floor","Server room":"dark","Kitchen":"tile"}[n],*a,0,.02)
    for (x,y),r,_,_,o in DOORS: c,s=round(math.cos(math.radians(o))),round(math.sin(math.radians(o))); m.box("blue",min(x,x+c*r)-(.025 if s else 0),min(y,y+s*r)-(.025 if c else 0),max(x,x+c*r)+(.025 if s else 0),max(y,y+s*r)+(.025 if c else 0),.02,H-.1)
    if stage<3: return m.save(path)
    def chair(x,y,mat="blue",back=1): m.box(mat,x-.2,y+back*.2,x+.2,y+back*.24,.55,.92); m.disc(mat,x,y,.24,.24,.42,.5); m.disc("screen",x,y,.04,.04,.02,.42,10); m.disc("screen",x,y,.2,.2,.02,.05,14)
    for x,y in DESKS:
        up=y>5; m.box("desk",x,y,x+1.5,y+.7,.7,.75)
        for a in(x+.05,x+1.4):
            for b in(y+.05,y+.6): m.box("screen",a,b,a+.05,b+.05,.02,.7)
        yb=y+.1 if up else y+.55; m.box("screen",x+.4,yb,x+1.1,yb+.04,.85,1.28); m.box("screen",x+.7,yb,x+.8,yb+.04,.75,.85); m.box("white",x+.5,y+(.42 if up else .12),x+1.0,y+(.56 if up else .26),.75,.77); chair(x+.75,y+(1.0 if up else -.3),back=1 if up else -1)
    m.box("sofa",.7,.7,1.5,2.7,.12,.45); m.box("sofa",.7,.7,.9,2.7,.45,.85); m.box("sofa",.9,.7,1.5,.88,.45,.65); m.box("sofa",.9,2.52,1.5,2.7,.45,.65); m.box("desk",1.9,1.2,2.7,2.1,.32,.38); m.box("screen",2.2,1.5,2.4,1.8,.02,.32)
    m.disc("desk",10.9,2.2,1.3,.65,.7,.76,40); m.box("screen",10.4,2.1,11.4,2.3,.02,.7)
    for x,y in CHAIRS: chair(x,y,back=1 if y>2 else -1)
    for x in(8.9,9.7):
        m.box("navy",x,6.6,x+.6,7.6,.02,1.62)
        for i in range(6): m.box("led",x+.08,6.58,x+.3,6.6,.3+i*.2,.33+i*.2)
    m.box("white",13.1,4.6,13.7,7.7,.02,.88); m.box("desk",13.08,4.6,13.7,7.7,.88,.93); m.disc("white",12.15,6.85,.45,.45,.72,.76); m.disc("screen",12.15,6.85,.05,.05,.02,.72,10); chair(12.15,6.2,"sofa",-1); chair(12.15,7.4,"sofa")
    for x,y,s in[(7.4,.8,1),(.75,7.2,1),(13.2,.75,.9),(7.45,7.2,1.1)]: m.disc("pot",x,y,.17*s,.17*s,.02,.4*s,18,1.2); m.disc("green",x,y,.12*s,.12*s,.4*s,.85*s,9,3); m.disc("green",x,y,.36*s,.36*s,.85*s,1.4*s,9,.25)
    for x in(-.7,14.7):
        for y in(1.5,4,6.5): m.disc("green",x,y,.35,.35,-.12,.7,9,.35)
    return m.save(path)
if __name__=="__main__":
    o=sys.argv[1]; dxf(o+"/harbour-office.dxf"); print([glb(f"{o}/office-{s}.glb",s) for s in(1,2,3)])
