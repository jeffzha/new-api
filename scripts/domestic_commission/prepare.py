#!/usr/bin/env python3
"""Reviewed domestic financial candidates; never routes or grants a writer.

All production operations need an exact reviewed manifest, the existing guarded
release SDK, explicit --execute and the three product release locks. Source
listeners are private candidates; the financial lane is only a prepared unit.
"""
import argparse
import contextlib
import copy
import hashlib
import importlib.util
import ipaddress
import json
import os
from pathlib import Path
import re
import shutil
import socket
import ssl
import stat
import tempfile
import time
import urllib.error
import urllib.parse
import urllib.request

ROOT = Path('/opt/new-api/releases/cn-commission-20261213-finance')
SDK = Path('/opt/new-api/releases/cn-commission-20261212/commission_release.py')
SECRETS = Path('/opt/new-api/deploy/agency-secrets/domestic-commission-mtls')
TENANT = 'tenant_37d7eee224105e97'
GATEWAY = 'gateway-production'
OPS_REVISION = '22463f3ce2969cb9cce93d7e1dfffa618c9c166f'
SOURCE_DNS = 'gateway-commission.domestic-product.agency.nexus-reach.com'
CLIENT_URI = 'spiffe://agency.nexus-reach.com/domestic-product/ops-withdrawals'
SOURCE_HOST = '172.19.0.1'
PORTS = {'blue': 18444, 'green': 18445}
PHASES = ('prepare-secrets', 'source-candidate', 'lane-candidate', 'ops-candidate')


def sha(raw):
    return hashlib.sha256(raw).hexdigest()


def protected(path, directory=False):
    path = Path(path)
    info = path.lstat()
    kind = stat.S_ISDIR if directory else stat.S_ISREG
    if path.is_symlink() or info.st_uid != 0 or info.st_mode & 0o077 or not kind(info.st_mode):
        raise RuntimeError('Protected root-owned regular file/directory required')
    return path


CLIENT_FILES = ('ca.pem', 'client/ops.pem', 'client/ops-key.pem')


def client_file(path):
    path = Path(path)
    info = path.lstat()
    if (path.is_symlink() or not stat.S_ISREG(info.st_mode) or info.st_uid != 0 or
            (info.st_mode & 0o777, info.st_gid) not in ((0o600, 0), (0o640, 1000))):
        raise RuntimeError('Exact root-owned OPS-readable client file required')
    return path


def share_client_files():
    # Only these individual read-only bind mounts are shared. Their host
    # directories stay root-only; CA/server private keys never become shared.
    for relative in CLIENT_FILES:
        path = client_file(SECRETS/relative)
        os.chown(path, 0, 1000)
        os.chmod(path, 0o640)
        client_file(path)


def safe_env(values):
    lines = []
    for key, value in sorted(values.items()):
        if not re.fullmatch(r'[A-Z][A-Z0-9_]*', key) or not isinstance(value, str) or any(chr(c) in value for c in (0,13,10)):
            raise ValueError('Invalid protected environment entry')
        # systemd EnvironmentFile, not shell syntax: $ and % are literal here.
        escaped = value.replace(chr(92),chr(92)*2).replace(chr(34),chr(92)+chr(34))
        lines.append(key + '="' + escaped + '"')
    return (chr(10).join(lines)+chr(10)).encode()


def write_new(path, raw, mode=0o600):
    descriptor = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, mode)
    with os.fdopen(descriptor, 'wb') as output:
        output.write(raw)
        output.flush()
        os.fsync(output.fileno())
    os.chmod(path, mode)


def source_url(raw, host):
    url = urllib.parse.urlsplit(raw)
    if url.scheme not in ('postgres', 'postgresql') or url.path != '/newapi' or not url.username or not url.password:
        raise ValueError('Exact existing domestic PostgreSQL source required')
    if url.fragment or not ipaddress.ip_address(host).is_private:
        raise ValueError('Private source database required')
    params = dict(urllib.parse.parse_qsl(url.query))
    allowed = {'postgres', 'new-api-seedance-postgres-1', host}
    if params.get('host', url.hostname) not in allowed:
        raise ValueError('Unexpected source database host')
    params.update(host=host, port='5432', application_name='domestic_commission_source',
                  connect_timeout='5', statement_timeout='6000', lock_timeout='500')
    return urllib.parse.urlunsplit((url.scheme, url.netloc, url.path, urllib.parse.urlencode(params), ''))


def unit(binary, envfile, title, args='', stop=20):
    for value in (str(binary), str(envfile)):
        if not re.fullmatch(r'/[A-Za-z0-9_./-]+', value):
            raise ValueError('Fixed protected service paths required')
    if args not in ('', 'consume-domestic-commission'):
        raise ValueError('Exact source/lane command required')
    state = ('StateDirectory=domestic-commission-selected\n'
             'WorkingDirectory=/var/lib/domestic-commission-selected\n'
             'ReadWritePaths=/var/lib/domestic-commission-selected\n') if args else ''
    return f'''[Unit]
Description={title}
After=network-online.target docker.service
Wants=network-online.target
Requires=docker.service

[Service]
Type=simple
User=root
Group=root
EnvironmentFile={envfile}
ExecStart={binary}{(' ' + args) if args else ''}
KillSignal=SIGTERM
TimeoutStopSec={stop}
Restart=on-failure
RestartSec=10
CPUQuota=10%
Nice=10
MemoryMax=256M
TasksMax=64
LimitNOFILE=256
NoNewPrivileges=true
PrivateTmp=true
ProtectSystem=strict
{state}UMask=0077
ProtectHome=true
ProtectKernelTunables=true
ProtectKernelModules=true
ProtectControlGroups=true
RestrictSUIDSGID=true
RestrictAddressFamilies=AF_INET AF_INET6 AF_UNIX
CapabilityBoundingSet=
LockPersonality=true
StandardOutput=journal
StandardError=journal

[Install]
WantedBy=multi-user.target
'''.encode()


def environment(node):
    values = dict(x.split('=', 1) for x in node['Config']['Env'] if '=' in x)
    if values.get('OPS_GATEWAY_ID') not in (None, GATEWAY):
        raise ValueError('Source runtime belongs to another gateway')
    return values


def ops_payload(source, name):
    if name not in ('tokenops-finance-22463f3ce-blue', 'tokenops-finance-22463f3ce-green'):
        raise ValueError('Exact new finance candidate name required')
    config, host = copy.deepcopy(source['Config']), copy.deepcopy(source['HostConfig'])
    if config.get('User') != 'ops':
        raise ValueError('Reviewed unprivileged OPS identity required')
    values = environment(source)
    if config.get('Entrypoint') != ['/app/ops'] or config.get('Cmd') not in (None, []) or host.get('PortBindings') or host.get('Mounts'):
        raise ValueError('Unexpected original OPS runtime')
    for key in ('OPS_CORE_COLLECTOR', 'OPS_NOTIFY', 'OPS_CATALOG_REFRESH', 'OPS_STATION_WARMER'):
        if values.get(key) != '0':
            raise ValueError('Original OPS background roles are not disabled')
    if any(values.get(k, '0') != '0' for k in ('OPS_DOMESTIC_COMMISSION_WITHDRAWALS_ENABLED', 'OPS_DOMESTIC_COMMISSION_RECOVERY_ENABLED')):
        raise ValueError('Original OPS finance capability must remain closed')
    target = '/opt/new-api/releases/cn-commission-20261212/ops:/app/ops:ro'
    binds = host.get('Binds') or []
    if binds.count(target) != 1:
        raise ValueError('Immutable reviewed OPS binary bind required')
    if any(len(x.split(':')) < 3 or x.split(':')[1].startswith('/run/domestic-commission') for x in binds):
        raise ValueError('Unexpected certificate mount')
    host['Binds'] = binds + [str(SECRETS/'ca.pem') + ':/run/domestic-commission/ca.pem:ro',
                            str(SECRETS/'client/ops.pem') + ':/run/domestic-commission/ops.pem:ro',
                            str(SECRETS/'client/ops-key.pem') + ':/run/domestic-commission/ops-key.pem:ro']
    values.update(OPS_DOMESTIC_COMMISSION_WITHDRAWALS_ENABLED='1', OPS_DOMESTIC_COMMISSION_RECOVERY_ENABLED='1',
                  OPS_DOMESTIC_COMMISSION_TENANT=TENANT, OPS_DOMESTIC_COMMISSION_SOURCE_URL='https://172.19.0.1:18443',
                  OPS_DOMESTIC_COMMISSION_SOURCE_CA_FILE='/run/domestic-commission/ca.pem',
                  OPS_DOMESTIC_COMMISSION_CERT_FILE='/run/domestic-commission/ops.pem',
                  OPS_DOMESTIC_COMMISSION_KEY_FILE='/run/domestic-commission/ops-key.pem')
    config.update(Hostname=name, Image=source['Image'], Env=[k+'='+v for k, v in values.items()],
                  Labels={**config.get('Labels', {}), 'release.scope': 'domestic-commission-finance-candidate',
                          'org.opencontainers.image.revision': OPS_REVISION})
    config.pop('Domainname', None)
    host.update(RestartPolicy={'Name': 'no', 'MaximumRetryCount': 0}, NanoCpus=250000000, CpuShares=128)
    return {**config, 'HostConfig': host, 'NetworkingConfig': {'EndpointsConfig': {network: {} for network in source['NetworkSettings']['Networks']}}}


def lane_environment(original, database_host):
    values = environment(original)
    if values.get('OPS_GATEWAY_ID') != GATEWAY:
        raise ValueError('Exact domestic Hub source required')
    values['SQL_DSN'] = source_url(values['SQL_DSN'], database_host)
    values.update(AGENCY_HUB_COMMISSION_PROCESSING_ENABLED='false', AGENCY_COMMISSION_PROCESSING_ENABLED='false',
                  AGENCY_HUB_FACT_PROJECTION_ENABLED='true', AGENCY_FACT_PROJECTION_ENABLED='true',
                  AGENCY_HUB_WITHDRAWALS_ENABLED='false', AGENCY_WITHDRAWALS_ENABLED='false',
                  AGENCY_HUB_INSTANCE_ID='cn-domestic-commission-selected-20261213',
                  AGENCY_HUB_AUTO_MIGRATE='false', NODE_TYPE='slave', GOMAXPROCS='1',
                  SQL_MAX_IDLE_CONNS='1', SQL_MAX_OPEN_CONNS='1',
                  AGENCY_DOMESTIC_COMMISSION_PLAN_ENABLED='false')
    for key in tuple(values):
        if key.startswith('AGENCY_COMMISSION_SOURCE_'):
            values.pop(key)
    return values


def require_manifest(value):
    if value.get('scope') != 'domestic-commission-finance-candidates' or value.get('tenant') != TENANT or value.get('opsRevision') != OPS_REVISION:
        raise ValueError('Exact domestic commission candidate scope required')
    for key, size in (('gatewayRevision', 40), ('sdkSha256', 64), ('databaseId', 64)):
        if not re.fullmatch(r'[0-9a-f]{'+str(size)+'}', value.get(key, '')):
            raise ValueError('Exact immutable candidate versions required')
    for role, name in (('gateway', 'cn-gateway-commission-2e3c39963-blue'), ('hub', 'cn-agency-d8ace7402-worker')):
        if value.get(role, {}).get('source') != name or not re.fullmatch(r'[0-9a-f]{64}', value[role].get('id', '')):
            raise ValueError('Explicit serving source identity required')
    if value.get('ops', {}).get('sources') != ['tokenops-commission-22463f3ce-blue', 'tokenops-commission-22463f3ce-green']:
        raise ValueError('Exact current OPS source slots required')
    ids = value['ops'].get('ids')
    if not isinstance(ids, list) or len(ids) != 2 or any(not re.fullmatch(r'[0-9a-f]{64}', x) for x in ids):
        raise ValueError('Exact OPS container identities required')
    if value.get('publicProbes') != ['https://gateway.nexus-reach.com/api/status', 'https://ops.nexus-reach.com/healthz']:
        raise ValueError('Exact public readiness probes required')
    return value


class Preparation:
    def __init__(self, runtime, manifest):
        self.r, self.m = runtime, manifest

    def original(self, role, color=0):
        source = self.m[role]['sources'][color] if role == 'ops' else self.m[role]['source']
        expected = self.m[role]['ids'][color] if role == 'ops' else self.m[role]['id']
        node = self.r.inspect(source)
        if node['Id'] != expected or not node['State']['Running'] or node.get('RestartCount', 0):
            raise RuntimeError('Original serving runtime identity/state drift')
        return node

    def artifact(self, name):
        path = ROOT/name
        info = path.lstat()
        if not stat.S_ISREG(info.st_mode) or path.is_symlink() or info.st_uid != 0 or info.st_mode & 0o022 or sha(path.read_bytes()) != self.m['artifacts'][name]:
            raise RuntimeError('Immutable committed artifact mismatch')
        return path

    def db_host(self):
        node = self.r.inspect('new-api-seedance-postgres-1')
        if node['Id'] != self.m['databaseId'] or node['State']['Health']['Status'] != 'healthy':
            raise RuntimeError('Gateway database identity/readiness drift')
        return node['NetworkSettings']['Networks']['new-api-seedance_backend']['IPAddress']

    def sql(self, text, ops=True):
        container, user, database = ('tokenops-pg', 'ops', 'ops') if ops else ('new-api-seedance-postgres-1', 'newapi', 'newapi')
        statement = "BEGIN READ ONLY;SET LOCAL statement_timeout='1000ms';SET LOCAL lock_timeout='80ms';"+text+';COMMIT;'
        return self.r.run(['docker','exec','-i',container,'psql','-XwqAt','-v','ON_ERROR_STOP=1','-U',user,'-d',database], statement.encode(), timeout=5).decode().strip()

    def closed(self):
        if self.sql('SELECT count(*) FROM agency_domestic_commission_writers') != '0':
            raise RuntimeError('Writer already granted: initial preparation no longer applies')
        for table in ('agency_hub_domestic_commission_claims', 'agency_hub_domestic_commission_plans'):
            if self.sql('SELECT count(*) FROM '+table, False) != '0':
                raise RuntimeError('Selected facts exist: live-order handoff required')

    def openssl(self, args):
        self.r.check(increase=True)
        return self.r.run(['openssl', *map(str, args)], timeout=15)

    def certificates(self):
        for folder in (SECRETS, SECRETS/'server', SECRETS/'client'):
            protected(folder, True)
        for relative in ('ca.pem','ca-key.pem','server/source.pem','server/source-key.pem','client/ops.pem','client/ops-key.pem'):
            (client_file if relative in CLIENT_FILES else protected)(SECRETS/relative)
        self.openssl(['verify','-CAfile',SECRETS/'ca.pem','-purpose','sslserver','-verify_hostname',SOURCE_DNS,SECRETS/'server/source.pem'])
        self.openssl(['verify','-CAfile',SECRETS/'ca.pem','-purpose','sslclient',SECRETS/'client/ops.pem'])
        fingerprints = {}
        for name, folder, identity in (('source','server','DNS:'+SOURCE_DNS), ('ops','client','URI:'+CLIENT_URI)):
            cert, key = SECRETS/folder/(name+'.pem'), SECRETS/folder/(name+'-key.pem')
            self.openssl(['x509','-in',cert,'-checkend','2592000','-noout'])
            san = self.openssl(['x509','-in',cert,'-noout','-ext','subjectAltName']).decode().splitlines()
            if len(san) != 2 or san[1].strip() != identity:
                raise RuntimeError('Exact source/client service identity required')
            if self.openssl(['x509','-in',cert,'-pubkey','-noout']) != self.openssl(['pkey','-in',key,'-pubout']):
                raise RuntimeError('Service certificate and key mismatch')
            fingerprints[name] = sha(self.openssl(['x509','-in',cert,'-outform','DER']))
        self.r.save('mtls-certificate-ready.json', {'ready':True,'serviceIdentitiesExact':True,'validForAtLeastDays':30,'certificateSha256':fingerprints})

    def secrets(self):
        if SECRETS.exists():
            self.certificates()
            return
        protected(SECRETS.parent, True)
        stage = Path(tempfile.mkdtemp(prefix='.commission-mtls-', dir=SECRETS.parent))
        os.chmod(stage, 0o700)
        try:
            for folder in ('server','client'):
                (stage/folder).mkdir(mode=0o700)
            self.openssl(['req','-x509','-newkey','ed25519','-noenc','-days','365','-subj','/CN=Domestic product commission source CA',
                          '-addext','basicConstraints=critical,CA:TRUE','-addext','keyUsage=critical,keyCertSign,cRLSign',
                          '-keyout',stage/'ca-key.pem','-out',stage/'ca.pem'])
            for name, folder, identity, usage in (('source','server','DNS:'+SOURCE_DNS,'serverAuth'),('ops','client','URI:'+CLIENT_URI,'clientAuth')):
                base = stage/folder/name
                write_new(str(base)+'.ext', (chr(10).join(['basicConstraints=critical,CA:FALSE','keyUsage=critical,digitalSignature','subjectAltName='+identity,'extendedKeyUsage='+usage])+chr(10)).encode())
                self.openssl(['req','-new','-newkey','ed25519','-noenc','-subj','/CN='+name,'-keyout',str(base)+'-key.pem','-out',str(base)+'.csr'])
                self.openssl(['x509','-req','-in',str(base)+'.csr','-CA',stage/'ca.pem','-CAkey',stage/'ca-key.pem','-CAcreateserial','-days','365','-extfile',str(base)+'.ext','-out',str(base)+'.pem'])
                Path(str(base)+'.ext').unlink()
                Path(str(base)+'.csr').unlink()
            for file in stage.rglob('*'):
                if file.is_file():
                    file.chmod(0o600)
            os.rename(stage, SECRETS)
        finally:
            if stage.exists():
                shutil.rmtree(stage)
        self.certificates()

    @staticmethod
    def mtls_probe(port, authenticated):
        tls = ssl.create_default_context(cafile=str(SECRETS/'ca.pem'))
        tls.minimum_version = ssl.TLSVersion.TLSv1_3
        if authenticated:
            tls.load_cert_chain(str(SECRETS/'client/ops.pem'), str(SECRETS/'client/ops-key.pem'))
        with socket.create_connection((SOURCE_HOST,port), timeout=3) as raw:
            with tls.wrap_socket(raw,server_hostname=SOURCE_DNS) as connection:
                connection.sendall((chr(13)+chr(10)).join(['GET /non-business-probe HTTP/1.1','Host: source','Connection: close','','']).encode())
                response = connection.recv(2048)
        return int(response.split(b' ',2)[1]) if response else None

    def source(self, color):
        self.closed()
        self.certificates()
        source = self.original('gateway')
        binary = self.artifact('agency-commission-source')
        service = 'domestic-commission-source-'+color
        envfile, unitfile = ROOT/(service+'.env'), Path('/etc/systemd/system')/(service+'.service')
        if envfile.exists() or unitfile.exists():
            raise RuntimeError('Candidate unit/env exists: compare and resume explicitly')
        with socket.socket() as reserve:
            reserve.bind((SOURCE_HOST,PORTS[color]))
        values = {'SQL_DSN':source_url(environment(source)['SQL_DSN'],self.db_host()),'OPS_GATEWAY_ID':GATEWAY,
                  'AGENCY_COMMISSION_SOURCE_LISTEN_ADDRESS':SOURCE_HOST+':'+str(PORTS[color]),
                  'AGENCY_COMMISSION_SOURCE_CERT_FILE':str(SECRETS/'server/source.pem'),
                  'AGENCY_COMMISSION_SOURCE_KEY_FILE':str(SECRETS/'server/source-key.pem'),
                  'AGENCY_COMMISSION_SOURCE_CLIENT_CA_FILE':str(SECRETS/'ca.pem'),'GOMAXPROCS':'1'}
        write_new(envfile, safe_env(values))
        write_new(unitfile,unit(binary,envfile,'Domestic commission original source '+color),0o644)
        self.r.run(['systemd-analyze','verify',str(unitfile)],timeout=15)
        self.r.run(['systemctl','daemon-reload'])
        self.r.check(increase=True)
        self.r.run(['systemctl','start',service])
        try:
            deadline = time.monotonic()+15
            while time.monotonic()<deadline:
                self.r.check()
                state = self.r.run(['systemctl','show',service,'-p','ActiveState','-p','SubState','-p','NRestarts']).decode()
                if 'NRestarts=0' not in state:
                    raise RuntimeError('Source candidate restarted')
                journal = self.r.run(['journalctl','-u',service,'-n','15','--no-pager','-o','cat']).decode()
                if 'ActiveState=active' in state and 'SubState=running' in state and 'domestic commission source mTLS listener ready' in journal:
                    break
                time.sleep(.2)
            else:
                raise RuntimeError('Source candidate readiness deadline')
            if self.mtls_probe(PORTS[color],True)!=404:
                raise RuntimeError('Exact client source probe failed')
            try:
                result = self.mtls_probe(PORTS[color],False)
            except (ssl.SSLError,ConnectionError):
                result = None
            if result is not None:
                raise RuntimeError('Source accepted missing service certificate')
            self.r.save(service+'-ready.json',{'ready':True,'revision':self.m['gatewayRevision'],'binarySha256':sha(binary.read_bytes()),
                        'service':service,'sourcePort':PORTS[color],'newBusinessEnabled':False,'exactMtlsClient':True,'missingCertificateRefused':True})
        except BaseException:
            # This source was created here and has never been selected by the
            # fixed entry. Never stop an existing/serving source or HTTP node.
            self.r.run(['systemctl','stop',service],timeout=25)
            raise

    def lane(self):
        self.closed()
        binary = self.artifact('agency-hub')
        values = lane_environment(self.original('hub'),self.db_host())
        envfile, unitfile = ROOT/'domestic-commission-selected.env',ROOT/'domestic-commission-selected.service'
        write_new(envfile,safe_env(values))
        content = unit(binary,envfile,'Domestic selected commission fact consumer','consume-domestic-commission',130)
        content = content.replace(b'[Service]\n', b'[Service]\nStateDirectory=domestic-commission-selected\nStateDirectoryMode=0700\nWorkingDirectory=/var/lib/domestic-commission-selected\nReadWritePaths=/var/lib/domestic-commission-selected\n')
        write_new(unitfile, content, 0o644)
        self.r.run(['systemd-analyze','verify',str(unitfile)],timeout=15)
        self.r.save('selected-lane-template-ready.json',{'ready':True,'revision':self.m['gatewayRevision'],'unit':str(unitfile),
                    'unitSha256':sha(unitfile.read_bytes()),'binarySha256':sha(binary.read_bytes()),'started':False,
                    'ordinaryHubUnchanged':True,'requiresSeparateStartAndRecoveryAcceptance':True})

    def ops(self, color):
        self.closed()
        self.certificates()
        gate = ROOT/'fee-indexes-ready.json'
        if sha(gate.read_bytes()) != self.m['ops']['feeIndexReceiptSha256']:
            raise RuntimeError('Fresh fee-index readiness receipt mismatch')
        receipt = json.loads(gate.read_bytes())
        if receipt.get('ready') is not True or not receipt.get('verified') or not all(x.get('present') and x.get('valid') for x in receipt['verified']):
            raise RuntimeError('Fee index gate not ready')
        source = self.original('ops',0 if color=='blue' else 1)
        if self.r.run(['docker','exec',source['Id'],'id','-u']).strip()!=b'1000' or self.r.run(['docker','exec',source['Id'],'id','-g']).strip()!=b'1000':
            raise RuntimeError('Actual OPS UID/GID differs from reviewed client permission')
        share_client_files()
        name = 'tokenops-finance-22463f3ce-'+color
        if name in json.dumps(self.r.config()):
            raise RuntimeError('Candidate already in public ingress')
        binary = Path('/opt/new-api/releases/cn-commission-20261212/ops')
        if sha(binary.read_bytes()) != self.m['ops']['binarySha256']:
            raise RuntimeError('Reviewed OPS binary changed')
        original = self.r.config()
        self.r.check(increase=True)
        created = self.r.docker('POST','/containers/create?name='+name,ops_payload(source,name))
        self.r.check(increase=True)
        self.r.docker('POST','/containers/'+created['Id']+'/start')
        try:
            deadline, writer = time.monotonic()+60,None
            while time.monotonic()<deadline:
                self.r.check()
                node = self.r.inspect(created['Id'])
                if not node['State']['Running'] or node['RestartCount']:
                    raise RuntimeError('OPS finance candidate startup failed')
                raw = self.r.run(['docker','logs','--tail','80',created['Id']]).decode()
                for line in raw.splitlines():
                    try:
                        item = json.loads(line)
                    except ValueError:
                        continue
                    if item.get('msg')=='domestic commission writer candidate' and item.get('tenant')==TENANT:
                        candidate = item.get('writer')
                        if not isinstance(candidate,str) or not re.fullmatch(r'[A-Za-z0-9_-]{20,64}',candidate) or writer is not None and writer!=candidate:
                            raise RuntimeError('Writer candidate ID ambiguous/invalid')
                        writer = candidate
                if node['State'].get('Health',{}).get('Status')=='healthy' and writer:
                    break
                time.sleep(.5)
            else:
                raise RuntimeError('OPS candidate readiness deadline')
            address = node['NetworkSettings']['Networks']['new-api-seedance_edge']['IPAddress']
            with urllib.request.urlopen('http://'+address+':8765/healthz',timeout=4) as response:
                if response.status!=200:
                    raise RuntimeError('OPS direct health failed')
            path = '/api/v1/tenant/'+TENANT+'/agency-center/domestic-commission/agencies/nonexistent/withdrawals/capability'
            try:
                urllib.request.urlopen('http://'+address+':8765'+path,timeout=4)
            except urllib.error.HTTPError as err:
                if err.code!=401:
                    raise RuntimeError('OPS capability must require a session') from None
            else:
                raise RuntimeError('OPS anonymous finance access accepted')
            if self.r.config()!=original:
                raise RuntimeError('Ingress changed while building candidate')
            self.closed()
            self.r.save(name+'-ready.json',{'ready':True,'containerId':created['Id'],'writer':writer,'revision':OPS_REVISION,
                        'binarySha256':sha(binary.read_bytes()),'zeroPublicTraffic':True,'writerGranted':False,
                        'unauthenticatedFinanceDenied':True,'sourceServiceConfigured':True})
        except BaseException:
            node, ingress = self.r.inspect(created['Id']),json.dumps(self.r.config())
            addresses = [v.get('IPAddress') for v in node['NetworkSettings']['Networks'].values() if v.get('IPAddress')]
            if name not in ingress and all(x not in ingress for x in addresses):
                self.r.docker('POST','/containers/'+created['Id']+'/stop?t=20')
            self.r.save(name+'-failed.json',{'containerId':created['Id'],'retainedForReview':True,'publicRouteChangedByTool':False})
            raise


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('phase',choices=PHASES)
    parser.add_argument('--color',choices=('blue','green'),default='blue')
    parser.add_argument('--manifest',type=Path,required=True)
    parser.add_argument('--manifest-sha256',required=True)
    parser.add_argument('--execute',action='store_true')
    args = parser.parse_args()
    if os.geteuid()!=0 or args.manifest.parent!=ROOT or not args.execute:
        raise SystemExit('Coordinator review, exact release path and explicit execution required')
    os.umask(0o077)
    raw = protected(args.manifest).read_bytes()
    if sha(raw)!=args.manifest_sha256:
        raise SystemExit('Reviewed manifest digest mismatch')
    manifest = require_manifest(json.loads(raw))
    if sha(SDK.read_bytes())!=manifest['sdkSha256']:
        raise SystemExit('Reviewed release SDK changed')
    spec = importlib.util.spec_from_file_location('commission_release',SDK)
    module = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(module)
    runtime = module.Runtime(ROOT,manifest)
    action = Preparation(runtime,manifest)
    import fcntl
    with contextlib.ExitStack() as stack:
        for name in ('.gateway-blue-green.lock','.ops-blue-green.lock','.agency-blue-green.lock'):
            lock = stack.enter_context((Path('/opt/new-api/deploy')/name).open('a'))
            fcntl.flock(lock,fcntl.LOCK_EX|fcntl.LOCK_NB)
        with runtime.guard():
            runtime.check(increase=True)
            if args.phase=='prepare-secrets':
                action.secrets()
            elif args.phase=='source-candidate':
                action.source(args.color)
            elif args.phase=='lane-candidate':
                action.lane()
            else:
                action.ops(args.color)
    print(json.dumps({'phase':args.phase,'color':args.color,'candidatePreparationCompleted':True,'routingChanged':False,'writerGranted':False}))


if __name__=='__main__':
    try:
        main()
    except Exception as exc:
        # Existing SDK stores protected diagnostics. Do not print DB, TLS or
        # arbitrary service errors to the operator transcript.
        print('Candidate preparation refused: '+type(exc).__name__)
        raise SystemExit(1)
