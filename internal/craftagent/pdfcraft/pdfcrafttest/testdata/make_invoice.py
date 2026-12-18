"""Write a small two-page invoice PDF (classic xref) with a payment-terms section ("splatnost")."""
import sys
lines1 = ["Faktura 2026-0042", "Dodavatel: Unify Lab s.r.o.", "Odberatel: Example a.s.", "",
          "Predmet: konzultace a vyvoj, prosinec 2026", "Celkem k uhrade: 48 400 Kc"]
lines2 = ["Platebni podminky", "Splatnost faktury je 14 dni od data vystaveni.",
          "Datum splatnosti: 31. 12. 2026", "Pri prodleni se uctuje urok 0,05 % denne.", "",
          "Reklamace do 30 dni od doruceni."]
def content(lines):
    out = ["BT /F1 12 Tf 50 780 Td 16 TL"]
    for l in lines:
        out.append("(%s) Tj T*" % l.replace("\\", "\\\\").replace("(", "\\(").replace(")", "\\)"))
    out.append("ET")
    return "\n".join(out).encode()
objs = []
objs.append(b"<< /Type /Catalog /Pages 2 0 R >>")
objs.append(b"<< /Type /Pages /Kids [3 0 R 4 0 R] /Count 2 >>")
objs.append(b"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 595 842] /Resources << /Font << /F1 7 0 R >> >> /Contents 5 0 R >>")
objs.append(b"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 595 842] /Resources << /Font << /F1 7 0 R >> >> /Contents 6 0 R >>")
for c in (content(lines1), content(lines2)):
    objs.append(b"<< /Length %d >>\nstream\n" % len(c) + c + b"\nendstream")
objs.append(b"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>")
buf = bytearray(b"%PDF-1.7\n%\xe2\xe3\xcf\xd3\n")
offs = []
for i, o in enumerate(objs, 1):
    offs.append(len(buf)); buf += b"%d 0 obj\n" % i + o + b"\nendobj\n"
x = len(buf)
buf += b"xref\n0 %d\n0000000000 65535 f \n" % (len(objs) + 1)
for o in offs: buf += b"%010d 00000 n \n" % o
buf += b"trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n" % (len(objs) + 1, x)
open(sys.argv[1], "wb").write(buf)
