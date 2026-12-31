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
 const kind=["ok","merged","done","live"].includes(l)?"good":["must_fix","repair","verify","conflict","pushed","waiting","draft","not reviewed"].includes(l)?"warn":["human_needed","investigate","dead","error"].includes(l)?"bad":["review","candidate ci","running","connecting…"].includes(l)?"active":"";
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
function prRows(id,rows,merged=false){
 const tbody=$(id);tbody.replaceChildren();
 if(!rows.length){empty(tbody,merged?4:5,merged?"No merges in the last seven days.":"No pull requests for this selection.");return}
 for(const p of rows){
  const tr=el("tr"),pr=el("td");pr.append(prLink(p.Repo,p.Num,p.Title),el("span",p.Repo+" #"+p.Num,"sub"));
  const status=el("td");status.append(pill(p.Status));if(p.Hot&&!merged)status.append(el("span","Hotfix priority","sub"));
  tr.append(pr,status,el("td",p.Branch+" → "+p.Target));if(!merged)tr.append(el("td",String(p.Cycles)));tr.append(el("td",date(merged?p.MergedAt:p.Updated)));tbody.append(tr)
 }
}
function pager(type,count){
 const root=$(type+"-pager"),max=Math.max(1,Math.ceil(count/size));
 root.querySelector("span").textContent=state[type]+" / "+max;
 const buttons=root.querySelectorAll("button");buttons[0].disabled=state[type]<=1;buttons[1].disabled=state[type]>=max;
 if(state[type]>max){state[type]=max;return true}return false;
}
function runRows(rows){
 const box=$("runs"),expanded=new Set([...box.querySelectorAll("details[open]")].map(n=>n.dataset.id));
 box.replaceChildren();if(!rows.length){box.append(el("p","No runs recorded.","empty"));return}
 for(const r of rows){
  const art=el("article"),details=el("details"),sum=el("summary");
  details.dataset.id=String(r.ID);details.open=expanded.has(String(r.ID));
  sum.append(el("strong",r.Role+" · "),prLink(r.Repo,r.Num,r.Repo+" #"+r.Num),el("time",date(r.Created)));
  let result=r.Result;try{result=JSON.stringify(JSON.parse(result),null,2)}catch{}
  details.append(sum,el("span","Run "+r.ID+" · "+r.Head.slice(0,12),"sub"),el("pre",result||"No recorded output"));art.append(details);box.append(art)
 }
}
function jobRows(rows){
 const body=$("jobs");body.replaceChildren();if(!rows.length){empty(body,5,"No jobs recorded.");return}
 for(const j of rows){const tr=el("tr"),name=el("td");name.append(el("strong",j.Kind+" #"+j.ID),el("span",j.Repo+" · "+(j.Num?"PR #"+j.Num:"repository"),"sub"));const s=el("td");s.append(pill(j.State));tr.append(name,s,el("td",String(j.Tries)),el("td",date(j.Due)),el("td",j.Error||"—"));body.append(tr)}
}
function render(data){
 if(data.Error){$("inventory").textContent=data.Error;$("inventory").className="notice warning";return}
 const sel=$("repo"),options=["",...data.Repos.map(r=>r.Name)];
 if([...sel.options].map(o=>o.value).join("\n")!==options.join("\n")){
  sel.replaceChildren(...options.map(name=>{const o=el("option",name||"All repositories");o.value=name;return o}));
 }
 sel.value=state.repo;
 const repos=data.Repos.filter(r=>!state.repo||r.Name===state.repo);
 const problems=repos.filter(r=>r.Error||!r.Synced||Date.now()-new Date(r.Synced).getTime()>180000);
 $("inventory").textContent=problems.length?"Inventory pending or stale: "+problems.map(r=>r.Name+(r.Error?" ("+r.Error+")":"")).join(", "):"GitHub inventory refreshed: "+repos.map(r=>r.Name+" · "+date(r.Synced)).join(" | ");
 $("inventory").className="notice"+(problems.length?" warning":"");
 $("pr-count").textContent=data.PRCount;$("merged-count").textContent=data.Merged24h;
 $("activity-counts").textContent=`History: ${data.RunCount} runs · ${data.JobCount} jobs`;
 const q=data.Queue;
 $("due").textContent=q.Due;$("backlog").textContent=`${q.Delayed} delayed · Oldest due: ${date(q.OldestDue)}`;
 $("active").textContent=`${q.Active} / ${q.Workers}`;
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
