"""Presentations of the demo for lines of work: python3 kit_decks.py <showcase dir>. Numbers match the workbooks."""
import shutil
import tempfile
from pathlib import Path
from deck import *

PX = 9525  # the slide is 1280 × 720
INK, MUTE, SOFT, WHITE = "0C0C0D", "59544F", "F3F2F1", "FFFFFF"


class Slide:
    def __init__(s, image=None): s.image, s.out, s.n = image, "", 1
    def id(s): s.n += 1; return s.n
    def box(s, x, y, w, h): return tuple(int(v * PX) for v in (x, y, w, h))
    def text(s, x, y, w, h, *lines, ph=None, anchor="t"):
        """A line is (text, size[, colour[, bold]])."""
        i = s.id(); s.out += text(i, "Title" if ph else f"Text {i}", s.box(x, y, w, h), [(*l, INK, False)[:4] if len(l) == 2 else (*l, False)[:4] for l in lines], anchor, ph); return s
    def title(s, t, x=70, y=64, w=1140, size=38, h=60): return s.text(x, y, w, h, (t, size), ph="title")
    def card(s, x, y, w, h, color=SOFT, round=9000): i = s.id(); s.out += rect(i, f"Card {i}", s.box(x, y, w, h), color, round); return s
    def picture(s, alt, x, y, w, h): s.out += picture(s.id(), alt, s.box(x, y, w, h)); return s
    def note(s, t): return s.text(70, 664, 1140, 24, (t, 11, MUTE))
    def done(s): return s.image, s.out


SAMPLE = "Sample presentation from the Crewship demo. The companies and all numbers are made up."
ORANGE, TEAL, RED = "D9571E", "0F7F90", "B3380A"

pitch = [Slide("lamp").picture("A blue desk lamp", 520, 0, 760, 507).card(0, 507, 1280, 213, "FBE7DC", 0).card(0, 0, 520, 507, "FBE7DC", 0).text(70, 64, 400, 40, ("Harbour Goods", 16, INK, True)).title("Spring at home", y=538, size=54, h=80).text(70, 626, 1100, 40, ("A campaign for four things that make a room work", 20, MUTE))]
s = Slide().title("What the campaign should do").text(70, 130, 900, 60, ("Bring people to the shop who need one good thing, not a whole new flat.", 20, MUTE))
for i, (n, t) in enumerate((("149", "inquiries in the first month"), ("€ 5,200", "for all channels together"), ("4 weeks", "from the first ad to the review"))): s.card(70 + i * 390, 240, 360, 260, ("FBE7DC", "DCE9FD", "DDEFE8")[i]).text(100 + i * 390, 290, 310, 80, (n, 48)).text(100 + i * 390, 390, 300, 80, (t, 19, MUTE))
pitch.append(s.note("Numbers are from the workbook Campaign budget."))
pitch.append(Slide("cushion").picture("A violet linen cushion", 640, 110, 570, 380).title("The idea", y=110, w=520).text(70, 200, 520, 300, ("One product, one sentence, one price.", 28), ("Every ad shows a single thing on a calm background. The sentence says what it does for you, not how nice it is.", 19, MUTE)).text(640, 510, 570, 60, ("“A cushion you can wash.”", 22)))
s = Slide().title("Where we show it").text(70, 130, 1000, 40, ("Search brings most inquiries, social shows the products.", 20, MUTE))
for i, (n, plan, why) in enumerate((("Search", 2200, "People who already look for a lamp"), ("Social", 1500, "Short videos of one product"), ("Fairs", 1000, "One weekend, visitors try the lamp"), ("Newsletter", 500, "To customers who bought before"))):
    y = 215 + i * 105; s.text(70, y, 180, 40, (n, 22)).card(250, y + 2, 470, 32, SOFT, 50000).card(250, y + 2, 470 * plan // 2200, 32, ORANGE, 50000).text(745, y, 120, 40, (f"€ {plan:,}", 20)).text(880, y + 2, 340, 40, (why, 16, MUTE))
pitch.append(s.note("Plan for one month, € 5,200 in total."))
s = Slide().title("Four weeks")
for i, (a, b) in enumerate((("Week 1", "Texts and pictures. You approve every ad before it runs."), ("Week 2", "Search and newsletter start."), ("Week 3", "Social joins with the best two products."), ("Week 4", "Fair, then a review of what worked."))): s.card(70 + i * 291, 200, 267, 300, SOFT).text(94 + i * 291, 230, 220, 40, (a, 24, ORANGE)).text(94 + i * 291, 290, 220, 190, (b, 19))
pitch.append(s)
pitch.append(Slide("shelf").picture("An oak shelf with books and a plant", 640, 110, 570, 380).title("What we need from you", y=110, w=540).text(70, 200, 520, 340, ("Approve the plan and the budget.", 22), ("Send us the stock of the four products.", 22), ("Tell us who approves the ads.", 22), ("Then we start on Monday.", 22, ORANGE)).note(SAMPLE))

it = [Slide().card(0, 0, 1280, 720, "DAEEF0", 0).text(70, 64, 600, 40, ("IT for the management", 16, INK, True)).title("The quarter in ten minutes", y=300, size=54, h=80).text(70, 396, 1000, 50, ("What ran, what broke and what we ask you to decide", 22, MUTE))]
s = Slide().title("The services ran")
for i, (n, t) in enumerate((("99.96 %", "of the time all services were available"), ("1", "incident, no data lost"), ("€ 319.80", "a month for cloud services"))): s.card(70 + i * 390, 180, 360, 250, ("DDEFE8", "FBE7DC", "DCE9FD")[i]).text(100 + i * 390, 226, 310, 80, (n, 46)).text(100 + i * 390, 330, 300, 80, (t, 19, MUTE))
it.append(s.text(70, 480, 1100, 80, ("Riley, an agent, checks the services every night and writes down what it found. People decide what happens next.", 20, MUTE)).note("Details are in the App Service status."))
it.append(Slide().title("One incident: backup did not finish").card(70, 170, 550, 330, "FBE7DC").text(104, 200, 480, 280, ("What happened", 24), ("The backup disk was full at 3:05 AM. The night check noticed it one minute later.", 19, MUTE), ("The backup was one day behind its plan.", 19, MUTE)).card(660, 170, 550, 330, "DDEFE8").text(694, 200, 480, 280, ("What we changed", 24), ("The check warns at 80 % of the disk.", 19, MUTE), ("Old copies are listed every month and a person decides about them.", 19, MUTE)).note("The whole report is in the document Incident: backup did not finish."))
s = Slide().title("Where the money goes").text(70, 130, 900, 40, ("€ 319.80 a month, € 3,837.60 a year", 20, MUTE))
for i, (n, v) in enumerate((("Mailboxes", 100.8), ("Server for the web shop", 92), ("Server for accounting", 58), ("File storage", 42), ("Backup storage", 27))): y = 215 + i * 82; s.text(70, y, 300, 40, (n, 20)).card(380, y + 2, 660, 30, SOFT, 50000).card(380, y + 2, int(660 * v / 100.8), 30, TEAL, 50000).text(1070, y, 140, 40, (f"€ {v:.2f}", 20))
it.append(s.note("Numbers are from the workbook Cloud costs."))
it.append(Slide().title("What we ask you to decide").card(70, 170, 1140, 150, "DAEEF0").text(104, 200, 1070, 100, ("A larger backup disk", 26), ("One more terabyte for € 9.00 a month. It gives us space for about a year.", 19, MUTE)).card(70, 345, 1140, 150, SOFT).text(104, 375, 1070, 100, ("Who replaces Jana on holiday", 26), ("Somebody has to approve steps that delete data. An agent never does it alone.", 19, MUTE)).note(SAMPLE))

with tempfile.TemporaryDirectory() as folder:
    pictures = Path(folder)
    shutil.copy(showcase / "app/product-lamp/pictures/lamp.jpg", pictures)
    for f in (showcase / "source/pictures").glob("*.jpg"): shutil.copy(f, pictures)
    write(showcase / "file/campaign-pitch.pptx", [s.done() for s in pitch], "Spring at home: campaign pitch", pictures)
    write(showcase / "file/it-quarter.pptx", [s.done() for s in it], "The quarter in IT", pictures)
