#!/usr/bin/env python
"""digest.py: what changed in the tracker since the last digest (new issues, status changes, new comments), from the
snapshot sync.sh writes. Printed by the load monitor each round so the lead acts from the tracker, not from job
reports found by hand."""
import io,os,json,sys
sys.stdout.reconfigure(encoding='utf-8',errors='replace')
sys.path.insert(0,os.path.dirname(os.path.abspath(__file__))); import blconfig as C
here=C.DATA; cur=os.path.join(here,'snapshot','issues.json'); prevf=os.path.join(here,'digest-prev.json')
if not os.path.exists(cur): sys.exit(0)
now={i['id']:i for i in json.load(io.open(cur,encoding='utf-8'))}
prev=json.load(io.open(prevf,encoding='utf-8')) if os.path.exists(prevf) else None
out=[]
if prev is not None:
    for k,i in now.items():
        p=prev.get(k); t=i['title'][:70]
        if not p: out.append(f"NEW  {k} [{i['status']}] {t} (by {i.get('created_by','?')})"); p={'status':i['status'],'n':0}
        if p['status']!=i['status']: out.append(f"{p['status']} -> {i['status']}  {k} {t} ({i.get('assignee') or '-'})")
        for c in (i.get('comments') or [])[p['n']:]:
            out.append(f"NOTE {t[:28]} | {c.get('author')}: {' '.join((c.get('text') or '').split())[:230]}")
io.open(prevf,'w',encoding='utf-8').write(json.dumps({k:{'status':i['status'],'n':len(i.get('comments') or [])} for k,i in now.items()}))
if out: print(f"== TRACKER: {len(out)} change(s) since the last round"); [print(' ',l) for l in out[:40]]
