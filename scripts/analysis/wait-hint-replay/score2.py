import os as _os
WORK_DIR=_os.environ.get('WORK_DIR','/tmp/wait-replay')
def _need_transcripts():
    d=_os.environ.get('TRANSCRIPT_DIR')
    if not d: raise SystemExit('Set TRANSCRIPT_DIR to the folder with the session transcripts (.jsonl).')
    return d.rstrip('/')+'/'
import json,math,os,statistics as st
W=WORK_DIR; IN=5e-6; base={'background':5,'teammate':2,'person':3}
pts=sorted(json.load(open(W+'/points.json')),key=lambda x:x['id'])
def sc(dirn,tag):
    rows=[]
    for p in pts:
        f=f"{W}/{dirn}/{p['id']}.json"
        if not os.path.exists(f): continue
        o=json.load(open(f)); g=p['group']; gap=p['gap']
        calls=[b for b in o['content'] if b['type']=='tool_use' and b['name']=='context_guru_wait']
        r=dict(id=p['id'],sid=p['sid'],group=g,gap=round(gap,1),called=bool(calls),other=[b['name'] for b in o['content'] if b['type']=='tool_use' and b['name']!='context_guru_wait'])
        kb=base.get(g); K=kb
        if calls:
            m=calls[0]['input'].get('minutes'); wf=calls[0]['input'].get('waiting_for'); r.update(minutes=m,wf=wf)
            K=min(max(0,math.ceil((m*60+60-300)/240)),7 if wf=='person' else 11); r['ratio']=round(m/gap,2) if gap>0 else None
        r['K']=K
        if g!='control':
            t=gap*60; tc=kb*240+300>=t; xc=K*240+300>=t; r['today']=tc; r['tool']=xc
            c=lambda k,cv:p['pt']*0.1*IN*min(k,int(t//240))+(0 if cv else p['pt']*1.15*IN)
            r['delta']=c(kb,tc)-c(K,xc)
        else:
            r['delta']=-p['pt']*0.1*IN*min(K,int(p['gap']*60//240)) if calls else 0
        r['stray']=bool(calls) and (g=='control' or not(0.5<=m/max(gap,1e-9)<=2))
        r['cost']=o['cost']; rows.append(r)
    return rows
R1=sc('out','r1'); R2=sc('out2','r2'); R3=sc('out3','r3')
d1={r['id']:r for r in R1}; d3={r['id']:r for r in R3}
for r in R2:
    a=d1[r['id']]; b=d3.get(r['id'])
    f=lambda x:('call %s %s'%(x.get('minutes'),x.get('wf')) if x and x['called'] else ('-' if x else 'n/r'))
    print(r['id'],r['sid'],r['group'],r['gap'],'R1:',f(a),'| R2a:',f(r),r.get('today'),r.get('tool'),round(r['delta'],2),'| R3:',f(b),(b or {}).get('tool'),round((b or {}).get('delta',0),2),'stray2',r['stray'],'stray3',(b or {}).get('stray'))
for nm,R in(('R1',R1),('R2a',R2),('R3',R3)):
    G=lambda g:[r for r in R if r['group']==g]
    rat=[r['ratio'] for r in R if r.get('ratio') and r['group']!='control']
    print(nm,{g:'%d/%d'%(sum(r['called'] for r in G(g)),len(G(g))) for g in['background','teammate','person','control']},'stray',sum(r['stray'] for r in R),'median ratio',st.median(rat) if rat else None,'delta',round(sum(r['delta'] for r in R),2),'tool-covered(long>13)',sum(1 for r in R if r['group']!='control' and r['gap']>13 and r['tool']),'/',sum(1 for r in R if r['group']!='control' and r['gap']>13),'today-covered',sum(1 for r in R if r['group']!='control' and r['gap']>13 and r['today']))
json.dump(dict(r1=R1,r2=R2,r3=R3),open(W+'/score2.json','w'),indent=1)
import glob
for d in ['out','out2','out3']: print(d,round(sum(json.load(open(f))['cost'] for f in glob.glob(f'{W}/{d}/*.json') if not f.endswith('-why.json')),2))
print('why',round(sum(json.load(open(f))['cost'] for f in glob.glob(f'{W}/out2/*-why.json')),2))
