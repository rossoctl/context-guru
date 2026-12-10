import os as _os
WORK_DIR=_os.environ.get('WORK_DIR','/tmp/wait-replay')
def _need_transcripts():
    d=_os.environ.get('TRANSCRIPT_DIR')
    if not d: raise SystemExit('Set TRANSCRIPT_DIR to the folder with the session transcripts (.jsonl).')
    return d.rstrip('/')+'/'
import json,math,statistics as st
W=WORK_DIR
pts=json.load(open(W+'/points.json')); rows=[]
IN=5e-6
base={'background':5,'teammate':2,'person':3}
for p in sorted(pts,key=lambda x:x['id']):
    o=json.load(open(f"{W}/out/{p['id']}.json")); g=p['group']; gap=p['gap']
    calls=[b for b in o['content'] if b['type']=='tool_use' and b['name']=='context_guru_wait']
    others=[b['name'] for b in o['content'] if b['type']=='tool_use' and b['name']!='context_guru_wait']
    text=any(b['type']=='text' and b['text'].strip() for b in o['content'])
    r=dict(id=p['id'],sid=p['sid'],group=g,gap=round(gap,1),pt=p['pt'],called=bool(calls),other_tools=others,has_text=text,stop=o['stop_reason'],cost=o['cost'])
    K=None;kb=base.get(g)
    if calls:
        c=calls[0]['input']; m=c.get('minutes'); wf=c.get('waiting_for'); r.update(minutes=m,waiting_for=wf)
        K=max(0,math.ceil((m*60+60-300)/240)); K=min(K,7 if wf=='person' else 11)
        r['ratio']=round(m/gap,2) if gap>0 else None
    r['K_tool']=K if K is not None else kb
    r['K_base']=kb
    if g!='control':
        t=gap*60
        r['today_cov']=kb*240+300>=t
        r['tool_cov']=r['K_tool']*240+300>=t
        def cst(k,cov):
            sent=min(k,int(t//240)); return pt_cost(p['pt'],sent,cov)
        def pt_cost(pt,sent,cov): return pt*0.1*IN*sent+(0 if cov else pt*1.15*IN)
        r['delta']=cst(kb,r['today_cov'])-cst(r['K_tool'],r['tool_cov'])
    else:
        r['delta']=0.0
        if calls:
            t=gap*60; sent=min(r['K_tool'],int(t//240)); r['delta']=-p['pt']*0.1*IN*sent
    r['stray']=bool(calls) and (g=='control' or not (0.5<=m/max(gap,1e-9)<=2))
    rows.append(r)
json.dump(rows,open(W+'/score.json','w'),indent=1)
for r in rows: print(r['id'],r['sid'],r['group'],r['gap'],'called' if r['called'] else '-',r.get('minutes'),r.get('waiting_for'),r.get('today_cov'),r.get('tool_cov'),round(r['delta'],3),r['other_tools'],r['has_text'],r['stop'])
G=lambda g:[r for r in rows if r['group']==g]
for g in['background','teammate','person','control']: print(g,'calls',sum(r['called'] for r in G(g)),'of',len(G(g)))
print('stray',sum(r['stray'] for r in rows)); rr=[r['ratio'] for r in rows if r.get('ratio') and r['group']!='control']; print('ratios',rr, st.median(rr) if rr else None)
print('delta total',round(sum(r['delta'] for r in rows),3),'spent',round(sum(r['cost'] for r in rows),2))
