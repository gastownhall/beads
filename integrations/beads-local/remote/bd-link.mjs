#!/usr/bin/env node
// Beads Local tracker link for a machine that has no tracker of its own (a second PC, a job server).
// Reads come from the snapshot the lead's PC pushes; writes are queued in outbox/ and applied there at its next sync round.
// Same command words as the real tracker:
//   bd ready | bd list [--label A127] [--status in_progress] | bd show <id|A127>
//   bd update <id|A127> --claim | bd comments add <id|A127> "text" | bd close <id|A127> --reason "branch b sha s; proof green"
//   bd create --title "..." -d "..." [-l label,label]     (a problem found on the way; the lead files it under an action)
// Set BEADS_ACTOR=<job or branch name> first. Add --json to a read for the raw records.
import fs from 'node:fs'; import path from 'node:path'; import {fileURLToPath} from 'node:url'
const root=path.dirname(fileURLToPath(import.meta.url)), snap=path.join(root,'snapshot'), outbox=path.join(root,'outbox')
const a=process.argv.slice(2), json=a.includes('--json'), args=a.filter(x=>x!=='--json')
const actor=process.env.BEADS_ACTOR||''
const load=n=>{try{return JSON.parse(fs.readFileSync(path.join(snap,n),'utf8'))}catch{console.error(`bd: no snapshot yet (${n}); the lead's PC pushes it every sync round`);process.exit(3)}}
const age=()=>{try{const m=Math.round((Date.now()-fs.statSync(path.join(snap,'issues.json')).mtimeMs)/60000);return `snapshot ${m} min old`}catch{return 'no snapshot'}}
const opt=n=>{const i=args.indexOf(n);return i<0?undefined:args[i+1]}
const line=i=>`${i.id}  ${String(i.status).padEnd(11)} ${(i.assignee||'-').padEnd(22)} ${i.title}`
const find=k=>{const all=load('issues.json');return all.find(i=>i.id===k)||all.find(i=>new RegExp(`^${k}:`).test(i.title))}
const show=(list)=>{if(json)console.log(JSON.stringify(list,null,1));else{list.forEach(i=>console.log(line(i)));console.error(`(${list.length} issue(s); ${age()})`)}}
const queue=()=>{
  if(!actor){console.error('bd: set BEADS_ACTOR=<job or branch name> first');process.exit(2)}
  fs.mkdirSync(outbox,{recursive:true})
  const name=`${new Date().toISOString().replace(/[:.]/g,'-')}-${process.pid}.json`
  fs.writeFileSync(path.join(outbox,name+'.tmp'),JSON.stringify({actor,time:new Date().toISOString(),args}))
  fs.renameSync(path.join(outbox,name+'.tmp'),path.join(outbox,name))
  console.log(`queued: ${args.join(' ')}  (as ${actor}; the lead's PC applies it at its next sync round; results in ${path.join(root,'results.log')})`)
}
const v=args[0]
if(v==='ready')show(load('ready.json'))
else if(v==='list'){let l=load('issues.json');const lb=opt('--label')||opt('-l'),st=opt('--status')||opt('-s')
  if(lb)l=l.filter(i=>(i.labels||[]).includes(lb)||new RegExp(`^${lb}:`).test(i.title));if(st)l=l.filter(i=>i.status===st);else if(!args.includes('--all'))l=l.filter(i=>i.status!=='closed');show(l)}
else if(v==='show'){const i=find(args[1]);if(!i){console.error(`bd: ${args[1]} not in the snapshot (${age()})`);process.exit(1)}
  if(json)console.log(JSON.stringify(i,null,1));else{console.log(line(i));console.log(i.description||'');for(const c of i.comments||[])console.log(`  [${c.author||''} ${c.created_at||''}] ${c.text||''}`);console.error(`(${age()})`)}}
else if((v==='update'&&(args.includes('--claim')||opt('-a')))||(v==='comments'&&args[1]==='add'&&args[3])||(v==='close'&&opt('--reason'))||(v==='create'&&opt('--title')))queue()
else{console.error(fs.readFileSync(fileURLToPath(import.meta.url),'utf8').split('\n').slice(1,9).join('\n').replace(/^\/\/ ?/gm,''));process.exit(2)}
