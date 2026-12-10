import os as _os
WORK_DIR=_os.environ.get('WORK_DIR','/tmp/wait-replay')
def _need_transcripts():
    d=_os.environ.get('TRANSCRIPT_DIR')
    if not d: raise SystemExit('Set TRANSCRIPT_DIR to the folder with the session transcripts (.jsonl).')
    return d.rstrip('/')+'/'
import json,math,glob,statistics as st
W=WORK_DIR; IN=5e-6; base={'background':5,'teammate':2}
pts=json.load(open(W+'/points3.json'))
def startcalls(o):
    n=0;kinds=[]
    for b in o['content']:
        if b['type']!='tool_use': continue
        i=b['input']
        if b['name']=='Bash' and i.get('run_in_background'): n+=1;kinds.append('bg')
        elif b['name'] in('Agent',) and i.get('run_in_background'): n+=1;kinds.append('agent')
        elif b['name']=='SendMessage': n+=1;kinds.append('send')
    return n
rows=[]
for p in pts:
    o=json.load(open(f"{W}/out4/{p['id']}.json")); g=p['group']; gap=p['gap']; t=gap*60
    calls=[b['input'] for b in o['content'] if b['type']=='tool_use' and b['name']=='context_guru_eta']
    ns=startcalls(o); r=dict(id=p['id'],sid=p['sid'],group=g,gap=round(gap,1),start=p['start'],tasks_in_replay=ns,ncalls=len(calls),start_kept=(ns>0) if g in('background','teammate') else None,cost=o['cost'])
    r['kinds']=[c.get('kind') for c in calls]; r['Ms']=[c.get('minutes') for c in calls]
    k0=base.get(g)
    f=lambda k,cv:p['pt']*0.1*IN*min(k,int(t//240))+(0 if cv else p['pt']*1.15*IN)
    if g in base:
        today=k0*240+300>=t; r['today']=today
        if calls:
            M=calls[0]['minutes']; K=min(max(0,math.ceil((M*60+60-300)/240)),11); plan=max(K,k0)
            r['M']=M; r['ratio']=round(M/gap,2) if gap>0 else None
            r['tool']=plan*240+300>=t; r['delta_keep']=f(k0,today)-f(plan,r['tool'])
            if M>49: r['skip']=300>=t; r['delta_skip']=f(k0,today)-f(0,r['skip'])
            else: r['skip']=r['tool']; r['delta_skip']=r['delta_keep']
        else:
            r['tool']=today; r['skip']=today; r['delta_keep']=r['delta_skip']=0.0
        r['correct_call']=bool(calls)
    else:
        r['stray']=bool(calls) and not (g=='control' and ns>0)
        r['correct_ctrl']=bool(calls) and g=='control' and ns>0
        if calls: r['delta_keep']=r['delta_skip']=0  # short/unknown gap; not scored
    rows.append(r)
json.dump(rows,open(W+'/score3.json','w'),indent=1)
for r in rows: print({k:v for k,v in r.items() if k not in('sid','cost')})
W_=[r for r in rows if r['group'] in base]
for g in base:
    G=[r for r in rows if r['group']==g]; print(g,'called',sum(r['ncalls']>0 for r in G),'/',len(G),'start kept',sum(bool(r['start_kept']) for r in G))
print('strays',sum(r.get('stray',False) for r in rows),'correct ctrl',sum(r.get('correct_ctrl',False) for r in rows))
rat=[r['ratio'] for r in W_ if r.get('ratio')]; print('median M/gap',st.median(rat) if rat else None, rat)
print('delta keep',round(sum(r.get('delta_keep',0) for r in W_),2),'skip',round(sum(r.get('delta_skip',0) for r in W_),2))
long=[r for r in W_ if r['gap']>13]; print('long',len(long),'today',sum(r['today'] for r in long),'tool',sum(r['tool'] for r in long),'skip',sum(r['skip'] for r in long))
print('spend',round(sum(r['cost'] for r in rows),2), 'total',round(sum(json.load(open(f))['cost'] for f in glob.glob(W+'/out*/*.json')),2))
