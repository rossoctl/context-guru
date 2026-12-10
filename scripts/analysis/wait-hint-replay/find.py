import os as _os
WORK_DIR=_os.environ.get('WORK_DIR','/tmp/wait-replay')
def _need_transcripts():
    d=_os.environ.get('TRANSCRIPT_DIR')
    if not d: raise SystemExit('Set TRANSCRIPT_DIR to the folder with the session transcripts (.jsonl).')
    return d.rstrip('/')+'/'
import sys,json,glob,os,time,re,collections
sys.path.insert(0,_os.path.dirname(_os.path.abspath(__file__)))
from lib import *
D=_need_transcripts()
cands=[]
for p in sorted(glob.glob(D+'*.jsonl')):
    if time.time()-os.path.getmtime(p)<3*3600: continue
    msgs=group(load(p)); sid=os.path.basename(p)[:8]
    # map tool_use id -> (name,input)
    tu={}
    for m in msgs:
        if m['role']=='assistant':
            for b in m['content']:
                if b.get('type')=='tool_use': tu[b['id']]=(b['name'],b['input'])
    for k,m in enumerate(msgs):
        if m['role']!='assistant' or not m.get('usage') or m.get('model')!='claude-opus-5-5': continue
        pt=prefix_tokens(m['usage'])
        # the point: first assistant msg after a user msg
        if k==0 or msgs[k-1]['role']!='user': continue
        # find the end of this assistant "response chain": m itself is a single response (one API call)
        nxt=msgs[k+1] if k+1<len(msgs) else None
        if not nxt or nxt['role']!='user': continue
        gap=nxt['ts']-m['ts_end']
        names=[b['name'] for b in m['content'] if b.get('type')=='tool_use']
        bgs=[b for b in m['content'] if b.get('type')=='tool_use' and ((b['name']=='Bash' and b['input'].get('run_in_background')) or (b['name'] in('Agent','Task') and b['input'].get('run_in_background')) )]
        cause=None
        if m['stop']=='end_turn':
            nc=nxt['content'] if isinstance(nxt['content'],str) else ' '.join(b.get('text','') for b in nxt['content'] if b.get('type')=='text')
            if nxt.get('origin')=='task-notification' or '<task-notification>' in nc[:200]:
                mm=re.search(r'<tool-use-id>(.*?)</tool-use-id>',nc)
                nm=tu.get(mm.group(1),('?',{}))[0] if mm else '?'
                cause='background' if nm=='Bash' else ('teammate' if nm in('Agent','Task') else 'bg-other:'+nm)
            elif nxt.get('origin')=='human' or (nxt.get('origin') is None and isinstance(nxt['content'],str) and not nxt['meta']): cause='person'
            elif nxt.get('origin')=='peer':
                recent=[b['name'] for mm in msgs[max(0,k-12):k+1] if mm['role']=='assistant' for b in mm['content'] if b.get('type')=='tool_use']
                cause='teammate' if 'SendMessage' in recent else 'other:peer'
            else: cause='other:'+str(nxt.get('origin'))
        else:
            cause='control-mid'
        cands.append(dict(sid=sid,file=os.path.basename(p),k=k,gap=gap/60,cause=cause,pt=pt,names=names,ts=m['ts_end']))
json.dump(cands,open(WORK_DIR+'/cands.json','w'))
c=collections.Counter(x['cause'] for x in cands); print(c)
for cause in ['background','teammate','person']:
    g=[x for x in cands if x['cause']==cause]
    print(cause,len(g),'gap>5:',sum(x['gap']>5 for x in g),'gap>25:',sum(x['gap']>25 for x in g),'sessions',len({x['sid'] for x in g}))
