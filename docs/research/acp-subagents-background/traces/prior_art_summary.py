#!/usr/bin/env python3
"""prior_art_summary.py PREFIX: key facts of a prior_art_client.py run (PREFIX.in/.out/.files), times in seconds from the client's first message. Produces the RUN.summary.txt files."""
import json,sys,os
p=sys.argv[1]
rows=[]
for d,f in (('>',p+'.in'),('<',p+'.out')):
    for l in open(f):
        x=json.loads(l); rows.append((x['t'],d,x['msg']))
rows.sort(key=lambda r:r[0]); t0=rows[0][0]
prompt_ids=[m['id'] for t,d,m in rows if d=='>' and m.get('method')=='session/prompt']
resp={}
for t,d,m in rows:
    if d=='<' and m.get('id') in prompt_ids and ('result' in m or 'error' in m) and 'method' not in m:
        resp[m['id']]=(t-t0, m.get('result',{}).get('stopReason') if 'result' in m else 'error:'+json.dumps(m['error'])[:100])
for i in prompt_ids:
    st=[t-t0 for t,d,m in rows if d=='>' and m.get('id')==i and m.get('method')=='session/prompt'][0]
    print('prompt %s sent %.2f answered %s'%(i,st,resp.get(i)))
for t,d,m in rows:
    if d=='>' and m.get('method')=='session/cancel': print('cancel sent %.2f'%(t-t0))
last=max([v[0] for v in resp.values()] or [0])
after=[(t-t0,m) for t,d,m in rows if d=='<' and t-t0>last+0.001]
kinds={}
for t,m in after:
    k=m.get('method','resp')
    if k=='session/update': k+=':'+m['params']['update'].get('sessionUpdate')
    kinds[k]=kinds.get(k,0)+1
print('agent->client after last answer: %d %s'%(len(after),kinds))
for t,m in after:
    if m.get('method')!='session/update' or m['params']['update'].get('sessionUpdate') not in ('usage_update','available_commands_update','agent_message_chunk','agent_thought_chunk'):
        print('   %.2f %s'%(t,json.dumps(m)[:230]))
    elif m['params']['update'].get('sessionUpdate')=='agent_message_chunk':
        print('   %.2f msg %s'%(t,json.dumps(m['params']['update']['content'].get('text',''))[:120]))
fs=p+'.files'
if os.path.exists(fs):
    for l in open(fs):
        ts,n=l.split()
        if n not in('.','..','README.md','.git'): print('file %s mtime %.2f'%(n,float(ts)-t0))
