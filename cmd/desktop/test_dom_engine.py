"""Run with python3 cmd/desktop/test_dom_engine.py (local Chromium CDP)."""
import json
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
import time
import unittest
from urllib.error import URLError
from urllib.parse import quote
from urllib.request import Request, urlopen

CDP = 'http://127.0.0.1:9222/json/'
FIXTURE = '''<!doctype html><meta charset=utf-8><title>Fixture</title>
<style>
[role=checkbox],[role=radio] {position:relative}
[role=checkbox]::before,[role=radio]::before {content:"";position:absolute;inset:0}
body {min-height:300vh}
</style>
<h1>Form</h1><p>Instructions</p>
<div style="display:none"><button>Invisible</button></div>
<div aria-hidden="true"><button>Ignored</button></div>
<section style="display:contents"><label for=user>Name</label><input id=user required></section>
<textarea placeholder="Notes"></textarea><select aria-label="Country"><option>None</option>
<option value="es"> Spain </option></select>
<label>Agree<input type=checkbox></label><input type=radio aria-label="First">
<div tabindex=0 role=checkbox aria-checked=false onclick="toggle(this)">Custom</div>
<div tabindex=0 role=radio aria-checked=false onkeydown="if(event.key===' ') toggle(this)">Choice</div>
<input type=password value="super-secret-123" aria-label="Password">
<input type=file aria-label="Upload"><button id=save>Save</button>
<button disabled>Disabled</button><div role=alert hidden>Invalid entry</div>
<div id=host></div><div contenteditable=true aria-label="Editable"></div>
<script>
const toggle = el => el.setAttribute('aria-checked', el.getAttribute('aria-checked') !== 'true');
const userInput = document.querySelector('#user'), events = [];
Object.defineProperty(userInput, 'value', {set(){throw Error('wrong setter')},
    get(){return Object.getOwnPropertyDescriptor(HTMLInputElement.prototype,'value').get.call(this)}});
for (const name of ['input','change']) userInput.addEventListener(name, e=>events.push(e.type));
document.querySelector('#host').attachShadow({mode:'open'}).innerHTML='<button>Shadow</button>';
let saves=0;
document.querySelector('#save').onclick=()=>{
    saves++;
    setTimeout(()=>document.querySelector('[role=alert]').hidden=false, 10);
};
</script>'''

TEST = r'''
async function test() {
    function assert(ok, msg) { if (!ok) throw Error(msg); }
    async function run(want, params={}, expected) {
        const result = JSON.parse(await engine(JSON.stringify({want,...params})));
        assert(result.error_code===expected, want+' '+JSON.stringify(result));
        assert(result.url===location.href && result.title==='Fixture', 'metadata');
        assert(!JSON.stringify(result).includes('super-secret-123'), 'password exposed');
        return result.text;
    }
    const full = await run('snapshot');
    assert(full.includes('Instructions') && !/Invisible|Ignored/.test(full), 'visibility');
    const brief = await run('snapshot', {interactive:true});
    assert(!brief.includes('Instructions') && brief.includes('h1 Form') && brief.includes('[REDACTED]'), brief);
    const refs = {};
    for (const [,name,ref] of brief.matchAll(/"([^"]*)" \[ref=(e\d+)\]/g)) refs[name]=ref;
    assert(refs.Name==='e1' && refs.Shadow && refs.Editable, brief);
    const act=(want,name,value,code)=>run(want,{ref:refs[name],value},code);
    const text='José "測試"; window.notCode=true';
    await act('fill','Name',text);
    assert(userInput.value===text && events.join()==='input,change' && !window.notCode,'controlled fill');
    assert((await act('fill','Notes','memo')).includes('memo'), 'textarea');
    assert((await act('fill','Editable','note')).includes('note'), 'editable');
    assert((await act('select','Country','spain')).includes('value="es"'), 'select');
    await act('select','Country','bad','not_found');
    for (const name of ['Agree','First','Custom','Choice']) {
        for (const want of ['check','check','uncheck','uncheck'])
            assert((await act(want,name)).includes('checked='+(want==='check')), name+' '+want);
    }
    await act('click','Agree');
    await run('press',{key:'Space'});
    assert(!document.querySelector('input[type=checkbox]').checked, 'space');
    await act('fill','Password','x','password_refused');
    await act('fill','Upload','x','not_interactable');
    await act('click','Upload',undefined,'not_interactable');
    await act('click','Disabled',undefined,'not_interactable');
    assert((await act('click','Save')).includes('alert Invalid entry'), 'alert');
    await run('press',{key:'Enter'});
    assert(saves===2, 'enter');
    document.querySelector('#save').onkeydown = event => event.preventDefault();
    await run('press',{key:'Enter'});
    assert(saves===2, 'preventDefault');
    await run('scroll',{direction:'bottom'});
    assert(scrollY>0, 'scroll');
    await run('scroll',{direction:'top'});
    assert(scrollY===0, 'scroll top');
    userInput.remove();
    await act('click','Name',undefined,'stale_ref');
    history.pushState({}, '', '/other');
    await act('click','Save',undefined,'stale_ref');
    setTimeout(()=>document.body.insertAdjacentHTML('beforeend','<p id=loaded>Ready now</p>'),150);
    await run('wait',{selector:'#loaded',value:'Ready now',timeout_ms:1500});
    await run('wait',{value:'Ready now'});
    await run('wait',{selector:'#loaded'});
    await run('wait');
    await run('wait',{selector:'[aria-hidden] button',timeout_ms:100},'timeout');
    await run('wait',{selector:'['},'invalid_selector');
    assert(await run('snapshot',{selector:'#loaded'})==='Ready now','selector');
    await run('snapshot',{selector:'#missing'},'not_found');
    document.body.textContent='🙂'.repeat(50000);
    const large=await run('snapshot');
    assert(large.endsWith('…') && new TextEncoder().encode(large).length<=131072 && !large.includes('�'),'limit');
}
test().then(()=>report('ok'),err=>report(String(err)+' '+err.stack));
function report(body) { fetch('/result',{method:'POST', body}); }
'''


class Fixture(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def do_GET(self):
        if self.path != '/':
            self.send_error(404)
            return
        source = Path(__file__).with_name('dom_engine.js').read_text()
        self.send_response(200)
        self.send_header('Content-Type', 'text/html; charset=utf-8')
        self.end_headers()
        self.wfile.write((FIXTURE + '<script>async function engine(req) {\n' + source +
                          '\n}\n' + TEST + '</script>').encode())

    def do_POST(self):
        if self.path == '/result':
            self.server.result = self.rfile.read(int(self.headers['Content-Length'])).decode()
        self.send_response(204)
        self.end_headers()


class BrowserTest(unittest.TestCase):
    def test_dom(self):
        with ThreadingHTTPServer(('127.0.0.1', 0), Fixture) as server:
            url = 'http://127.0.0.1:%d/' % server.server_port
            try:
                with urlopen(Request(CDP+'new?'+quote(url, safe=''), method='PUT'), timeout=3) as res:
                    tab = json.load(res)['id']
            except URLError as error:
                if not isinstance(error.reason, ConnectionRefusedError):
                    raise
                self.skipTest('Chromium CDP unavailable')
            try:
                server.result = None
                server.timeout = 1
                deadline = time.monotonic() + 15
                while server.result is None and time.monotonic() < deadline:
                    server.handle_request()
                self.assertEqual(server.result, 'ok')
            finally:
                urlopen(CDP+'close/'+tab, timeout=3).close()


if __name__ == '__main__':
    unittest.main()
