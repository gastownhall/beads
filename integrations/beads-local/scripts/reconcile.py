#!/usr/bin/env python
"""Tracker <-> register.
  reconcile.py report          lists actions whose tracker status and register status disagree, and actions missing in one
  reconcile.py seed            creates a tracker issue for every register action that has none
  reconcile.py from-register   one-time: sets tracker status from the register (for the first day; afterwards sessions own it)
Paths come from the settings (BL_REGISTER, BL_TRACKER; config/README.md)."""
import io,os,re,sys,json,subprocess
sys.path.insert(0,os.path.dirname(os.path.abspath(__file__))); import blconfig as C
AK=re.escape(C.PREFIX)+r'\d+'
def bd(*a,actor='lead'):
    e=dict(os.environ,BEADS_ACTOR=actor)
    r=subprocess.run([C.BASH,C.BD,*a],capture_output=True,text=True,encoding='utf-8',env=e)
    return r.returncode,r.stdout,r.stderr
def register():
    out={}
    for l in io.open(C.REGISTER,encoding='utf-8').read().splitlines():
        if not re.match(r'^\| '+AK+' ',l): continue
        c=[x.strip() for x in l.strip().strip('|').split('|')]+['']*6
        out[c[0]]={'asked':c[1],'title':c[2],'status':c[3],'who':c[4],'target':c[5]}
    return out
def want(status):
    s=status.lower()
    if s.startswith('done') or s.startswith('dropped'): return 'closed'
    if s.startswith('waiting on owner'): return 'blocked'
    if s.startswith('not started') or s.startswith('not checked'): return 'open'
    return 'in_progress'
def issues():
    rc,o,e=bd('list','--all','--json','--limit','0')
    d=json.loads(o); m={}
    for i in sorted(d,key=lambda i:i.get('created_at',''),reverse=True):  # oldest wins: the action's own issue
        k=re.match('('+AK+'):',i['title'])
        if k: m[k.group(1)]=i
    return m
mode=sys.argv[1] if len(sys.argv)>1 else 'report'
R=register(); T=issues()
if mode=='seed':
    for a,r in R.items():
        if a in T: continue
        title=f"{a}: {r['title']}"; title=title if len(title)<=90 else title[:87]+'...'
        desc=f"{r['title']}\n\nWho (register): {r['who']}\nTarget (register): {r['target']}\nRegister status at seeding: {r['status']}\nThe owner's record is the action register; this tracker holds live status."
        labels=a+(',in-check' if r['status'].lower().startswith('in check') else '')+(',waiting-owner' if want(r['status'])=='blocked' else '')
        rc,o,e=bd('create','--title',title,'-d',desc,'-l',labels,'-t','task','--silent')
        iid=o.strip().splitlines()[-1] if o.strip() else ''
        w=want(r['status'])
        if rc==0 and iid and w not in('open','in_progress'):  # in_progress is set by a live job only (settle.py)
            if w=='closed': bd('close',iid,'--reason','register: '+r['status'])
            else: bd('update',iid,'-s',w)
        print(a,iid or ('FAILED '+e.strip()[:120]),w,flush=True)
elif mode=='from-register':
    for a,r in R.items():
        i=T.get(a)
        if not i or i['status']==want(r['status']): continue
        w=want(r['status'])
        rc,o,e=bd('close',i['id'],'--reason','register: '+r['status']) if w=='closed' else bd('update',i['id'],'-s',w)
        print(a,i['status'],'->',w,'ok' if rc==0 else 'FAILED '+(e or o).strip()[:120],flush=True)
else:
    n=0
    for a,r in sorted(R.items(),key=lambda x:int(x[0][len(C.PREFIX):])):
        i=T.get(a)
        if not i: print(f"{a}: not in the tracker (register: {r['status']})"); n+=1
        elif i['status']!=want(r['status']) and not (want(r['status'])=='in_progress' and i['status']=='open'):  # tracker in_progress = a live job (settle.py)
            print(f"{a}: tracker {i['status']} ({i.get('assignee') or '-'}) / register {r['status']}"); n+=1
    for a in T:
        if a not in R: print(f"{a}: in the tracker, not in the register"); n+=1
    rc,o,e=bd('list','--all','--json','--limit','0'); loose=[i for i in json.loads(o) if not re.match(AK+':',i['title']) and i['status']!='closed']
    for i in loose: print(f"NO ACTION YET: {i['id']} [{i['status']}] {i['title'][:90]} (filed by {i.get('created_by','?')}): give it an action number or fix and close it")
    print(f"{n} difference(s); {len(T)} issues, {len(R)} register actions; {len(loose)} open issue(s) filed by jobs with no action")
