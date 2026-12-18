#!/usr/bin/env python
"""settle.py [--dry]: in the tracker, "in progress" means a job is working on it NOW.
Run by sync.sh every round, before stage.py. One rule decides "in progress": stagerule.holder() (a live job in
running.tsv covering the action or holding the issue; a hand claim by a session, not a job, updated in the last
BL_CLAIM_GRACE_H hours; an ended job holds nothing). stage.py applies it to every open action's OWN issue (status,
assignee, stage label); this script applies it to every OTHER in_progress issue (findings filed under an action, issues
with no action number, own issues of actions the register has done): no holder -> back to open, assignee cleared,
label `worked-on` kept so the history is not lost, one comment saying who held it. Setting in progress is stage.py's job.
The owner's record of an action's status stays the action register."""
import io,os,re,sys,json,subprocess,datetime
sys.path.insert(0,os.path.dirname(os.path.abspath(__file__))); import blconfig as C
import stagerule as R
here=C.DATA; BASH=C.BASH; dry='--dry' in sys.argv
def bd(*a,actor='tracker-sync'):
    r=subprocess.run([BASH,C.BD,*a],capture_output=True,text=True,encoding='utf-8',env=dict(os.environ,BEADS_ACTOR=actor)); return r.returncode,(r.stdout or r.stderr).strip()
sys.stdout.reconfigure(encoding='utf-8',errors='replace')
rt=os.path.join(here,'running.tsv'); now=datetime.datetime.now()
if not os.path.exists(rt) or (now-datetime.datetime.fromtimestamp(os.path.getmtime(rt))).total_seconds()>900:
    print('settle: the list of running jobs is older than 15 min; nothing changed (cannot tell what is live)'); sys.exit(0)
rc,o=bd('list','--all','--json','--limit','0'); issues=json.loads(o)
jobs=R.parse_jobs(); _,actions,_,_,_=R.parse_register(); own=R.own_issues(issues)
managed={own[a['id']]['id'] for a in actions if not R.finished(a['status']) and a['id'] in own}   # stage.py's
back=0
for i in issues:
    if i['status']!='in_progress' or i['id'] in managed: continue
    name,_=R.holder(i,jobs,R.utcnow())
    if name: continue
    back+=1
    if dry: print('would reopen',i['id'],R.action_of(i),i.get('assignee') or '-'); continue
    if i.get('assignee'): bd('comments','add',i['id'],f"tracker sync: no live job; back to open (was held by {i['assignee']})")
    rc,o=bd('update',i['id'],'-s','open','-a','','--add-label','worked-on','--force')
    if rc!=0: print('settle FAILED',i['id'],o[:160])
live=sum(1 for j in jobs if j['running'])
print(f"settle{' (dry)' if dry else ''}: {live} live job(s); {back} issue(s) back to open (own issues of open actions: stage.py)")
