import sys
from PIL import Image, ImageFilter
W=sys.argv[1]
import numpy as np
def compose(name):
    im=Image.open(f"{W}/docs/assets/readme/banner-{name}.png").convert("RGB"); a=np.asarray(im).astype(float)
    # a clean column of sky and sea, taken where there is neither ship, text nor island
    col=a[:,430:560].mean(axis=1)
    base=np.repeat(col[:,None,:],1040,axis=1)
    # faint noise against banding
    ship=a[:,0:420]; isl=a[:,1040:1800].copy(); isl[:285,:70]=col[:285,None,:]
    def paste(dst,src,x,crop=None):
        d=np.abs(src-col[:,None,:]).max(axis=2); m=Image.fromarray((np.clip((d-5)/10,0,1)*255).astype('uint8')).filter(ImageFilter.MaxFilter(3)).filter(ImageFilter.GaussianBlur(.7))
        m=np.asarray(m).astype(float)[:,:,None]/255; w=min(src.shape[1],dst.shape[1]-x)
        dst[:,x:x+w]=dst[:,x:x+w]*(1-m[:,:w])+src[:,:w]*m[:,:w]
    paste(base,isl,300); paste(base,ship,0)
    out=Image.fromarray(base.astype('uint8')).crop((0,0,1030,450)).resize((2060,900),Image.LANCZOS)
    return out,im
for n in("day","dusk"):
    o,im=compose(n); o.save(f"art/hero-{n}.png"); im.crop((1055,0,1800,420)).save(f"art/island-{n}.png")
