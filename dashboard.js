"use strict";
const $ = id => document.getElementById(id);
const state = {repo:"",prs:1,runs:1,jobs:1};
const search = new URLSearchParams(location.search);
for (const key of ["prs","runs","jobs"]) state[key] = Math.max(1,Math.min(100000, Number.parseInt(search.get(key),10)||1));
state.repo=search.get("repo")||"";
let socket, retry, generation=0;
const size=25;
const el=(tag,text,cls)=>{const n=document.createElement(tag);if(text!==undefined)n.textContent=text;if(cls)n.className=cls;return n};
const date=value=>value?new Date(value).toLocaleString(undefined,{dateStyle:"medium",timeStyle:"short"}):"—";
function pill(status){
 const s=status||"unknown", l=s.toLowerCase();
 const kind=["ok","merged","done","live"].includes(l)?"good":["must_fix","repair","verify","conflict","pushed","waiting","draft","not reviewed","reconnecting"].includes(l)?"warn":["human_needed","investigate","dead","error"].includes(l)?"bad":["review","candidate ci","running","connecting…"].includes(l)?"active":"";
 return el("span",s.replaceAll("_"," "),"pill "+kind);
}
function prLink(repo,num,title){
 const a=el("a",title||"#"+num);
 // Host and path structure are fixed; encode all untrusted path segments.
 const parts=repo.split("/");
 if(parts.length===2&&Number.isInteger(num)&&num>0){a.href="https://github.com/"+parts.map(encodeURIComponent).join("/")+"/pull/"+num;a.target="_blank";a.rel="noopener noreferrer"}
 return a;
}
function empty(tbody,cols,message){const tr=el("tr"),td=el("td",message,"empty");td.colSpan=cols;tr.append(td);tbody.append(tr)}
function cell(label,value){
 const td=el("td",value);
 td.dataset.label=label;
 return td;
}
function prRows(id,rows,merged=false){
 const tbody=$(id);
 const focused=tbody.contains(document.activeElement)?document.activeElement.href:null;
 tbody.replaceChildren();
 if(!rows.length){empty(tbody,merged?4:5,merged?"No merges in the last seven days.":"No pull requests for this selection.");return}
 for(const p of rows){
  const tr=el("tr"),pr=el("td"),link=prLink(p.Repo,p.Num,p.Title);
  pr.append(link,el("span",p.Repo+" #"+p.Num,"sub"));
  const status=el("td");
  status.append(pill(p.Status));
  if(p.Hot&&!merged)status.append(el("span","Hotfix priority","sub hot"));
  const branch=el("td",p.Branch,"branch");
  branch.append(el("span"," → "),p.Target);
  tr.append(pr,status,branch);
  if(!merged)tr.append(cell("Repair rounds",String(p.Cycles)));
  tr.append(cell(merged?"Merged":"Updated",date(merged?p.MergedAt:p.Updated)));
  tbody.append(tr);
  if(focused===link.href)link.focus({preventScroll:true});
 }
}
function pager(type,count){
 const root=$(type+"-pager"),max=Math.max(1,Math.ceil(count/size));
 root.querySelector("span").textContent=state[type]+" / "+max;
 const [prev,next]=root.querySelectorAll("button"),focused=document.activeElement;
 prev.disabled=state[type]<=1;
 next.disabled=state[type]>=max;
 if(focused===prev&&prev.disabled&&!next.disabled)next.focus({preventScroll:true});
 if(focused===next&&next.disabled&&!prev.disabled)prev.focus({preventScroll:true});
 if(state[type]>max){state[type]=max;return true}return false;
}
function runRows(rows){
 const box=$("runs");
 const expanded=new Map([...box.querySelectorAll("details[open]")].map(n=>[n.dataset.id,n.querySelector("pre").scrollTop]));
 const focused=document.activeElement,run=focused?.closest("#runs details");
 box.replaceChildren();if(!rows.length){box.append(el("p","No runs recorded.","empty"));return}
 for(const r of rows){
  const art=el("article"),details=el("details"),sum=el("summary");
  details.dataset.id=String(r.ID);details.open=expanded.has(String(r.ID));
  sum.append(el("strong",r.Role+" · "),prLink(r.Repo,r.Num,r.Repo+" #"+r.Num),el("time",date(r.Created)));
  let result=r.Result;try{result=JSON.stringify(JSON.parse(result),null,2)}catch{}
  const output=el("pre",result||"No recorded output");
  output.tabIndex=0;
  details.append(sum,el("span","Run "+r.ID+" · "+r.Head.slice(0,12),"sub"),output);
  art.append(details);
  box.append(art);
  if(details.open)output.scrollTop=expanded.get(details.dataset.id);
  if(run?.dataset.id===details.dataset.id)details.querySelector(focused.tagName).focus({preventScroll:true});
 }
}
function jobRows(rows){
 const body=$("jobs");body.replaceChildren();if(!rows.length){empty(body,5,"No jobs recorded.");return}
 for(const j of rows){
  const tr=el("tr"),name=el("td"),s=el("td");
  name.append(el("strong",j.Kind+" #"+j.ID),el("span",j.Repo+" · "+(j.Num?"PR #"+j.Num:"repository"),"sub"));
  s.append(pill(j.State));
  tr.append(name,s,cell("Attempts",String(j.Tries)),cell("Due",date(j.Due)),cell("Error",j.Error||"—"));
  body.append(tr);
 }
}
function inventory(message,warning){
 const notice=$("inventory");
 if(notice.textContent!==message)notice.textContent=message;
 notice.classList.toggle("warning",warning);
}
function bytes(n){
 if(!Number.isSafeInteger(n)||n<0)return "—";
 const units=["B","KiB","MiB","GiB","TiB","PiB"];
 let i=0;
 while(n>=1024&&i<units.length-1){n/=1024;i++}
 return `${Number(n.toFixed(i>=3?2:1))} ${units[i]}`;
}
let lastSample,staleTimer;
function resources(r){
 const status=$("resource-status");
 const parts=[r?.AppBytes,r?.BrokerBytes,r?.WorkerBytes];
 const complete=parts.every(Number.isSafeInteger);
 $("memory").textContent=complete?bytes(parts.reduce((a,b)=>a+b)):"—";
 $("app-memory").textContent=bytes(parts[0]);
 $("broker-memory").textContent=bytes(parts[1]);
 $("worker-memory").textContent=bytes(parts[2]);
 $("running-workers").textContent=r?.RunningWorkers??"—";
 const sampled=r?.SampledAt;
 const time=sampled?new Date(sampled).toLocaleTimeString():"";
 const partial=!complete||r?.RunningWorkers==null;
 const show=stale=>{
  status.textContent=!sampled?(r?.Pending?"Loading…":"Unavailable"):
   (stale?"Stale · ":"")+(partial?"Partial · ":"")+time;
  status.classList.toggle("warning",stale||(!r?.Pending&&partial));
 };
 // A disconnected socket or repeated DB errors can leave the last frame up.
 if(lastSample!==sampled){
  clearTimeout(staleTimer);
  lastSample=sampled;
  if(sampled)staleTimer=setTimeout(()=>{staleTimer=null;show(true)},20000);
 }
 show(r?.Stale||(sampled&&!staleTimer));
}
function render(data){
 if(data.Error){inventory(data.Error,true);return}
 resources(data.Resources);
 const sel=$("repo"),options=["",...data.Repos.map(r=>r.Name)];
 if([...sel.options].map(o=>o.value).join("\n")!==options.join("\n")){
  sel.replaceChildren(...options.map(name=>{const o=el("option",name||"All repositories");o.value=name;return o}));
 }
 sel.value=state.repo;
 const repos=data.Repos.filter(r=>!state.repo||r.Name===state.repo);
 const problems=repos.filter(r=>r.Error||!r.Synced||Date.now()-new Date(r.Synced).getTime()>180000);
 if(problems.length){
  inventory("Inventory pending or stale: "+problems.map(r=>r.Name+(r.Error?" ("+r.Error+")":"")).join(", "),true);
 }else{
  inventory("GitHub inventory refreshed: "+repos.map(r=>r.Name+" · "+date(r.Synced)).join(" | "),false);
 }
 $("pr-count").textContent=data.PRCount;$("merged-count").textContent=data.Merged24h;
 $("activity-counts").textContent=`${data.RunCount} runs · ${data.JobCount} jobs`;
 const q=data.Queue;
 $("due").textContent=q.Due;
 $("backlog").textContent=`${q.Delayed} delayed · Oldest: ${date(q.OldestDue)}`;
 $("active").replaceChildren(String(q.Active),el("span",` / ${q.Workers}`));
 // Each segment represents one shared worker, filled by the selected scope.
 $("meter").replaceChildren(...Array.from({length:q.Workers},(_,i)=>el("span",undefined,i<q.Active?"occupied":"")));
 $("classes").textContent=`Review ${q.Reviews}/${q.ReviewWorkers} · Repair ${q.Repairs}/${q.RepairWorkers}`;
 prRows("prs",data.PRs);prRows("merged",data.Merged,true);runRows(data.Runs);jobRows(data.Jobs);
 const changed=[pager("prs",data.PRCount),pager("runs",data.RunCount),pager("jobs",data.JobCount)].some(Boolean);if(changed)connect();
}
function connection(text){const n=pill(text);n.id="connection";$("connection").replaceWith(n)}
function connect(){
 clearTimeout(retry);generation++;const current=generation;
 if(socket){socket.onclose=null;socket.close()}
 const query=new URLSearchParams(state);history.replaceState(null,"","/dashboard?"+query);
 connection("Connecting…");
 const protocol=location.protocol==="https:"?"wss:":"ws:";
 socket=new WebSocket(protocol+"//"+location.host+"/dashboard/ws?"+query);
 socket.onopen=()=>{if(current===generation){connection("Live")}};
 socket.onmessage=e=>{if(current!==generation)return;try{render(JSON.parse(e.data))}catch{connection("Error")}};
 socket.onclose=async()=>{
  if(current!==generation)return;connection("Reconnecting");
  // An expired session redirects to login instead of reconnecting forever.
  try{const resp=await fetch("/dashboard/data?"+query,{cache:"no-store"});if(current!==generation)return;if(resp.status===401){location.assign("/dashboard");return}if(resp.status===400){state.repo="";connect();return}if(resp.ok)render(await resp.json())}catch{}
  if(current===generation)retry=setTimeout(connect,3000);
 };
 socket.onerror=()=>{if(current===generation)connection("Reconnecting")};
}
$("repo").addEventListener("change",e=>{state.repo=e.target.value;state.prs=state.runs=state.jobs=1;connect()});
document.querySelectorAll("button[data-page]").forEach(b=>b.addEventListener("click",()=>{const type=b.dataset.page;state[type]=Math.max(1,state[type]+Number(b.dataset.delta));connect()}));
window.addEventListener("pagehide",()=>{generation++;clearTimeout(retry);if(socket)socket.close()});
connect();
