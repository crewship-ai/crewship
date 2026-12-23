import json,sys
A=sys.argv[1]
def w(p,o): open(f"{A}/{p}","w").write(json.dumps(o,indent=2,ensure_ascii=False)+"\n")
def batch(rows): return {"base_version":1,"documents":[{"id":i,"ifVersion":0,"value":v} for i,v in rows]}
P=lambda *t:[{"paragraph":x} for x in t]
def step(id,title,text,alt): return {"width":1,"blocks":[
 {"id":f"{id}-picture","type":"gallery","images":[{"file":f"pictures/{id}.jpg","alt":alt}]},
 {"id":f"{id}-step","type":"section","title":title,"blocks":[{"id":f"{id}-text","type":"text","content":P(text)}]}]}
def col(id,title,items): return {"width":1,"blocks":[{"id":id,"type":"section","title":title,"blocks":[{"id":id+"-list","type":"text","content":[{"list":items}]}]}]}
meet={"schema_version":1,"lang":"en","logo":{"file":"brand/crewship.png","alt":"Crewship"},"title":"Meet Crewship","theme":{"style":"crewship","accent":"#1B75FE"},"screens":[
{"id":"tour","title":"Tour","blocks":[
 {"id":"cover","type":"hero","title":"Build a team of AI agents. Keep what they learn.","subtitle":"People and agents work together in Crewship, on a server you run yourself.","image":{"file":"pictures/ship.jpg","alt":"A sailing ship heads for a green island with a lighthouse"}},
 {"id":"story","type":"heading","level":2,"text":"How one Friday report becomes a routine"},
 {"id":"story-text","type":"text","content":P("Somebody writes the same report every Friday. Follow it through Crewship, from the first question to a page the whole team can open.")},
 {"id":"steps-1","type":"columns","columns":[
  step("ask","Ask","Write to your agent in chat and give it the file. It works in its crew's Linux workspace with your files and tools.","A chat: Draft the Friday report from these numbers. Casey answers that the draft is ready."),
  step("remember","Remember","With memory on, the agent keeps your format and decisions as plain text on your server.","A memory file with four notes on how to write the Friday report"),
  step("repeat","Repeat","Make it a routine. It starts every Friday at 3 PM and leaves a record of each run.","A week with the Friday report planned for Friday")]},
 {"id":"steps-2","type":"columns","columns":[
  step("own","Own","The report becomes an issue with a person and an agent on it, so nobody asks whose job it is.","An issue owned by Eva, with the agent Casey doing the work"),
  step("check","Check","The routine stops and waits. The report goes out only after a manager or admin approves it.","A request to approve the Friday report, with the buttons Approve and Reject"),
  step("share","Share","Save the finished work in Artifacts, next to your Apps, documents, sheets and drawings.","The Artifacts library with an App, a sheet, a document and a PDF")]}]},
{"id":"inside","title":"What is inside","blocks":[
 {"id":"inside-head","type":"heading","level":1,"text":"What is inside"},
 {"id":"inside-text","type":"text","content":P("Crewship is an open beta. Parts marked beta work, but may still change.")},
 {"id":"inside-columns","type":"columns","columns":[
  col("work","Your workspace",["Chat: conversations with your agents that you can pick up later","Inbox: messages, mentions and decisions that wait for you","Issues: projects and tasks shared by people and agents","Routines: work on a schedule, from a webhook or from chat","Activity: what your agents are doing and why","Artifacts (beta): Apps, documents, sheets and drawings"]),
  col("team","Your AI team",["Agents: each with its own role, instructions and tools","Crews: a lead plans the work and gives it to specialists","Memory: kept per agent or shared by a crew","Skills: playbooks that teach agents how you work","Models: Claude Code, with Codex CLI and OpenCode as experimental options"]),
  col("control","Your control",["Your server: the database, files and backups stay with you","Roles: from Owner to Viewer, checked on every request","Approvals (beta): a person decides before work goes on","Vault (beta): keys and passwords stored encrypted","Audit journal: a signed record of what agents did"])]},
 {"id":"note","type":"section","title":"Good to know","blocks":[{"id":"note-text","type":"text","content":P("The models and tools you connect receive the prompts and files that an agent sends them. Agents in one crew share a workspace and can read each other's files, so put together only agents you would trust with the same secrets.")}]}]},
{"id":"start","title":"Your first week","blocks":[
 {"id":"start-head","type":"heading","level":1,"text":"Your first week"},
 {"id":"start-text","type":"text","content":P("One small step a day. Tick it off when it is done.")},
 {"id":"days","type":"tasks","title":"Monday to Friday","source":{"collection":"steps","sort":"order","limit":10},"fields":{"title":"task","note":"note"},"done":"steps-done"},
 {"id":"look","type":"section","title":"More to open in Artifacts","blocks":[{"id":"look-text","type":"text","content":[{"list":["Crew at work: a week of a team on one page, with charts","Harbour office: a page for one client, with a 3D model and a drawing","Crew cost plan: a sheet that calculates as you type","Your first week with Crewship: the longer guide, in Word"]},{"paragraph":"A page like Harbour office starts as a request in chat: an agent builds it, its owner checks it, approves it and shares it with the client."}]}]}]}]}
w("meet-crewship/app.json",meet); w("meet-crewship/dashboard.json",{"schema_version":1,"collections":["steps","steps-done"]})
w("meet-crewship/rows/steps.json",batch([(d,{"order":i+1,"task":t,"note":n}) for i,(d,t,n) in enumerate([
 ("monday","Ask an agent for one real report","Monday · Open Chat, attach a file and say what you need"),
 ("tuesday","Check that its memory is on","Tuesday · Correct the format once and ask it to remember"),
 ("wednesday","Make it a routine","Wednesday · Describe it in chat or open Routines"),
 ("thursday","Add an approval step","Thursday · The routine waits in the Inbox until a manager approves"),
 ("friday","Share the result","Friday · Open it in Artifacts and choose Share")])]))
runs=[("Mon",18,1),("Tue",26,2),("Wed",31,1),("Thu",24,3),("Fri",34,2),("Sat",8,0),("Sun",7,0)]
crews=[("Sales & Shipping","Follows up inquiries and late deliveries",61,14,"Working","ok"),("Finance & Marketing","Matches invoices and writes the Friday report",48,11,"Waiting for approval","warning"),("Operations","Watches the containers and backups",39,6,"Working","ok")]
assert sum(r[1] for r in runs)==sum(c[2] for c in crews)==148 and sum(c[3] for c in crews)==31
M=lambda id,label,f,**k:{"width":1,"blocks":[dict(id=id,type="metric",label=label,source={"collection":"week","document":"now"},fields=f,**k)]}
crew={"schema_version":1,"lang":"en","logo":{"file":"brand/crewship.png","alt":"Crewship"},"title":"Crew at work","theme":{"style":"crewship","accent":"#12805F"},"screens":[
{"id":"week","title":"This week","blocks":[
 {"id":"head","type":"heading","level":1,"text":"Crew at work"},
 {"id":"sample","type":"text","content":P("One week of a made-up company with three crews. All numbers are samples.")},
 {"id":"numbers","type":"columns","columns":[M("runs","Runs this week",{"value":"runs","delta":"runs_change"},good="up"),M("closed","Issues closed",{"value":"closed","target":"planned"},good="up"),M("waiting","Waiting for a person",{"value":"waiting"}),M("share","Runs that finished",{"value":"finished"},format="percent")]},
 {"id":"charts","type":"columns","columns":[
  {"width":1,"blocks":[{"id":"by-day","type":"chart","kind":"bar","title":"Runs by day","source":{"collection":"days","sort":"order"},"label":"day","series":[{"field":"finished","name":"Finished"},{"field":"stopped","name":"Did not finish"}]}]},
  {"width":1,"blocks":[{"id":"by-crew","type":"chart","kind":"bar","title":"Issues closed by crew","source":{"collection":"crews","sort":"order"},"label":"name","series":[{"field":"closed","name":"Closed"}]}]}]},
 {"id":"decisions","type":"table","title":"Waiting for a person","source":{"collection":"decisions","sort":"order"},"columns":[{"field":"what","label":"What"},{"field":"crew","label":"Crew"},{"field":"who","label":"Who decides"},{"field":"since","label":"Since"}]}]},
{"id":"crews","title":"Crews","blocks":[
 {"id":"crews-head","type":"heading","level":1,"text":"Three crews, one week"},
 {"id":"crew-cards","type":"cards","source":{"collection":"crews","sort":"order"},"fields":{"title":"name","subtitle":"job","text":"week","status":"status","state":"state"}},
 {"id":"trend","type":"chart","kind":"line","title":"Runs over eight weeks","source":{"collection":"weeks","sort":"order"},"label":"week","series":[{"field":"sales","name":"Sales & Shipping"},{"field":"finance","name":"Finance & Marketing"},{"field":"ops","name":"Operations"}]}]},
{"id":"report","title":"Friday report","blocks":[
 {"id":"report-head","type":"heading","level":1,"text":"One Friday report, step by step"},
 {"id":"report-text","type":"text","content":P("This routine belongs to Finance & Marketing. Each step leaves a record that you can open later in Routines.")},
 {"id":"report-steps","type":"table","title":"Last run","source":{"collection":"report","sort":"order"},"columns":[{"field":"time","label":"Time"},{"field":"step","label":"Step"},{"field":"who","label":"Who"},{"field":"result","label":"Result"}]},
 {"id":"live","type":"section","title":"Make this page yours","blocks":[{"id":"live-text","type":"text","content":P("The numbers here are rows of data, kept apart from the design. When you or someone with Edit access writes new rows, the charts change without a new version.")}]}]}]}
w("crew-at-work/app.json",crew); w("crew-at-work/dashboard.json",{"schema_version":1,"collections":["week","days","crews","weeks","decisions","report"]})
st=sum(r[2] for r in runs)
w("crew-at-work/rows/week.json",batch([("now",{"runs":148,"runs_change":12,"closed":31,"planned":35,"waiting":3,"finished":round((148-st)/148,3)})]))
w("crew-at-work/rows/days.json",batch([(d.lower(),{"order":i+1,"day":d,"finished":r-s,"stopped":s}) for i,(d,r,s) in enumerate(runs)]))
w("crew-at-work/rows/crews.json",batch([(["sales","finance","operations"][i],{"order":i+1,"name":n,"job":j,"runs":r,"closed":c,"week":f"{r} runs, {c} issues closed","status":s,"state":q}) for i,(n,j,r,c,s,q) in enumerate(crews)]))
W=[(38,30,31),(41,33,30),(44,31,34),(47,38,33),(52,40,36),(50,43,35),(56,43,37),(61,48,39)]; assert sum(W[-1])-sum(W[-2])==12
w("crew-at-work/rows/weeks.json",batch([(f"w{i+1}",{"order":i+1,"week":f"Week {i+1}","sales":a,"finance":b,"ops":c}) for i,(a,b,c) in enumerate(W)]))
w("crew-at-work/rows/decisions.json",batch([("report",{"order":1,"what":"Send the Friday report to sales","crew":"Finance & Marketing","who":"Eva","since":"Friday 3:12 PM"}),("claim",{"order":2,"what":"File a claim for a late delivery","crew":"Sales & Shipping","who":"Martin","since":"Friday 11:40 AM"}),("backup",{"order":3,"what":"Move backups to the new disk","crew":"Operations","who":"Jana","since":"Thursday 4:05 PM"})]))
w("crew-at-work/rows/report.json",batch([(f"s{i+1}",{"order":i+1,"time":t,"step":s,"who":q,"result":r}) for i,(t,s,q,r) in enumerate([
 ("3:00 PM","Start on schedule","Routine","Started"),("3:01 PM","Read the orders of the week","Jordan","Done"),("3:04 PM","Write one page with a chart","Casey","Done"),("3:12 PM","Approve before it goes out","Eva","Waiting"),("After that","Send it to sales","Routine","Not started")])]))

# Harbour office: a page for one client. Same plan as harbour-office.dxf (plan.py).
G=lambda *i:[{"file":f"pictures/{f}.jpg","alt":a,"caption":c} for f,a,c in i]
F=lambda n,l,k,**x:dict(name=n,label=l,kind=k,**x)
office={"schema_version":1,"lang":"en","logo":{"file":"brand/crewship.png","alt":"Crewship"},"title":"Harbour office","theme":{"style":"crewship","accent":"#D9571E"},"screens":[
{"id":"office","title":"Your office","blocks":[
 {"id":"cover","type":"hero","title":"Harbour office","subtitle":"A sample page for one client. The office, the studio and all amounts are made up.","image":{"file":"pictures/cover.jpg","alt":"The office from above: a crew room with six desks, a meeting room, a server room and a kitchen"}},
 {"id":"intro","type":"text","content":P("Everything about your new office is on this page: the design, the drawing, the offer and what we did each week. We add to it as the work goes on.","We have five short questions for you before we order the furniture. You find them under Questions, the last item in the bar at the top.")},
 {"id":"model","type":"model","title":"Walk around the office","file":"models/office.glb","image":{"file":"pictures/model.jpg","alt":"The 3D model of the office from the entrance side"},"description":"The same plan as the drawing, in 3D."},
 {"id":"rooms","type":"gallery","title":"How it will look","images":G(("desks","Six desks with blue chairs, a plant and an orange sofa","Crew room, 57 m²"),("meeting","An oval table with six chairs by the window","Meeting room, 21 m²"),("server","Two dark server racks behind a blue door","Server room, 10.5 m²"))}]},
{"id":"progress","title":"Progress","blocks":[
 {"id":"tasks","type":"tasks","title":"What is ahead of us","source":{"collection":"tasks","sort":"due","limit":50},"fields":{"title":"task","note":"note","due":"due"},"done":"tasks-done"},
 {"id":"stages","type":"gallery","title":"Stage by stage","images":G(("walls","The office with bare walls and a concrete floor","1. Walls"),("floors","The office with floors, windows and doors, still empty","2. Floors, windows and doors"))}]},
{"id":"documents","title":"Documents","blocks":[
 {"id":"plan","type":"drawing","file":"docs/harbour-office.dxf","title":"Floor plan","description":"14 by 8 metres, dimensions in metres"},
 {"id":"offer","type":"file","file":"docs/offer.pdf","title":"Price offer","description":"One page. A sample, all amounts are made up."}]},
{"id":"diary","title":"Diary","blocks":[
 {"id":"entries","type":"cards","title":"What we did","source":{"collection":"diary","sort":"-sent_at","limit":50},"photos":True,"fields":{"title":"what","date":"sent_at","text":"note"}},
 {"id":"new-entry","type":"form","title":"New entry","collection":"diary","submit":"Add to the diary","author":True,"fields":[F("what","What we did","text",required=True),F("note","Details","long_text")]}]},
{"id":"questions","title":"Questions","blocks":[
 {"id":"wishes","type":"form","title":"Before we order the furniture","answers":True,"submit":"Send answers","fields":[
  F("people","How many people will work here every day?","choice",required=True,options=["Up to 4","5 or 6","More than 6"]),
  F("calls","Do you need a quiet place for calls?","yes_no"),F("bikes","Will people come by bike?","yes_no"),
  F("colours","Which colours do you like, and which not?","long_text"),F("wishes","What else should we know?","long_text")]}]}]}
w("harbour-office/app.json",office); w("harbour-office/dashboard.json",{"schema_version":1,"collections":["tasks","tasks-done","diary"]})
w("harbour-office/rows/tasks.json",batch([(i,{"task":t,"note":n,"due":d}) for i,t,n,d in[
 ("walls","Build the inner walls","Three walls, 15 cm thick","2027-03-26"),("floors","Lay the floors","Oak in the crew room and the meeting room, tiles in the kitchen","2027-04-09"),
 ("doors","Hang the doors","Three inside, one at the entrance","2027-04-16"),("racks","Set up the server room","Two racks, cooling and a separate circuit","2027-04-30"),
 ("furniture","Bring the furniture","Six desks, the meeting table and the sofa","2027-05-14"),("keys","Hand over the keys","Walk through the office together","2027-05-21")]]))
w("harbour-office/rows/tasks-done.json",batch([(i,{"done":True}) for i in("walls","floors")]))
w("harbour-office/rows/diary.json",batch([(f"d0{k+1}",{"what":a,"note":b,"sent_at":c}) for k,(a,b,c) in enumerate([
 ("The inner walls stand","The meeting room and the server room have their final shape. We checked the door openings against the drawing.","2027-03-25T15:10:00Z"),
 ("Floors are down","The oak needs two days of rest before anybody walks on it.","2027-04-08T14:30:00Z")])]))
