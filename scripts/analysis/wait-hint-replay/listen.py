import os as _os
WORK_DIR=_os.environ.get('WORK_DIR','/tmp/wait-replay')
def _need_transcripts():
    d=_os.environ.get('TRANSCRIPT_DIR')
    if not d: raise SystemExit('Set TRANSCRIPT_DIR to the folder with the session transcripts (.jsonl).')
    return d.rstrip('/')+'/'
import http.server,sys
class H(http.server.BaseHTTPRequestHandler):
    def do_POST(s):
        n=int(s.headers.get('content-length',0)); b=s.rfile.read(n)
        if 'messages' in s.path and not __import__('os').path.exists(WORK_DIR+'/cc-capture.json') and b'"system"' in b:
            open(WORK_DIR+'/cc-capture.json','wb').write(b)
        s.send_response(500); s.send_header('content-length','2'); s.end_headers(); s.wfile.write(b'{}')
    def log_message(s,*a): pass
srv=http.server.HTTPServer(('127.0.0.1',0),H)
open(WORK_DIR+'/port','w').write(str(srv.server_port))
srv.serve_forever()
