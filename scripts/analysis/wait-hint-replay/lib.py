import json,re,datetime
def ts(s): return datetime.datetime.fromisoformat(s.replace('Z','+00:00')).timestamp()
def load(path):
    """returns list of items: dict(kind,role,ts,content,msgid,usage,stop,origin,meta,compact,row_i)"""
    items=[]
    for i,l in enumerate(open(path)):
        try: r=json.loads(l)
        except: continue
        t=r.get('type')
        if r.get('isSidechain'): continue
        if t=='user':
            m=r['message']['content']
            items.append(dict(role='user',ts=ts(r['timestamp']),content=m,origin=(r.get('origin') or {}).get('kind'),
                              meta=bool(r.get('isMeta')),compact=bool(r.get('isCompactSummary')),i=i,uuid=r.get('uuid')))
        elif t=='assistant':
            m=r['message']
            items.append(dict(role='assistant',ts=ts(r['timestamp']),content=m['content'],msgid=m['id'],usage=m.get('usage'),stop=m.get('stop_reason'),i=i,model=m.get('model')))
        elif t=='attachment' and r.get('renderedRole')=='user' and isinstance(r.get('rendered'),list):
            txt=[{'type':'text','text':c['content']} for c in r['rendered'] if isinstance(c.get('content'),str)]
            if txt: items.append(dict(role='user',ts=ts(r['timestamp']),content=txt,origin='attach',meta=True,compact=False,i=i))
    return items
def group(items):
    """merge consecutive assistant rows with same msgid into one message"""
    out=[]
    for it in items:
        if it['role']=='assistant' and out and out[-1]['role']=='assistant' and out[-1]['msgid']==it['msgid']:
            o=out[-1]; o['content']=o['content']+it['content']; o['ts_end']=it['ts']; o['stop']=it['stop'] or o['stop']
            if it['usage']: o['usage']=it['usage']; 
            o['last_i']=it['i']
        else:
            it=dict(it); it['ts_end']=it['ts']; it['last_i']=it['i']; out.append(it)
    return out
def blocks(c):
    return [{'type':'text','text':c}] if isinstance(c,str) else list(c)
def prefix_tokens(u):
    if not u: return None
    return (u.get('input_tokens',0)+u.get('cache_read_input_tokens',0)+u.get('cache_creation_input_tokens',0))
def build_messages(msgs,upto):
    """msgs: grouped; upto: index of the assistant msg being replayed (excluded). returns API messages"""
    start=0
    for k in range(upto):
        if msgs[k]['role']=='user' and msgs[k]['compact']: start=k
    seq=msgs[start:upto]
    out=[]
    for m in seq:
        bl=[b for b in blocks(m['content']) if b.get('type') not in ('thinking','redacted_thinking')]
        if m['role']=='assistant':
            bl=[{k:v for k,v in b.items() if k in('type','text','id','name','input')} for b in bl]
            bl=[b for b in bl if b['type']!='text' or b['text'].strip()]
        else:
            nb=[]
            for b in bl:
                if b['type']=='tool_result':
                    c=b.get('content')
                    if isinstance(c,list):
                        c=[({'type':'text','text':'[tool available: %s]'%x.get('tool_name')} if x.get('type')=='tool_reference' else x) for x in c if x.get('type') in('text','image','tool_reference')]
                    b={'type':'tool_result','tool_use_id':b['tool_use_id'],'content':c if c not in (None,[]) else '(empty)', **({'is_error':True} if b.get('is_error') else {})}
                elif b['type']=='text' and not b['text'].strip(): continue
                elif b['type'] not in('text','image','tool_result'): continue
                nb.append(b)
            bl=nb
        if not bl: continue
        if out and out[-1]['role']==m['role']: out[-1]['content']+=bl
        else: out.append({'role':m['role'],'content':bl})
    # sanitize tool pairing
    for k,m in enumerate(out):
        if m['role']=='assistant':
            ids=[b['id'] for b in m['content'] if b['type']=='tool_use']
            nxt=out[k+1] if k+1<len(out) else None
            have={b['tool_use_id'] for b in (nxt['content'] if nxt and nxt['role']=='user' else []) if b['type']=='tool_result'}
            miss=[i for i in ids if i not in have]
            if miss and nxt is not None and nxt['role']=='user':
                nxt['content']=[{'type':'tool_result','tool_use_id':i,'content':'(no result recorded)'} for i in miss]+nxt['content']
            elif miss: pass
        else:
            prev=out[k-1] if k>0 else None
            pid={b['id'] for b in (prev['content'] if prev and prev['role']=='assistant' else []) if b['type']=='tool_use'}
            m['content']=[b for b in m['content'] if b['type']!='tool_result' or b['tool_use_id'] in pid]
    # tool_results first
    for m in out:
        if m['role']=='user': m['content'].sort(key=lambda b:0 if b['type']=='tool_result' else 1)
    out=[m for m in out if m['content']]
    # drop leading assistant
    while out and out[0]['role']!='user': out.pop(0)
    return out
