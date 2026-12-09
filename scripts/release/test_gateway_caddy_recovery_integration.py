"""Exercise live JSON and recovered Caddyfile on isolated loopback listeners."""
import contextlib
import copy
import http.server
import json
import os
from pathlib import Path
import socket
import subprocess
import tempfile
import threading
import time
import unittest
import urllib.error
import urllib.request
import uuid

import gateway_caddy_recovery as proof

BIN = os.environ.get('CADDY_RECOVERY_TEST_BIN')
DOCKER_IMAGE = os.environ.get('CADDY_RECOVERY_TEST_DOCKER_IMAGE')
BASE = '''{{
    admin 127.0.0.1:{admin}
    auto_https off
}}
http://ops.nexus-reach.com:{port} {{
    encode zstd gzip
    @private path /private/*
    respond @private 404
    handle /api/v1/gateway/distributor-events {{
        respond "replaced"
    }}
    header {{
        X-Same-Rule fixture
    }}
}}
'''
COUNTS={}
PAUSE=threading.Event()

class Upstream(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        if self.path == '/sse':
            self.send_response(200)
            self.send_header('Content-Type', 'text/event-stream')
            self.end_headers()
            self.wfile.write(b'data: begin\n\n')
            self.wfile.flush()
            if PAUSE.wait(8):
                self.wfile.write(b'data: end\n\n')
            return
        self.send_response(200)
        self.end_headers()
        self.wfile.write(f'{self.server.role} {self.path}'.encode())
    def do_POST(self):
        COUNTS[self.server.role]=COUNTS.get(self.server.role,0)+1
        n = int(self.headers.get('Content-Length',0))
        self.send_response(200)
        self.end_headers()
        self.wfile.write(f'{self.server.role} '.encode()+self.rfile.read(n))
    def log_message(self,*_):
        pass


def ports():
    with contextlib.ExitStack() as stack:
        pair=[stack.enter_context(socket.socket()) for _ in range(2)]
        for s in pair:s.bind(('127.0.0.1',0))
        return [s.getsockname()[1] for s in pair]


def proxy(port,**extra):
    return {'handler':'reverse_proxy','upstreams':[{'dial':f'127.0.0.1:{port}'}],**extra}


def request(port,path,method='GET',body=None):
    req=urllib.request.Request(f'http://127.0.0.1:{port}'+path,data=body,method=method,headers={'Host':'ops.nexus-reach.com','Accept-Encoding':'identity'})
    try:
        response=urllib.request.urlopen(req,timeout=3)
    except urllib.error.HTTPError as err:
        response=err
    with response as r:
        return r.status, r.read(), r.headers.get('X-Ops-Release-Slot'), r.headers.get('X-Same-Rule')


def wait_for_gateway(admin):
    for _ in range(50):
        try:
            with urllib.request.urlopen(f'http://127.0.0.1:{admin}/config/', timeout=1) as result:
                if result.status == 200:
                    return
        except OSError:
            time.sleep(.1)
    raise RuntimeError('Isolated Caddy unavailable')


def rehearse_docker(source, old, recovered, native, checks, admin, port):
    name = 'local-caddy-cold-start-' + uuid.uuid4().hex[:12]
    source.write_bytes(old)
    command = ['docker', 'run', '-d', '--name', name, '--network', 'host', '--user', '0:0', '--cap-drop', 'ALL',
               '-v', f'{source}:/etc/caddy/Caddyfile:ro', '-v', f'{BIN}:/caddy:ro',
               '--entrypoint', '/caddy', DOCKER_IMAGE, 'run', '--config', '/etc/caddy/Caddyfile']
    try:
        subprocess.check_output(command, timeout=10)
        wait_for_gateway(admin)
        load = urllib.request.Request(f'http://127.0.0.1:{admin}/load', data=native,
                                      headers={'Content-Type': 'application/json'})
        with urllib.request.urlopen(load, timeout=5) as response:
            assert response.status == 200
        before = COUNTS.get('event', 0)
        baseline = [request(port, *check) for check in checks]
        assert COUNTS.get('event', 0) == before + 1
        PAUSE.clear()
        live = urllib.request.Request(f'http://127.0.0.1:{port}/sse', headers={'Host': proof.OPS_HOST})
        with urllib.request.urlopen(live, timeout=5) as stream:
            assert stream.readline() == b'data: begin\n'
            proof.durable_write(source, recovered, source.stat(), existing=old)
            assert subprocess.check_output(['docker', 'exec', name, 'cat', '/etc/caddy/Caddyfile'], timeout=5) == old
            PAUSE.set()
            assert stream.read() == b'\ndata: end\n\n'
        subprocess.check_output(['docker', 'restart', '--time', '2', name], timeout=10)
        wait_for_gateway(admin)
        assert subprocess.check_output(['docker', 'exec', name, 'cat', '/etc/caddy/Caddyfile'], timeout=5) == recovered
        assert [request(port, *check) for check in checks] == baseline
        assert COUNTS.get('event', 0) == before + 2
        # Restore the exact original source, while the isolated running listener still
        # serves the recovered config, to exercise the same atomic rollback primitive.
        proof.durable_write(source, old, source.stat(), existing=recovered)
        assert source.read_bytes() == old
        assert request(port, '/elsewhere') == baseline[-1]
    finally:
        PAUSE.set()
        subprocess.run(['docker', 'rm', '-f', name], check=False, timeout=10,
                       stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)


def main(with_docker=False):
    assert subprocess.check_output([BIN, 'version']).strip() == proof.VERSION
    with tempfile.TemporaryDirectory(prefix='caddy-recovery-fixture-') as where, contextlib.ExitStack() as stack:
        root=Path(where)
        d={}
        for role in ('event','tenant','project','archive','default'):
            server=stack.enter_context(http.server.ThreadingHTTPServer(('127.0.0.1',0),Upstream));server.role=role
            t=threading.Thread(target=server.serve_forever,daemon=True);t.start();stack.callback(server.shutdown)
            d[role]=server.server_port
        admin,port=ports()
        start=BASE.format(admin=admin,port=port).encode()
        source=root/'Caddyfile'
        source.write_bytes(start)
        original=json.loads(subprocess.check_output([BIN,'adapt','--config',str(source)],stderr=subprocess.DEVNULL))
        route, = [r for srv in original['apps']['http']['servers'].values() for r in srv['routes'] if 'ops.nexus-reach.com' in r['match'][0].get('host',[])]
        keep=route['handle'][0]['routes']
        g='group15'
        selected={'response':{'set':{'X-Ops-Release-Slot':['{http.reverse_proxy.upstream.hostport}']}}}
        handlers=[{'match':[{'path':['/static/old.js']}],'terminal':True,'handle':[{'handler':'rewrite','uri':'/historic{http.request.uri}'},proxy(d['archive'],headers=selected)]},
                  {'match':[{'path':['/static/*'],'not':[{'path':['/static/old.js']}]}],'terminal':True,'handle':[proxy(d['tenant'])]},
                  {'match':[{'path':['/overlap']}],'terminal':True,'handle':[proxy(d['archive'])]},
                  {'match':[{'path':['/overlap']}],'handle':[proxy(d['tenant'])]},
                  {'handle':[proxy(d['default'],stream_close_delay=300_000_000_000)]}]
        # Produce the same known outer shape as the recovered file's contract. Preserve
        # its independently defined headers and private responses.
        misc={r['handle'][0]['handler']:r for r in keep if 'group' not in r}
        product=[{'group':g,'match':[{'path':['/api/v1/gateway/distributor-events']}],'handle':[{'handler':'subroute','routes':[{'handle':[proxy(d['event'])]}]}]},
                 {'group':g,'match':[{'method':['GET'],'path':['/api/v1/platform/tenants']}],'handle':[proxy(d['tenant'])]},
                 {'group':g,'match':[{'path':['/test/*']}],'handle':[proxy(d['project'])]},
                 {'group':g,'handle':[{'handler':'subroute','routes':handlers}]}]
        # Add a synthetic project match before the generated domestic region, just as the real
        # input keeps /test unchanged. The extra nonmatching routes fix the live shape.
        project = b'    handle /test/* {\n        reverse_proxy 127.0.0.1:'+str(d['project']).encode()+b'\n    }\n'
        start=start.replace(proof.PREFIX.encode(),project+proof.PREFIX.encode()); source.write_bytes(start)
        with_project=json.loads(subprocess.check_output([BIN,'adapt','--config',str(source)],stderr=subprocess.DEVNULL))
        project_route,=[r for r in proof.ops_route(with_project) if r.get('match')==[{'path':['/test/*']}]]
        product[2]={**project_route,'group':g}
        dummy=[{'match':[{'path':[f'/unused-{i}']}], 'handle':[{'handler':'static_response','body':'n/a'}]} for i in range(3)]
        keep[:]=[*dummy,misc.get('encode',{'handle':[{'handler':'encode','encodings':{'gzip':{}}}]}),*product,misc['static_response']]
        # Header is middleware before all proxies in the fixture.
        keep[0]=misc['headers']
        if any(h['handler']=='encode' for h in keep[0]['handle']): keep[3] = dummy[0]
        native_file=root/'native.json'; native_file.write_text(json.dumps(original))
        src=proof.reconstruct(start,original,site=f'http://ops.nexus-reach.com:{port}'); source.write_bytes(src)
        adapted=json.loads(subprocess.check_output([BIN,'adapt','--config',str(source)],stderr=subprocess.DEVNULL))
        # Smoke fixture extra dummy routes are not emitted by the production renderer: compare
        # only behavior of named routes, rather than claim the whole fixture has same JSON.
        checks = [('/api/v1/gateway/distributor-events','POST',b'event payload'),('/api/v1/platform/tenants','GET',None),
                  ('/api/v1/platform/tenants','POST',b'other'),('/test/role','GET',None),('/static/old.js?x=1','GET',None),
                  ('/static/no-match.js','GET',None),('/overlap','GET',None),('/elsewhere','GET',None)]
        if with_docker:
            keep.insert(7, keep.pop())
            rehearse_docker(source, start, src, json.dumps(original).encode(), checks, admin, port)
            return
        runs=[]
        for config in (native_file, source):
            if config == native_file:
                # Caddyfile places the private match between /test and the fallback, placing
                # it before the unconditional proxy in this synthetic fixture as well.
                keep.insert(7,keep.pop())
                native_file.write_text(json.dumps(original))
            before=COUNTS.get('event',0)
            e={**os.environ,'XDG_CONFIG_HOME':str(root/'config'),'XDG_DATA_HOME':str(root/'data')}
            with (root/'caddy.log').open('ab') as log:
                p=subprocess.Popen([BIN,'run','--config',str(config)],env=e,stdout=log,stderr=log)
                try:
                    for _ in range(60):
                        if p.poll() is not None:raise RuntimeError('isolated Caddy exited')
                        try:
                            if request(port,'/elsewhere')[0]==200:break
                        except OSError:time.sleep(.1)
                    else:raise RuntimeError('isolated Caddy unavailable')
                    runs.append([request(port, *v) for v in checks])
                    assert COUNTS.get('event',0)-before==1
                finally:
                    p.terminate();p.wait(timeout=10)
        assert runs[0]==runs[1],runs
        assert runs[0][0][1]==b'event event payload'
        assert runs[0][1][1]==b'tenant /api/v1/platform/tenants'
        assert runs[0][2][1]==b'default other'
        assert runs[0][3][1]==b'project /test/role'
        assert runs[0][4][1]==b'archive /historic/static/old.js?x=1'
        assert runs[0][5][1]==b'tenant /static/no-match.js'
        assert runs[0][6][1]==b'archive /overlap'
        assert runs[0][7][1]==b'default /elsewhere'
        print(json.dumps({'production':False,'caddy':'v2.11.4','originRequestsPerVariant':len(checks),'eventExactOnce':True,'coldStartRoutesBehavedIdentically':True}))

@unittest.skipUnless(BIN, 'set CADDY_RECOVERY_TEST_BIN for the Caddy v2.11.4 rehearsal')
class ColdStartRouteTests(unittest.TestCase):
    def test_recovered_config_preserves_ops_routes(self):
        main()

    @unittest.skipUnless(DOCKER_IMAGE, 'set CADDY_RECOVERY_TEST_DOCKER_IMAGE to rehearse a cold restart')
    def test_docker_rebinds_recovered_config_without_disrupting_live_stream(self):
        main(with_docker=True)


if __name__ == '__main__':
    unittest.main()
