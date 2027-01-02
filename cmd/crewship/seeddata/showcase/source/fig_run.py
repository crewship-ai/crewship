import subprocess,json,base64,sys
src,png,saved,at=sys.argv[1:5]; from look import LOGO,LOGO_RATIO; b=base64.b64encode(open(src,"rb").read()).decode()
p=subprocess.Popen(["node","--no-warnings","eng.mjs","figcraft","w","--no-system-fonts","mcp","--headless","--automation-read-root","/w","--automation-write-root","/w"],stdin=subprocess.PIPE,stdout=subprocess.PIPE,stderr=open("fig.err","w"))
n=0
def rpc(m,q):
    global n; n+=1; p.stdin.write((json.dumps({"jsonrpc":"2.0","id":n,"method":m,"params":q})+"\n").encode()); p.stdin.flush()
    while True:
        l=p.stdout.readline()
        if not l: sys.exit("closed: "+open("fig.err").read()[:800])
        d=json.loads(l)
        if d.get("id")==n: return d
rpc("initialize",{"protocolVersion":"2024-11-05","capabilities":{},"clientInfo":{"name":"demo","version":"1"}}); p.stdin.write(b'{"jsonrpc":"2.0","method":"notifications/initialized"}\n')
tools=rpc("tools/list",{})["result"]["tools"]; print([t["name"] for t in tools])
run=[t for t in tools if "run" in t["name"] or "command" in t["name"]]; print(json.dumps(run[0]["inputSchema"])[:600])
t=[t for t in tools if t["name"]=="run_command"][0]; print(json.dumps(t["inputSchema"])[:500]); name="run_command"
def cmd(c,q):
    r=rpc("tools/call",{"name":name,"arguments":{"command":c,"params":q}}); 
    if "error" in r or r["result"].get("isError"): sys.exit(json.dumps(r)[:1200])
    t=r["result"]["content"][0]["text"]; return json.loads(t) if t[:1] in "{[" else t
r=cmd("file.open",{"data":b,"name":"phone.figcraft"}); print(str(r)[:500]); print(str(cmd("file.fontReport",{}))[:600])
x,y=map(int,at.split(",")); cmd("image.place",{"data":base64.b64encode(open(LOGO,"rb").read()).decode(),"x":x,"y":y,"width":42*LOGO_RATIO,"height":42,"parent":2,"name":"Crewship logo"})
r=cmd("file.export",{"format":"png","ids":[2]}); print({k:str(v)[:80] for k,v in r.items()}); open(png,"wb").write(base64.b64decode(r["data"]))
r=cmd("file.saveAs",{"data":True}); open(saved,"wb").write(base64.b64decode(r["data"])); p.kill()
