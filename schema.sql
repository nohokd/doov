create table if not exists repos(name text primary key);
create table if not exists deliveries(id text primary key, received timestamptz default now());
create table if not exists prs(
 repo text references repos, num int, snapshot jsonb not null, status text not null,
 cycles int not null default 0, ticket bigserial, hot boolean default false,
 solo boolean default false, skip_gate text default '', check_id bigint default 0, expected text default '',
 primary key(repo,num)
);
create table if not exists jobs(
 id bigserial primary key,repo text references repos,num int not null,kind text not null,
 payload jsonb not null, key text not null, state text default 'waiting',
 due timestamptz default now(),lease timestamptz,tries int default 0, error text
);
alter table prs add column if not exists generation bigint not null default 0;
create unique index if not exists work_key on jobs(repo,key) where state in ('waiting','running');
-- Old running claims have no start time. Keep them exclusive until recovered.
alter table jobs add column if not exists started_at timestamptz;
create unique index if not exists one_pr_worker on jobs(repo,num) where state='running';
-- A push is only allowed to a branch in the job's own repository.
create unique index if not exists one_branch_writer on jobs(repo,(payload #>> '{Snapshot,Branch}'))
 where state='running' and kind in ('repair','conflict');
drop index if exists one_worker;
create index if not exists pending on jobs(due,id) where state='waiting';
create unique index if not exists pending_candidate_write on jobs(repo)
 where kind in ('create','advance') and state<>'done';
create unique index if not exists pending_pr_write on jobs(repo,num)
 where kind in ('push','pending') and state<>'done';
create table if not exists runs(
 id bigserial primary key,repo text,num int,head text,base text,role text,result jsonb,created timestamptz default now()
);
create table if not exists findings(
 repo text,num int,id text, evidence jsonb, attempts int default 0, active boolean default true,
 primary key(repo,num,id)
);
create table if not exists responses(
 run bigint references runs,id text, evidence jsonb,commit_sha text, primary key(run,id)
);
create table if not exists candidates(
 id bigserial primary key,repo text,target text,base text,sha text,branch text,members jsonb,
 state text default 'building',created timestamptz default now()
);
create unique index if not exists one_candidate on candidates(repo,target) where state in ('building','testing');



-- Read-only dashboard inventory; these tables never authorize a merge.
create table if not exists dashboard_prs(
 repo text not null,num int not null,title text not null,github_state text not null,
 draft boolean not null,head text not null,base text not null,target text not null,
 branch text not null,updated timestamptz not null,merged_at timestamptz,
 primary key(repo,num)
);
create index if not exists dashboard_recent_merge on dashboard_prs(repo,merged_at desc) where merged_at is not null;
create table if not exists dashboard_sync(repo text primary key,synced timestamptz,error text not null default '');
