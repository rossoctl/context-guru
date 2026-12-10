import os as _os
WORK_DIR=_os.environ.get('WORK_DIR','/tmp/wait-replay')
def _need_transcripts():
    d=_os.environ.get('TRANSCRIPT_DIR')
    if not d: raise SystemExit('Set TRANSCRIPT_DIR to the folder with the session transcripts (.jsonl).')
    return d.rstrip('/')+'/'
import sys,json,os,glob,urllib.request,time,copy
sys.path.insert(0,_os.path.dirname(_os.path.abspath(__file__)))
from lib import *
W=WORK_DIR; D=_need_transcripts()
cap=json.load(open(W+'/cc-capture.json'))
WAIT={"name":"context_guru_wait","description":"Keeps the prompt cache warm while you wait. In this session a cache entry expires 5 minutes after the last request. While you wait, Context Guru already keeps the cache warm for about 25 minutes for a background task, 13 minutes for a teammate or subagent, and 17 minutes for the user. Call this tool only when you expect a longer wait, for example right after you start a background job that takes 30 minutes. Give your best estimate of the minutes until the result arrives. Context Guru keeps the cache warm for at most 49 minutes, and for a wait on the user at most 30. Do not call it for a short wait, or when you do not know how long the wait will be.","input_schema":{"type":"object","properties":{"minutes":{"type":"integer","minimum":1,"maximum":240},"waiting_for":{"type":"string","enum":["background","teammate","person"]}},"required":["minutes","waiting_for"]}}
import desc as DESC
OUTD=os.environ.get('OUTD','out')
WHY=os.environ.get('WHY')=='1'
ETA={"name":"context_guru_eta","description":"Call this each time you start a background command (`run_in_background`), a background agent, or hand work to a teammate. Give your estimate of the minutes until its result comes back. Call it in the same response as the call that starts the work, once per task. It returns at once and does not change the task. Context Guru uses the estimate to plan the session.","input_schema":{"type":"object","properties":{"minutes":{"type":"integer","minimum":1,"maximum":240},"kind":{"type":"string","enum":["background","teammate"]}},"required":["minutes","kind"]}}
if os.environ.get('TOOL')=='eta': WAIT=ETA
if os.environ.get('DESCV'): WAIT['description']=open(W+'/'+os.environ['DESCV']).read() if os.environ['DESCV']!='v2' else DESC.V2
P={'in':5e-6,'out':25e-6,'read':0.5e-6,'w5':6.25e-6}
def cost(u): return u.get('input_tokens',0)*P['in']+u.get('output_tokens',0)*P['out']+u.get('cache_read_input_tokens',0)*P['read']+u.get('cache_creation_input_tokens',0)*P['w5']
def spent():
    t=0
    for f in glob.glob(W+'/out*/*.json'): 
        try: t+=json.load(open(f)).get('cost',0)
        except: pass
    return t
def run(pt):
    pid=pt['id']; of=f"{W}/{OUTD}/{pid}{'-why' if WHY else ''}.json"
    if os.path.exists(of) and 'content' in json.load(open(of)): return pid,'cached'
    if spent()>=float(os.environ.get('CAP','45')): return pid,'BUDGET'
    msgs=group(load(D+pt['file']))
    # find message index: k came from group() of same load -> same indexing
    api=build_messages(msgs,pt['k'])
    last=api[-1]; last['content'][-1]=dict(last['content'][-1],cache_control={'type':'ephemeral'})
    if WHY:
        prev=json.load(open(f"{W}/{OUTD}/{pid}.json"))
        ac=[b for b in prev['content'] if b['type'] in('text','tool_use')]
        ac=[{k:v for k,v in b.items() if k in('type','text','id','name','input')} for b in ac]
        api.append({'role':'assistant','content':ac})
        uc=[{'type':'tool_result','tool_use_id':b['id'],'content':'(skipped)'} for b in ac if b['type']=='tool_use']
        uc.append({'type':'text','text':"Question about your last reply, not about the task: you had the context_guru_wait tool, and you did not call it. Why? Was anything in its description unclear, missing, or in conflict with your other instructions? What wording would have made you call it here? Answer in 3 short points."})
        api.append({'role':'user','content':uc})
    body={'model':os.environ.get('RMODEL','claude-opus-5-5'),'max_tokens':cap['max_tokens'],'system':cap['system'],'tools':cap['tools']+[WAIT],
          'messages':api,'thinking':cap['thinking'],'output_config':cap['output_config'],'stream':True}
    data=json.dumps(body).encode()
    open(f"{W}/req-{pid}.json",'wb').write(data)
    base=os.environ['ANTHROPIC_BASE_URL'].rstrip('/')
    last_err=None
    for attempt in range(2):
        rq=urllib.request.Request(base+'/v1/messages',data=data,headers={'content-type':'application/json','anthropic-version':'2023-06-01','authorization':'Bearer '+os.environ['ANTHROPIC_AUTH_TOKEN'],'x-api-key':os.environ['ANTHROPIC_AUTH_TOKEN']})
        try:
            resp=urllib.request.urlopen(rq,timeout=500)
        except urllib.error.HTTPError as e:
            last_err=(e.code,e.read()[:600].decode('utf8','replace')); time.sleep(3); continue
        blocks_={}; usage={}; stop=None
        for line in resp:
            line=line.decode().strip()
            if not line.startswith('data:'): continue
            try: ev=json.loads(line[5:])
            except: continue
            t=ev.get('type')
            if t=='message_start': usage.update(ev['message'].get('usage',{}))
            elif t=='content_block_start': blocks_[ev['index']]=dict(ev['content_block'])
            elif t=='content_block_delta':
                b=blocks_[ev['index']]; d=ev['delta']
                if d['type']=='text_delta': b['text']=b.get('text','')+d['text']
                elif d['type']=='input_json_delta': b['_json']=b.get('_json','')+d['partial_json']
            elif t=='message_delta':
                stop=ev['delta'].get('stop_reason'); usage.update({k:v for k,v in ev.get('usage',{}).items() if v is not None})
            elif t=='error': last_err=ev
        out=[]
        for i in sorted(blocks_):
            b=blocks_[i]
            if b['type']=='tool_use': b['input']=json.loads(b.pop('_json','') or '{}')
            if b['type'] in('thinking','redacted_thinking'): continue
            out.append(b)
        res={'point':pid,'content':out,'usage':usage,'stop_reason':stop,'cost':cost(usage),'n_msgs':len(api),'attempt':attempt}
        json.dump(res,open(of,'w'),indent=1); return pid,('ok',round(res['cost'],3),stop,[b.get('name') for b in out if b['type']=='tool_use'])
    return pid,('FAIL',last_err)
if __name__=='__main__':
    pts=json.load(open(W+'/'+os.environ.get('PTS','points.json'))); ids=sys.argv[1:]
    from concurrent.futures import ThreadPoolExecutor
    sel=[p for p in pts if p['id'] in ids]
    with ThreadPoolExecutor(3) as ex:
        for r in ex.map(run,sel): print(r,flush=True)
    print('spent',round(spent(),2))
