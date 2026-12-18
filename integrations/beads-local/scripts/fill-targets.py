#!/usr/bin/env python
"""fill-targets.py FILE.json: writes the lead's "when" targets into the action register and adds missing "why" texts
to the page's sidecar (action-why.json in BL_DATA). One hand-run step after a planning round; the mapping is data and
lives in FILE.json, never in this script (example: examples/fixture/targets.json):
  {"targets": {"A3": "build 104: waits for the review"},          the register's "when" cell (6th) of that row
   "whys":    {"A3": "Without it every placement starts with a search."},
   "source":  "lead, written from the request and its notes"}
A row that is missing or has fewer than 7 cells is reported and left alone. An existing "why" is never overwritten."""
import io,json,os,sys
sys.path.insert(0,os.path.dirname(os.path.abspath(__file__))); import blconfig as C, stagerule
if len(sys.argv)<2: sys.exit(__doc__)
M=json.load(io.open(sys.argv[1],encoding='utf-8')); T=M.get('targets',{}); Y=M.get('whys',{})
p=C.REGISTER; s=io.open(p,encoding='utf-8').read(); miss=[]
for a,w in T.items():
    stagerule.check_register_cell(w, a + " target")
    i=s.find('| '+a+' |')
    if i<0: miss.append(a); continue
    j=s.find('\n',i); line=s[i:j]; cells=line.split(' | ')
    if len(cells)<7: miss.append(a+'(short)'); continue
    cells[5]=w; s=s[:i]+' | '.join(cells)+s[j:]
io.open(p,'w',encoding='utf-8',newline='').write(s); print('targets',len(T),'missed',miss)
p=os.path.join(C.DATA,'action-why.json'); d=json.load(io.open(p,encoding='utf-8')) if os.path.exists(p) else {}; n=0
for a,t in Y.items():
    e=d.setdefault(a,{})
    if not e.get('why'): e['why']=t; e['source']=M.get('source','lead'); n+=1
json.dump(d,io.open(p,'w',encoding='utf-8'),ensure_ascii=False,indent=1); print('whys added',n)
