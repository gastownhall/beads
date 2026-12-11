// shot.cjs PAGE_FOLDER PNG_FOLDER [ACTION] [FILTER_WORD]: screenshots every tab of the status page at 1920x1080 and 1280x800 and
// fails on sideways overflow, a wrapped header or tab bar, a network request or a page error. Needs Playwright with Chromium:
// BL_PLAYWRIGHT=<folder that holds node_modules/playwright>, or `playwright` resolvable from here.
// ACTION (default A3) must be an open action on the page; FILTER_WORD (default undo) a word in at least one action.
const {chromium}=require(process.env.BL_PLAYWRIGHT?process.env.BL_PLAYWRIGHT+'/node_modules/playwright':'playwright');
const ACT=process.argv[4]||'A3',WORD=process.argv[5]||'undo';
const path=require('path'),fs=require('fs');
const dir=process.argv[2],out=process.argv[3];
const url='file:///'+path.join(dir,'actions-map.html').split(path.sep).join('/');
const TABS=['actions','builds','machines','jobs','history','health'];
(async()=>{
 let b;try{b=await chromium.launch()}catch(e){console.log('LAUNCH FAILED',String(e).slice(0,300));process.exit(2)}
 let bad=0;const say=(ok,m)=>{if(!ok){bad++;console.log('FAIL',m)}};
 for(const [w,h] of [[1920,1080],[1280,800]]){
  const ctx=await b.newContext({viewport:{width:w,height:h}});const p=await ctx.newPage();
  const reqs=[],errs=[];p.on('request',r=>{if(!r.url().startsWith('file:'))reqs.push(r.url())});p.on('pageerror',e=>errs.push(String(e)));p.on('console',m=>{if(m.type()==='error')errs.push(m.text())});
  for(const t of TABS){
   await p.goto(url+'#'+t);await p.reload();await p.waitForTimeout(250);
   const r=await p.evaluate((t)=>{const vw=innerWidth,o=[];
    const sel=document.querySelector('[role=tab][aria-selected=true]').dataset.tab;
    const vis=[...document.querySelectorAll('section[role=tabpanel]')].filter(s=>!s.hidden).map(s=>s.id);
    const clipped=e=>{for(let a=e.parentElement;a&&a!==document.body;a=a.parentElement){const s=getComputedStyle(a);if(/auto|scroll|hidden/.test(s.overflowX))return true}return false};
    for(const e of document.querySelectorAll('header.top *, section:not([hidden]) *')){const r=e.getBoundingClientRect();if(!r.width||!r.height)continue;
     if((r.right>vw+1||r.left<-1)&&!clipped(e)&&!e.closest('svg'))o.push(e.tagName+'.'+e.className+' '+Math.round(r.right))}
    const tops=[...document.querySelectorAll('.tabs button')].map(x=>x.getBoundingClientRect().top);
    const rowsOk=[...document.querySelectorAll('.hrow')].map(x=>{const ts=[...x.children].map(c=>Math.round(c.getBoundingClientRect().bottom/12));return x.scrollWidth<=x.clientWidth+1&&x.getBoundingClientRect().height<40});
    const scr=[...document.querySelectorAll('section:not([hidden]) .scroll')].filter(s=>s.scrollWidth>s.clientWidth+1).length;
    return {sel,vis,o:o.slice(0,8),on:o.length,oneLine:new Set(tops.map(Math.round)).size===1,rowsOk,docW:document.documentElement.scrollWidth,bodyW:document.body.scrollWidth,vw,scr,hh:document.querySelector('header.top').offsetHeight,
      hdr:[...document.querySelectorAll('.hrow')].map(x=>x.scrollWidth+'/'+x.clientWidth)}},t);
   say(r.sel===t&&r.vis.length===1&&r.vis[0]==='tab-'+t,`${w} ${t}: tab after reload is ${r.sel} ${r.vis}`);
   say(r.on===0,`${w} ${t}: ${r.on} elements past the viewport: ${r.o.join(' | ')}`);
   say(r.oneLine,`${w} ${t}: tab bar wraps`);say(r.rowsOk.every(Boolean),`${w} ${t}: header row wraps or clips ${r.hdr}`);
   say(r.docW<=r.vw&&r.bodyW<=r.vw,`${w} ${t}: page wider than viewport doc ${r.docW} body ${r.bodyW}`);
   console.log(w,t,'ok; tables scrolling inside their card:',r.scr,'header',r.hh+'px',r.hdr.join(' '));
   await p.screenshot({path:path.join(out,`${t}-${w}x${h}.png`)});
  }
  // behaviour
  await p.goto(url);await p.waitForTimeout(150);
  say(await p.evaluate(()=>window.blTab)==='actions','default tab is not actions');
  say(await p.evaluate(()=>document.querySelectorAll('svg.links path').length)>0,'no curves drawn on the Actions tab');
  await p.focus('#t-actions');await p.keyboard.press('ArrowRight');say(p.url().endsWith('#builds'),'ArrowRight did not go to builds: '+p.url());
  await p.keyboard.press('ArrowLeft');await p.keyboard.press('ArrowLeft');say(p.url().endsWith('#health'),'ArrowLeft did not wrap to health: '+p.url());
  await p.goto(url+'#actions');await p.reload();
  const n0=await p.evaluate(()=>[...document.querySelectorAll('.arow')].filter(r=>!r.hidden).length);
  await p.click('.fchip[data-chip=none]');const n1=await p.evaluate(()=>[...document.querySelectorAll('.arow')].filter(r=>!r.hidden).length);
  await p.fill('#af',WORD);const n2=await p.evaluate(()=>[...document.querySelectorAll('.arow')].filter(r=>!r.hidden).length);
  const ft=await p.textContent('#filt');say(n1<n0&&n2<=n1,`filters: all ${n0}, chip ${n1}, chip+text ${n2}`);console.log(w,'filter:',n0,n1,n2,'|',ft);
  await p.screenshot({path:path.join(out,`actions-filtered-${w}x${h}.png`)});
  await p.fill('#af','');await p.click('.fchip[data-chip=none]');
  await p.click('.arow');await p.waitForTimeout(100);say(await p.evaluate(()=>document.getElementById('panel').classList.contains('open')),'click did not open the detail');
  await p.screenshot({path:path.join(out,`actions-detail-${w}x${h}.png`)});
  // drag starting inside panel and ending outside must NOT close the panel
  const pb=await p.locator('#panel').boundingBox();
  await p.mouse.move(pb.x+40,pb.y+80);await p.mouse.down();await p.mouse.move(Math.max(10,pb.x-60),pb.y+80);await p.mouse.up();await p.waitForTimeout(80);
  say(await p.evaluate(()=>document.getElementById('panel').classList.contains('open')),'drag from inside panel to outside closed the panel');
  // clicking another action row switches to that action instead of closing
  const rows2=await p.evaluate(()=>[...document.querySelectorAll('.lm[data-mode=open] .arow')].filter(r=>!r.hidden).slice(0,2).map(r=>r.dataset.id));
  if(rows2.length>=2){await p.click(`.lm[data-mode=open] .arow[data-id="${rows2[1]}"]`);await p.waitForTimeout(80);
   say(await p.evaluate(id=>document.getElementById('panel').classList.contains('open')&&document.getElementById('dp-title').textContent.includes(id),rows2[1]),'click on second row did not switch panel to '+rows2[1]);}
  // clicking outside the panel closes it (click neutral space below the sticky header)
  await p.mouse.click(Math.max(10,pb.x-40),Math.min(h-20,Math.max(200,pb.y+200)));await p.waitForTimeout(80);
  say(await p.evaluate(()=>!document.getElementById('panel').classList.contains('open')),'click outside did not close the panel');
  say(p.url().endsWith('#actions'),'click-outside close did not restore the tab hash: '+p.url());
  await p.click('.arow');await p.waitForTimeout(80);
  await p.keyboard.press('Escape');say(p.url().endsWith('#actions'),'closing the detail did not restore the tab hash: '+p.url());
  await p.goto(url+'#'+ACT);await p.reload();await p.waitForTimeout(100);say(await p.evaluate(()=>document.getElementById('panel').classList.contains('open')&&document.getElementById('dp-title').textContent.includes(location.hash.slice(1))),'#'+ACT+' did not open its detail');
  await p.goto(url+'#questions');await p.reload();say(await p.evaluate(()=>window.blTab)==='actions','#questions did not open Actions');
  await p.goto(url+'#health');await p.reload();await p.evaluate(()=>window.scrollTo(0,600));await p.waitForTimeout(100);
  const sc=await p.evaluate(()=>({y:scrollY,top:document.querySelector('header.top').getBoundingClientRect().top}));
  if(sc.y>0)say(sc.top===0,'header does not stay at the top while the page scrolls: '+JSON.stringify(sc));
  await p.reload();await p.waitForTimeout(200);const y2=await p.evaluate(()=>scrollY);if(sc.y>0)say(y2>0,'reload threw the reader back to the top');
  console.log(w,'scrolled',sc.y,'header top',sc.top,'after reload',y2);
  await p.goto('file:///'+path.join(dir,'dashboard.html').split(path.sep).join('/'));await p.waitForTimeout(400);say(p.url().endsWith('actions-map.html#machines')&&await p.evaluate(()=>window.blTab)==='machines','dashboard.html did not land on #machines: '+p.url());
  say(reqs.length===0,`${w}: network requests: ${reqs.slice(0,3)}`);say(errs.length===0,`${w}: page errors: ${errs.slice(0,3)}`);
  await ctx.close();
 }
 await b.close();console.log(bad?`${bad} FAILURES`:'ALL CHECKS PASSED');process.exit(bad?1:0)})();
