#!/usr/bin/env python3
"""ansi-label — blind labeling of art-model shadow disagreements.

oz labels each burst art vs chat without seeing rule/model verdicts
(bursts.json carries no verdict fields by construction; the verdict
join file lives outside the served tree). labels persist in
data/labels.json on the box, keyed by burst id, resumable.

env: ANSI_LABEL_PORT (8035), ANSI_LABEL_DATA (./data),
CASU_UI_PASSCODE_HASH (sha256 hex), ANSI_LABEL_SECRET (cookie hmac).
stdlib only.
"""
import hashlib, hmac, json, os, threading, time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from urllib.parse import parse_qs, urlparse

ROOT = Path(__file__).resolve().parent
DATA = Path(os.environ.get("ANSI_LABEL_DATA", ROOT / "data"))
PORT = int(os.environ.get("ANSI_LABEL_PORT", "8035"))
BURSTS = json.loads((ROOT / "bursts.json").read_text())
IDS = {b["id"] for b in BURSTS}
LOCK = threading.Lock()

def labels_path():
    DATA.mkdir(parents=True, exist_ok=True)
    return DATA / "labels.json"

def load_labels():
    p = labels_path()
    return json.loads(p.read_text()) if p.exists() else {}

def save_label(bid, label):
    with LOCK:
        labels = load_labels()
        if label is None:
            labels.pop(bid, None)
        else:
            labels[bid] = {"label": label, "ts": time.time()}
        tmp = labels_path().with_suffix(".tmp")
        tmp.write_text(json.dumps(labels, indent=1, sort_keys=True))
        tmp.replace(labels_path())
        return labels

def cookie_value():
    exp = str(int(time.time()) + 30 * 86400)
    sig = hmac.new(os.environ["ANSI_LABEL_SECRET"].encode(), exp.encode(),
                   hashlib.sha256).hexdigest()
    return f"{exp}.{sig}"

def authed(headers):
    raw = headers.get("Cookie", "")
    for part in raw.split(";"):
        k, _, v = part.strip().partition("=")
        if k == "ansi_label" and "." in v:
            exp, sig = v.split(".", 1)
            want = hmac.new(os.environ["ANSI_LABEL_SECRET"].encode(),
                            exp.encode(), hashlib.sha256).hexdigest()
            return exp.isdigit() and int(exp) > time.time() and \
                hmac.compare_digest(sig, want)
    return False

PAGE = r"""<!doctype html><html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>ansi label</title><style>
body{background:#0a0a0a;color:#ddd;font-family:ui-monospace,monospace;margin:0;padding:16px}
header{display:flex;gap:16px;align-items:baseline;flex-wrap:wrap}
#bar{height:6px;background:#222;margin:10px 0}#fill{height:100%;background:#4ade80;width:0}
#meta{color:#888}
#burst{background:#000;border:1px solid #333;padding:12px;overflow:auto;max-height:62vh;
 white-space:pre;font-size:14px;line-height:1.25}
.row{display:flex;gap:10px;margin-top:14px;flex-wrap:wrap}
button{flex:1;min-height:56px;font:inherit;font-size:18px;background:#161616;color:#ddd;
 border:1px solid #444;cursor:pointer}button:active{background:#262626}
kbd{color:#888}#msg{color:#facc15;min-height:1.2em}
</style></head><body>
<header><strong>ansi label</strong><span id="prog"></span><span id="meta"></span></header>
<div id="bar"><div id="fill"></div></div>
<div id="burst"></div>
<div class="row">
<button id="bart">art <kbd>a</kbd></button>
<button id="bchat">chat <kbd>c</kbd></button>
<button id="bskip">skip <kbd>s</kbd></button>
<button id="bback">back <kbd>u</kbd></button>
</div><p id="msg"></p>
<script>
const MIRC=['#fff','#000','#00f','#0a0','#f00','#a52a2a','#a0a','#f80','#ff0','#0f0','#0aa','#0ff','#00f','#f0f','#888','#ccc'];
let bursts=[],labels={},i=0;
const $=id=>document.getElementById(id);
// render one line: mirc codes (\x03 fg,bg \x02 \x1d \x1f \x16 \x0f) + ansi sgr
function renderLine(line,parent){
  let fg=null,bg=null,bold=false,ital=false,under=false,rev=false,buf='';
  const flush=()=>{if(!buf)return;const s=document.createElement('span');
    let f=rev?(bg||'#000'):fg,b=rev?(fg||'#ddd'):bg;
    if(f)s.style.color=f;if(b)s.style.background=b;
    if(bold)s.style.fontWeight='bold';if(ital)s.style.fontStyle='italic';
    if(under)s.style.textDecoration='underline';
    s.textContent=buf;parent.appendChild(s);buf='';};
  for(let n=0;n<line.length;n++){const ch=line[n];
    if(ch==='\x03'){flush();let m=/^(\d{1,2})(?:,(\d{1,2}))?/.exec(line.slice(n+1));
      if(m){fg=MIRC[+m[1]%16];if(m[2]!==undefined)bg=MIRC[+m[2]%16];n+=m[0].length;}
      else{fg=null;bg=null;}continue;}
    if(ch==='\x02'){flush();bold=!bold;continue;}
    if(ch==='\x1d'){flush();ital=!ital;continue;}
    if(ch==='\x1f'){flush();under=!under;continue;}
    if(ch==='\x16'){flush();rev=!rev;continue;}
    if(ch==='\x0f'){flush();fg=bg=null;bold=ital=under=rev=false;continue;}
    if(ch==='\x1b'){flush();let m=/^\[([0-9;]*)m/.exec(line.slice(n+1));
      if(m){n+=m[0].length;for(const c of m[1].split(';').map(Number)){
        if(c===0){fg=bg=null;bold=false;}else if(c===1)bold=true;
        else if(c>=30&&c<=37)fg=MIRC[c-30];else if(c>=40&&c<=47)bg=MIRC[c-40];
        else if(c>=90&&c<=97)fg=MIRC[c-90+8];else if(c>=100&&c<=107)bg=MIRC[c-100+8];}}
      continue;}
    if(ch<' '&&ch!=='\t')continue;
    buf+=ch;}
  flush();parent.appendChild(document.createTextNode('\n'));
}
function show(){
  const done=Object.keys(labels).length;
  $('prog').textContent=done+' / '+bursts.length+' labeled';
  $('fill').style.width=(100*done/bursts.length)+'%';
  const box=$('burst');box.textContent='';
  if(i>=bursts.length){$('meta').textContent='';box.textContent='all done. thank you.';
    return;}
  const b=bursts[i],d=new Date(b.ts*1000);
  $('meta').textContent='#'+(i+1)+'  '+b.channel+'  <'+b.nick+'>  '+
    d.toLocaleString('en-US',{hour12:false})+(labels[b.id]?'  ['+labels[b.id].label+']':'');
  for(const line of b.lines)renderLine(line,box);
  box.scrollTop=0;
}
async function post(id,label){
  const r=await fetch('api/label',{method:'POST',headers:{'content-type':'application/json'},
    body:JSON.stringify({id,label})});
  if(!r.ok)throw new Error(r.status);
  labels=(await r.json()).labels;
}
async function act(label){
  if(i>=bursts.length)return;
  const b=bursts[i];$('msg').textContent='';
  try{await post(b.id,label);}catch(e){$('msg').textContent='save failed ('+e.message+') — not advanced';return;}
  i++;while(i<bursts.length&&labels[bursts[i].id])i++;
  show();
}
function back(){if(i>0)i--;show();}
$('bart').onclick=()=>act('art');$('bchat').onclick=()=>act('chat');
$('bskip').onclick=()=>{i++;show();};$('bback').onclick=back;
addEventListener('keydown',e=>{
  if(e.metaKey||e.ctrlKey||e.altKey)return;
  const k=e.key.toLowerCase();
  if(k==='a')act('art');else if(k==='c')act('chat');
  else if(k==='s'||k==='arrowright'){i++;show();}
  else if(k==='u'||k==='arrowleft')back();
});
(async()=>{
  const r=await fetch('api/state');const s=await r.json();
  bursts=s.bursts;labels=s.labels;
  i=bursts.findIndex(b=>!labels[b.id]);if(i<0)i=bursts.length;
  show();
})();
</script></body></html>"""

LOGIN = """<!doctype html><html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>ansi label</title></head>
<body style="background:#0a0a0a;color:#ddd;font-family:monospace;padding:24px">
<form method="post" action="login"><label>passcode
<input type="password" name="passcode" autocomplete="current-password" autofocus></label>
<button>enter</button></form>{err}</body></html>"""

class H(BaseHTTPRequestHandler):
    def log_message(self, *a):
        pass

    def send_body(self, code, body, ctype="text/html; charset=utf-8", extra=None):
        data = body.encode() if isinstance(body, str) else body
        self.send_response(code)
        self.send_header("Content-Type", ctype)
        self.send_header("Cache-Control", "no-store")
        for k, v in (extra or {}).items():
            self.send_header(k, v)
        self.end_headers()
        self.wfile.write(data)

    def do_GET(self):
        path = urlparse(self.path).path
        if path.endswith("/.deploy-token"):
            tok = ROOT / ".deploy-token"
            return self.send_body(200, tok.read_text() if tok.exists() else "",
                                  "text/plain")
        if not authed(self.headers):
            return self.send_body(200, LOGIN.format(err=""))
        if path.endswith("/api/state"):
            return self.send_body(200, json.dumps(
                {"bursts": BURSTS, "labels": load_labels()}),
                "application/json")
        if path.endswith("/api/labels"):
            return self.send_body(200, json.dumps(load_labels()),
                                  "application/json")
        return self.send_body(200, PAGE)

    def do_POST(self):
        path = urlparse(self.path).path
        raw = self.rfile.read(int(self.headers.get("Content-Length", 0)))
        if path.endswith("/login"):
            given = hashlib.sha256(
                parse_qs(raw.decode()).get("passcode", [""])[0].encode()
            ).hexdigest()
            if hmac.compare_digest(given, os.environ["CASU_UI_PASSCODE_HASH"]):
                return self.send_body(303, "", extra={
                    "Location": "./",
                    "Set-Cookie": f"ansi_label={cookie_value()}; Path=/ansi-label; "
                                  "Max-Age=2592000; HttpOnly; Secure; SameSite=Lax"})
            return self.send_body(401, LOGIN.format(err="<p>wrong passcode.</p>"))
        if not authed(self.headers):
            return self.send_body(401, '{"error":"auth"}', "application/json")
        if path.endswith("/api/label"):
            try:
                req = json.loads(raw)
                bid, label = req["id"], req["label"]
            except Exception:
                return self.send_body(400, '{"error":"bad json"}', "application/json")
            if bid not in IDS or label not in ("art", "chat", None):
                return self.send_body(400, '{"error":"bad label"}', "application/json")
            labels = save_label(bid, label)
            return self.send_body(200, json.dumps(
                {"ok": True, "labels": labels, "count": len(labels)}),
                "application/json")
        return self.send_body(404, '{"error":"not found"}', "application/json")

if __name__ == "__main__":
    ThreadingHTTPServer(("127.0.0.1", PORT), H).serve_forever()
