#!/usr/bin/env python
"""apply.py MACHINE: applies the tracker requests fetched into inbox/MACHINE/ (written there by sync.sh) through the
real tracker, as the job that asked, and writes the snapshot the other machines read.
Only the listed command shapes are accepted; arguments go to the tracker as a list, never through a shell."""
import io,os,re,sys,json,glob,subprocess,datetime
sys.path.insert(0,os.path.dirname(os.path.abspath(__file__))); import blconfig as C
here=C.DATA; BASH=C.BASH; AK=re.escape(C.PREFIX)+r'\d+'   # an action key, e.g. A123
def bd(*a,actor='lead'):
    r=subprocess.run([BASH,C.BD,*a],capture_output=True,text=True,encoding='utf-8',env=dict(os.environ,BEADS_ACTOR=actor))
    return r.returncode,r.stdout,r.stderr
def all_issues():
    rc,o,e=bd('list','--all','--json','--limit','0'); return json.loads(o)
sys.stdout.reconfigure(encoding='utf-8',errors='replace')
machines=sys.argv[1:]
donef=os.path.join(here,'applied.txt'); done=set(io.open(donef,encoding='utf-8').read().split()) if os.path.exists(donef) else set()
triesf=os.path.join(here,'tries.json'); tries=json.load(io.open(triesf,encoding='utf-8')) if os.path.exists(triesf) else {}
issues=all_issues(); allres={}
def rid(k):
    if any(i['id']==k for i in issues): return k
    # an action may have several issues (its own, plus findings filed under it): its own is the oldest
    # (otherwise two issues with one action number make every request for that action wait for ever)
    m=sorted((i for i in issues if re.match('^'+AK+'$',k or '') and i['title'].startswith(k+':')),key=lambda i:i.get('created_at',''))
    return m[0]['id'] if m else None
for machine in machines:
  inbox=os.path.join(here,'inbox',machine); os.makedirs(inbox,exist_ok=True); res=allres[machine]=[]
  for f in sorted(glob.glob(os.path.join(inbox,'*.json'))):
      key=machine+'/'+os.path.basename(f)
      if key in done: continue
      try:
          q=json.load(io.open(f,encoding='utf-8')); a=[str(x) for x in q['args']]; actor=re.sub(r'[^\w./@-]','_',str(q['actor']))[:60] or machine
      except Exception as x:
          res.append(f"{key} REFUSED unreadable request: {x}"); done.add(key); continue
      v=a[0] if a else ''; cmd=None; i=rid(a[2] if v=='comments' and len(a)>2 else (a[1] if len(a)>1 else ''))
      if v=='update' and i and a[2:]==['--claim']: cmd=['update',i,'--claim']
      elif v=='update' and i and len(a)==4 and a[2]=='-a': cmd=['update',i,'-a',a[3]]
      elif v=='comments' and i and len(a)==4 and a[1]=='add': cmd=['comments','add',i,a[3]]
      elif v=='close' and i and len(a)==4 and a[2]=='--reason': cmd=['close',i,'--reason',a[3]]
      elif v=='create' and '--title' in a and all(x in('--title','-d','-l','-t') for x in a[1::2]) and len(a)%2==1:
          cmd=['create']+a[1:]+['--silent']
          if '-l' in cmd: cmd[cmd.index('-l')+1]+=',from-'+machine
          else: cmd+=['-l','from-'+machine]
      if not cmd:
          try: old=(datetime.datetime.now(datetime.timezone.utc)-datetime.datetime.fromisoformat(q['time'].replace('Z','+00:00'))).total_seconds()>2*86400
          except Exception: old=True
          target=a[2] if v=='comments' and len(a)>2 else (a[1] if len(a)>1 else '')
          if not i and re.match('^'+AK+'$',target) and not old: res.append(f"{key} WAITING by {actor}: {target} is not in the tracker yet (enter it in the register; retried each round for 2 days)"); continue
          res.append(f"{key} REFUSED by {actor}: {' '.join(a)[:200]} (unknown issue or command shape)"); done.add(key); continue
      rc,o,e=bd(*cmd,actor=actor)
      if rc!=0 and cmd[1:]==[i,'--claim']:   # held by another job: say so on the issue instead of retrying for ever
          rc,o,e=bd('comments','add',i,f"{actor} started work on this too (the issue is held by another job)",actor=actor)
      res.append(f"{key} {'OK' if rc==0 else 'FAILED'} by {actor}: {' '.join(cmd)[:200]} {(o or e).strip().splitlines()[-1][:160] if (o or e).strip() else ''}")
      if rc==0: done.add(key)
      else:
          tries[key]=tries.get(key,0)+1
          if tries[key]>=3: done.add(key); res.append(f"{key} GAVE UP after 3 rounds by {actor}: {' '.join(cmd)[:160]}")
io.open(donef,'w',encoding='utf-8').write('\n'.join(sorted(done))+'\n')
io.open(triesf,'w',encoding='utf-8').write(json.dumps(tries))
stamp=datetime.datetime.now().strftime('%Y-%m-%d %H:%M:%S')
for machine,res in allres.items():
    if res: io.open(os.path.join(here,'results-'+machine+'.log'),'a',encoding='utf-8').write(''.join(f"{stamp} {r}\n" for r in res))
res=[r for v in allres.values() for r in v]; machine='+'.join(machines)
snap=os.path.join(here,'snapshot'); os.makedirs(snap,exist_ok=True)
issues=all_issues() if res else issues
# comments ride along (the list export only counts them): fetched again only for an issue that changed
cf=os.path.join(here,'comments-cache.json'); cache=json.load(io.open(cf,encoding='utf-8')) if os.path.exists(cf) else {}
for i in issues:
    if not i.get('comment_count'): continue
    c=cache.get(i['id'])
    if not c or c['at']!=i.get('updated_at') or c['n']!=i['comment_count']:
        rc,o,e=bd('comments',i['id'],'--json')
        if rc==0 and o.strip().startswith('['): c=cache[i['id']]={'at':i.get('updated_at'),'n':i['comment_count'],'comments':[{k:x.get(k) for k in('author','text','created_at')} for x in json.loads(o)]}
    if c: i['comments']=c['comments']
io.open(cf,'w',encoding='utf-8').write(json.dumps(cache,ensure_ascii=False))
rc,o,e=bd('ready','--json','--limit','0')
if rc!=0 or not o.strip().startswith('['): rc,o,e=bd('ready','--json')
if rc!=0 or not o.strip().startswith('['): print('tracker link FAILED: ready list could not be read: '+(e or o).strip()[:200])
io.open(os.path.join(snap,'issues.json'),'w',encoding='utf-8').write(json.dumps(issues,ensure_ascii=False))
io.open(os.path.join(snap,'ready.json'),'w',encoding='utf-8').write(o if rc==0 and o.strip().startswith('[') else '[]')
for r in res: print(r)
try: nr=len(json.loads(io.open(os.path.join(snap,'ready.json'),encoding='utf-8').read()))
except Exception: nr='?'
print(f"tracker link {machine}: {len(res)} request(s), {sum(' OK ' in r for r in res)} applied, {sum(' WAITING ' in r for r in res)} waiting; snapshot {len(issues)} issues, {nr} ready")
