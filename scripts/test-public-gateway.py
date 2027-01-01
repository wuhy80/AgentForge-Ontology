"""Exercise the actual public Nginx config against synthetic local upstreams.

Requires Docker, nginx:stable-alpine, Go 1.26.10 and OpenSSL. No production endpoint,
credential, trusted certificate store or database is used.
"""
import argparse
import hashlib
import http.client
import json
import os
from pathlib import Path
import shutil
import ssl
import subprocess
import tempfile
import time
import uuid


def run(*args, env=None):
    return subprocess.check_output(args, text=True, stderr=subprocess.STDOUT, env=env).strip()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--openssl', default=shutil.which('openssl') or r'C:\Program Files\Git\usr\bin\openssl.exe')
    args = parser.parse_args()
    root = Path(__file__).resolve().parents[1]
    review = root / '.cache/security-review'
    review.mkdir(parents=True, exist_ok=True)
    name = 'ontology-gateway-test-' + uuid.uuid4().hex[:10]
    started = False
    with tempfile.TemporaryDirectory(prefix='gateway-', dir=review) as temp:
        temp = Path(temp).resolve()
        assert temp.is_relative_to(review.resolve())
        run(args.openssl, 'req', '-x509', '-newkey', 'rsa:2048', '-nodes', '-days', '1',
            '-subj', '/CN=localhost', '-keyout', str(temp / 'server.key'), '-out', str(temp / 'server.crt'))
        config = (root / 'deploy/single-host/nginx.conf').read_text(encoding='utf-8')
        (temp / 'nginx.conf').write_text(config, encoding='utf-8')
        # A real HTTP upstream must return 200 so Nginx's handling of
        # conditional writes is exercised without a synthetic 201 shortcut.
        (temp / 'main.go').write_text(r'''package main

import (
    "crypto/sha256"
    "encoding/hex"
    "encoding/json"
    "io"
    "log"
    "net"
    "net/http"
)

func main() {
    handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
        digest := sha256.New()
        if _, err := io.Copy(digest, r.Body); err != nil {
            w.WriteHeader(http.StatusBadRequest)
            return
        }
        w.Header().Set("Content-Type", "application/json")
        w.Header().Set("ETag", "\"new-etag\"")
        w.Header().Set("X-Review-Match", r.Header.Get("If-Match"))
        w.Header().Set("X-Review-None-Match", r.Header.Get("If-None-Match"))
        w.WriteHeader(http.StatusOK)
        json.NewEncoder(w).Encode(map[string]string{
            "path": r.URL.RequestURI(), "method": r.Method, "host": r.Host,
            "bodyHash": hex.EncodeToString(digest.Sum(nil)), "contentType": r.Header.Get("Content-Type"),
            "client": r.Header.Get("X-Real-IP"), "tenant": r.Header.Get("X-Tenant-ID"),
            "user": r.Header.Get("X-User-ID"), "roles": r.Header.Get("X-Roles"),
            "authorization": r.Header.Get("Authorization"), "cookie": r.Header.Get("Cookie"),
            "csrf": r.Header.Get("X-CSRF-Token"), "origin": r.Header.Get("Origin"),
            "idempotency": r.Header.Get("Idempotency-Key"),
            "mcpVersion": r.Header.Get("MCP-Protocol-Version"),
            "requestId": r.Header.Get("X-Request-ID"),
        })
    })
    var listeners []net.Listener
    for _, address := range []string{"127.0.0.1:18080", "127.0.0.1:18081", "127.0.0.1:18082", "127.0.0.1:18083", "127.0.0.1:18084"} {
        listener, err := net.Listen("tcp", address)
        if err != nil {
            log.Fatal(err)
        }
        listeners = append(listeners, listener)
    }
    for _, listener := range listeners {
        go func() { log.Fatal(http.Serve(listener, handler)) }()
    }
    select {}
}
''', encoding='utf-8')
        build_env = dict(os.environ, GOTOOLCHAIN='go1.26.10', GOWORK='off', CGO_ENABLED='0',
                         GOOS='linux', GOARCH='amd64', GOCACHE=str(root / '.cache/go-build'))
        run('go', 'build', '-trimpath', '-o', str(temp / 'upstream'), str(temp / 'main.go'), env=build_env)
        mounts = [
            (temp / 'nginx.conf', '/etc/nginx/conf.d/default.conf'),
            (temp / 'upstream', '/review/upstream'),
            (temp, '/etc/agentforge-ontology/tls'),
            (root / 'deploy/single-host/security-headers.conf', '/etc/agentforge-ontology/nginx-security-headers.conf'),
            (root / 'deploy/single-host/proxy-headers.conf', '/etc/agentforge-ontology/nginx-proxy-headers.conf'),
        ]
        command = ['docker', 'run', '-d', '--name', name, '-p', '127.0.0.1::30011', '--entrypoint', 'sh']
        for source, destination in mounts:
            assert source.exists(), source
            command += ['--mount', f'type=bind,src={source},dst={destination},readonly']
        command += ['nginx:stable-alpine', '-ec', '/review/upstream & exec nginx -g "daemon off;"']
        try:
            run(*command)
            started = True
            for _ in range(30):
                info = json.loads(run('docker', 'inspect', name))[0]
                if info['NetworkSettings']['Ports'].get('30011/tcp'):
                    break
                if not info['State']['Running']:
                    raise RuntimeError(run('docker', 'logs', name))
                time.sleep(0.1)
            else:
                raise RuntimeError('local gateway did not start')
            run('docker', 'exec', name, 'nginx', '-t')
            port = int(info['NetworkSettings']['Ports']['30011/tcp'][0]['HostPort'])
            context = ssl._create_unverified_context()  # synthetic, loopback-only test certificate
            checks = 0

            def request(method, path, headers=None, body=None):
                connection = http.client.HTTPSConnection('127.0.0.1', port, timeout=8, context=context)
                all_headers = {'Host': '47.100.85.94:30011', **(headers or {})}
                connection.request(method, path, body=body, headers=all_headers)
                response = connection.getresponse()
                raw = response.read()
                status, result_headers = response.status, dict(response.getheaders())
                connection.close()
                try:
                    value = json.loads(raw) if raw else None
                except ValueError as error:
                    raise AssertionError((method, path, status, raw[:200])) from error
                return status, {k.lower(): v for k, v in result_headers.items()}, value

            synthetic = 'SYNTHETIC_MARKER_ONLY'
            headers = {'Authorization': 'Bearer '+synthetic, 'X-Tenant-ID': synthetic,
                       'X-User-ID': synthetic, 'X-Roles': synthetic, 'X-Forwarded-For': '198.51.100.5',
                       'X-Real-IP': '198.51.100.5', 'Cookie': 'ontology_session='+synthetic,
                       'X-CSRF-Token': synthetic, 'Origin': 'https://47.100.85.94:30011',
                       'If-Match': '"'+synthetic+'"', 'Idempotency-Key': synthetic}
            cascade = '/data/schemas/PRIVATE_MODEL/instances/PRIVATE_ROOT/cascade-delete'
            cascade_headers = {**headers, 'Content-Type': 'application/json'}
            for suffix in ('/preview', '', '/status', '/batch/preview', '/batch', '/batch/status'):
                path = cascade + suffix
                payload = {} if suffix.endswith('/preview') else {
                    'idempotencyKey': 'PRIVATE_KEY', 'confirmation': 'PRIVATE_CONFIRMATION'}
                body = json.dumps(payload).encode()
                forwarded = dict(cascade_headers)
                if suffix == '/batch':
                    forwarded['Sec-Fetch-Site'] = 'same-origin'
                status, response_headers, value = request('POST', '/api'+path, forwarded, body)
                assert status == 200 and value['method'] == 'POST' and value['path'] == path, (path, status)
                assert value['bodyHash'] == hashlib.sha256(body).hexdigest() and value['contentType'] == 'application/json', path
                assert response_headers.get('x-review-match') == headers['If-Match'], path
                assert response_headers.get('cache-control') == 'no-store', path
                assert value['cookie'] == headers['Cookie'] and value['csrf'] == synthetic and value['origin'] == headers['Origin'], path
                assert all(value[key] == '' for key in ['authorization', 'tenant', 'user', 'roles']), path
                checks += 1
                for method, denied in [
                    ('POST', '/api/ontoapp-ontology'+path),
                    ('POST', '/api'+path+'/extra'),
                    ('POST', '/api'+path+'/'),
                    *((verb, '/api'+path) for verb in ('GET', 'HEAD', 'OPTIONS', 'PUT', 'PATCH', 'DELETE')),
                ]:
                    status, _, _ = request(method, denied, forwarded)
                    assert status == 404, (method, denied, status)
                    checks += 1
                if suffix.startswith('/batch'):
                    for override in [
                        {'Origin': None}, {'Origin': 'null'}, {'Origin': 'https://other.test'},
                        {'Origin': 'http://47.100.85.94:30011'}, {'Origin': 'https://47.100.85.94'},
                        {'Sec-Fetch-Site': 'cross-site'}, {'Sec-Fetch-Site': 'same-site'},
                        {'Authorization': 'Bearer mcp_'+('a'*64)},
                    ]:
                        denied_headers = {k: v for k, v in {**forwarded, **override}.items() if v is not None}
                        status, response_headers, value = request('POST', '/api'+path, denied_headers, body)
                        assert status == 404 and value['code'] == 'not_found', (path, status)
                        assert response_headers.get('cache-control') == 'no-store', path
                        assert 'PRIVATE_' not in json.dumps(value) and synthetic not in json.dumps(value), path
                        checks += 1
            for method, path, expected_path in [
                ('GET', '/api/metadata/definitions/test?review_marker='+synthetic, '/metadata/definitions/test?review_marker='+synthetic),
                ('GET', '/api/metadata/definitions/test/dependencies?view=draft', '/metadata/definitions/test/dependencies?view=draft'),
                ('POST', '/api/metadata/auth/login', '/metadata/auth/login'),
                ('GET', '/api/data/csv-imports?schemaId=sample', '/data/csv-imports?schemaId=sample'),
                ('GET', '/api/data/csv-imports/aa/failed-chunk', '/data/csv-imports/aa/failed-chunk'),
                ('PUT', '/api/data/csv-imports/aa/pause', '/data/csv-imports/aa/pause'),
                ('PUT', '/api/data/csv-imports/aa/field-binding', '/data/csv-imports/aa/field-binding'),
                ('POST', '/api/ontoapp-ontology/metadata/auth/login', '/metadata/auth/login'),
                ('GET', '/api/ontoapp-ontology/metadata/auth/session', '/metadata/auth/session'),
                ('GET', '/api/ontoapp-ontology/metadata/auth/mention-accounts?prefix=review', '/metadata/auth/mention-accounts?prefix=review'),
                ('GET', '/api/data/schemas/model/instances/record/lifecycle', '/data/schemas/model/instances/record/lifecycle'),
                ('GET', '/api/data/schemas/model/instances/record/history?limit=10', '/data/schemas/model/instances/record/history?limit=10'),
                ('GET', '/api/data/schemas/model/instances/record/history/revision', '/data/schemas/model/instances/record/history/revision'),
                ('POST', '/api/data/schemas/model/instances/record/history/revision/restore', '/data/schemas/model/instances/record/history/revision/restore'),
                ('GET', '/api/ontoapp-ontology/data/schemas/model/instances/record/history?cursor=next', '/data/schemas/model/instances/record/history?cursor=next'),
                ('GET', '/api/ontoapp-ontology/data/schemas/model/instances/record/history/revision', '/data/schemas/model/instances/record/history/revision'),
                ('POST', '/api/ontoapp-ontology/data/schemas/model/instances/record/history/revision/restore', '/data/schemas/model/instances/record/history/revision/restore'),
                ('GET', '/api/data/schemas/model/quality', '/data/schemas/model/quality'),
                ('POST', '/api/data/schemas/model/quality/check', '/data/schemas/model/quality/check'),
                ('GET', '/api/ontoapp-ontology/data/schemas/model/quality', '/data/schemas/model/quality'),
                ('POST', '/api/ontoapp-ontology/data/schemas/model/quality/check', '/data/schemas/model/quality/check'),
                ('POST', '/api/data/schemas/model/import-preview?format=xlsx&sheet=Data', '/data/schemas/model/import-preview?format=xlsx&sheet=Data'),
                ('POST', '/api/data/schemas/model/import-match', '/data/schemas/model/import-match'),
                ('POST', '/api/ontoapp-ontology/data/schemas/model/import-preview?format=csv', '/data/schemas/model/import-preview?format=csv'),
                ('POST', '/api/ontoapp-ontology/data/schemas/model/import-match', '/data/schemas/model/import-match'),
                ('POST', '/api/data/schemas/model/instances/record/lifecycle/transitions', '/data/schemas/model/instances/record/lifecycle/transitions'),
                ('POST', '/api/data/schemas/model/instances/record/lifecycle/runs/run/retry-notification', '/data/schemas/model/instances/record/lifecycle/runs/run/retry-notification'),
                ('POST', '/api/data/schemas/model/instances/record/lifecycle/runs/run/retry-compute', '/data/schemas/model/instances/record/lifecycle/runs/run/retry-compute'),
                ('GET', '/api/ontoapp-ontology/data/schemas/model/instances/record/lifecycle', '/data/schemas/model/instances/record/lifecycle'),
                ('POST', '/api/ontoapp-ontology/data/schemas/model/instances/record/lifecycle/transitions', '/data/schemas/model/instances/record/lifecycle/transitions'),
                ('POST', '/api/ontoapp-ontology/data/schemas/model/instances/record/lifecycle/runs/run/retry-notification', '/data/schemas/model/instances/record/lifecycle/runs/run/retry-notification'),
                ('GET', '/api/ontoapp-ontology/data/inbox/comment-replies?cursor=next', '/data/inbox/comment-replies?cursor=next'),
                ('PUT', '/api/ontoapp-ontology/data/schemas/model/instances/record/comment-replies/reply', '/data/schemas/model/instances/record/comment-replies/reply'),
                ('POST', '/api/data/schemas/model/instances/record/comments', '/data/schemas/model/instances/record/comments'),
                ('PATCH', '/api/data/schemas/model/instances/record/comments/reply', '/data/schemas/model/instances/record/comments/reply'),
                ('GET', '/api/data/schemas/model/instances/record/files/field?fileId=sample', '/data/schemas/model/instances/record/files/field?fileId=sample'),
                ('GET', '/api/ontoapp-ontology/metadata/definitions/test?operation=patch', '/data/schemas/test/form?operation=patch'),
                ('GET', '/api/ontoapp-ontology/metadata/definitions/a%2Db', '/data/schemas/a-b/form'),
                ('GET', '/api/ontoapp-ontology/data/query/context?limit=50', '/data/query/context?limit=50'),
                ('POST', '/api/data/query', '/data/query'),
                ('POST', '/api/data/query/bind', '/data/query/bind'),
                ('POST', '/api/ontoapp-ontology/data/query/bind', '/data/query/bind'),
                ('POST', '/api/data/transactions', '/data/transactions'),
                ('POST', '/api/data/transactions/status', '/data/transactions/status'),
                ('POST', '/api/ontoapp-ontology/data/transactions', '/data/transactions'),
                ('POST', '/api/ontoapp-ontology/data/transactions/status', '/data/transactions/status'),
                ('GET', '/api/data/saved-queries?limit=20', '/data/saved-queries?limit=20'),
                ('POST', '/api/metadata/definitions/model/family-preview', '/metadata/definitions/model/family-preview'),
                ('GET', '/api/metadata/definitions/model/family-publication?planETag='+'a'*64,
                 '/metadata/definitions/model/family-publication?planETag='+'a'*64),
                ('GET', '/api/metadata/help', '/metadata/help'),
                ('POST', '/api/metadata/help/ask', '/metadata/help/ask'),
                ('POST', '/api/metadata/schema-suggestions', '/metadata/schema-suggestions'),
                ('POST', '/api/data/semantic-search', '/data/semantic-search'),
                ('POST', '/api/data/knowledge/ask', '/data/knowledge/ask'),
                ('POST', '/api/data/schemas/model/semantic-index/rebuild', '/data/schemas/model/semantic-index/rebuild'),
                ('POST', '/api/metadata/definitions/model/family-publish', '/metadata/definitions/model/family-publish'),
                ('GET', '/api/metadata/schema-family-publications/operation', '/metadata/schema-family-publications/operation'),
                ('POST', '/api/metadata/schema-family-publications/operation/resume', '/metadata/schema-family-publications/operation/resume'),
                ('GET', '/api/data/saved-queries/query-id', '/data/saved-queries/query-id'),
                ('POST', '/api/data/saved-queries', '/data/saved-queries'),
                ('POST', '/api/data/saved-queries/compile', '/data/saved-queries/compile'),
                ('POST', '/api/data/schemas/model/instances/record/approvals/task/transfer', '/data/schemas/model/instances/record/approvals/task/transfer'),
                ('GET', '/api/data/schemas/model/instances/record/approvals/task/transfers', '/data/schemas/model/instances/record/approvals/task/transfers'),
                ('POST', '/api/data/schemas/model/instances/record/approvals/task/remind', '/data/schemas/model/instances/record/approvals/task/remind'),
                ('POST', '/api/data/schemas/model/instances/record/approvals/task/delegations', '/data/schemas/model/instances/record/approvals/task/delegations'),
                ('GET', '/api/data/schemas/model/instances/record/approvals/task/delegations', '/data/schemas/model/instances/record/approvals/task/delegations'),
                ('POST', '/api/data/schemas/model/instances/record/approvals/task/reminders/stop', '/data/schemas/model/instances/record/approvals/task/reminders/stop'),
                ('PUT', '/api/data/inbox/notifications/approval_reminder/model/record/notice', '/data/inbox/notifications/approval_reminder/model/record/notice'),
                ('PUT', '/api/ontoapp-ontology/data/inbox/notifications/approval_reminder/model/record/notice', '/data/inbox/notifications/approval_reminder/model/record/notice'),
                ('POST', '/api/data/saved-queries/query-id/execute', '/data/saved-queries/query-id/execute'),
                ('PUT', '/api/data/saved-queries/query-id', '/data/saved-queries/query-id'),
                ('PUT', '/api/data/saved-queries/query-id/sharing', '/data/saved-queries/query-id/sharing'),
                ('GET', '/api/data/saved-queries/query-id/snapshot', '/data/saved-queries/query-id/snapshot'),
                ('POST', '/api/data/saved-queries/query-id/snapshot', '/data/saved-queries/query-id/snapshot'),
                ('DELETE', '/api/data/saved-queries/query-id/snapshot', '/data/saved-queries/query-id/snapshot'),
                ('GET', '/api/data/saved-queries/query-id/snapshot/result', '/data/saved-queries/query-id/snapshot/result'),
                ('POST', '/api/data/saved-queries/query-id/replace-field-preview', '/data/saved-queries/query-id/replace-field-preview'),
                ('POST', '/api/data/saved-queries/replace-fields/preview', '/data/saved-queries/replace-fields/preview'),
                ('POST', '/api/data/saved-queries/replace-fields', '/data/saved-queries/replace-fields'),
                ('DELETE', '/api/data/saved-queries/query-id', '/data/saved-queries/query-id'),
                ('GET', '/api/ontoapp-ontology/data/saved-queries', '/data/saved-queries'),
                ('POST', '/api/ontoapp-ontology/data/saved-queries/compile', '/data/saved-queries/compile'),
                ('POST', '/api/ontoapp-ontology/data/saved-queries/query-id/execute', '/data/saved-queries/query-id/execute'),
                ('PUT', '/api/ontoapp-ontology/data/saved-queries/query-id', '/data/saved-queries/query-id'),
                ('DELETE', '/api/ontoapp-ontology/data/saved-queries/query-id', '/data/saved-queries/query-id'),
                ('PATCH', '/api/ontoapp-ontology/data/schemas/model/instances/record', '/data/schemas/model/instances/record'),
                ('POST', '/api/execution/invocations', '/execution/invocations'),
                ('GET', '/api/execution/invocations', '/execution/invocations'),
                ('DELETE', '/api/execution/invocations/example', '/execution/invocations/example'),
                ('GET', '/api/execution/schedules', '/execution/schedules'),
                ('POST', '/api/execution/schedules', '/execution/schedules'),
                ('DELETE', '/api/execution/schedules/example', '/execution/schedules/example'),
                ('GET', '/api/data/sources/source/tables/a%20b', '/data/sources/source/tables/a%20b'),
                ('GET', '/api/ontoapp/workspace', '/api/ontoapp/workspace'),
            ]:
                # Keep route coverage below the shared API limiter budget.
                time.sleep(0.06)
                forwarded_headers = dict(headers)
                status, response_headers, value = request(method, path, forwarded_headers)
                assert status == 200, (method, path, status)
                assert value['path'] == expected_path and value['method'] == method, (path, value['path'])
                assert all(value[key] == '' for key in ['authorization', 'tenant', 'user', 'roles']), path
                assert value['host'] == '47.100.85.94:30011' and value['client'] != '198.51.100.5', path
                assert all(value[key] == headers[header] for key, header in [('cookie','Cookie'),('csrf','X-CSRF-Token'),('origin','Origin'),('idempotency','Idempotency-Key')]), path
                assert response_headers.get('x-review-match', '') == forwarded_headers.get('If-Match', ''), path
                assert value['requestId'] and response_headers.get('cache-control') == 'no-store', path
                checks += 1
            for method, path in [
                ('PATCH', '/api/data/schemas/model/instances/record'),
                ('PUT', '/api/data/links/link/instances/edge/values'),
                ('PUT', '/api/data/links/link/instances/edge/validity'),
                ('PUT', '/api/ontoapp-ontology/data/links/link/instances/edge/validity'),
                ('GET', '/api/data/links/link/write-capabilities'),
                ('GET', '/api/data/links/link/instance-path'),
                ('GET', '/api/data/links/link/order'),
                ('POST', '/api/data/links/link/order'),
                ('POST', '/api/data/search'),
                ('POST', '/api/data/schemas/model/search-index/rebuild'),
                ('PUT', '/api/data/links/link/order'),
                ('PUT', '/api/metadata/definitions/model/draft'),
                ('DELETE', '/api/metadata/definitions/model/draft'),
                ('DELETE', '/api/metadata/admin/policy/draft'),
                ('POST', '/api/metadata/definitions/model/publish'),
                ('GET', '/api/metadata/definitions/model/delete-preview'),
                ('GET', '/api/metadata/definitions/model/storage-recovery?status=active'),
                ('POST', '/api/metadata/definitions/model/storage-recovery?status=disabled'),
                ('DELETE', '/api/metadata/definitions/model'),
                ('DELETE', '/api/metadata/categories/category?previousName=Example'),
                ('DELETE', '/api/metadata/groups/group?previousName=Example'),
            ]:
                status, response_headers, value = request(method, path,
                    {'If-Match': '"old-etag"', 'Content-Type': 'application/json'}, '{}')
                assert status == 200 and value['method'] == method, (method, path, status)
                assert response_headers.get('x-review-match') == '"old-etag"', (method, path)
                assert response_headers.get('etag') == '"new-etag"', (method, path)
                checks += 1
            # Every new mutation is explicitly allowed on both browser aliases.
            # Keep this group separate from the login/shared-bucket assertions.
            for prefix in ['data', 'ontoapp-ontology/data']:
                path = f'/api/{prefix}/schemas/model/instances/record/history/revision/restore'
                status, response_headers, value = request('POST', path,
                    {'If-None-Match': '*', 'Content-Type': 'application/json'}, '{}')
                assert status == 200 and value['path'] == '/data/schemas/model/instances/record/history/revision/restore'
                assert response_headers.get('x-review-none-match') == '*'
                checks += 1
                for suffix in ['upsert', 'bulk-create', 'bulk-update', 'bulk-delete', 'bulk-upsert']:
                    path = f'/api/{prefix}/schemas/model/instances/{suffix}'
                    status, response_headers, value = request('POST', path,
                        {'Content-Type': 'application/json', 'Origin': headers['Origin'],
                         'X-CSRF-Token': synthetic, 'Authorization': 'Bearer '+synthetic}, '{}')
                    assert status == 200 and value['path'] == f'/data/schemas/model/instances/{suffix}', (path, status)
                    assert value['authorization'] == '' and value['csrf'] == synthetic
                    assert response_headers.get('cache-control') == 'no-store'
                    checks += 1
                path = f'/api/{prefix}/schemas/model/write-capabilities'
                status, _, value = request('GET', path)
                assert status == 200 and value['path'] == '/data/schemas/model/write-capabilities'
                checks += 1
            for method, path in [('GET','/api/data/transactions'),('PUT','/api/data/transactions/status'),
                                 ('POST','/api/data/links/link/instances/edge/validity'),
                                 ('POST','/api/data/links/link/instance-path'),
                                 ('GET','/api/data/links/link/instance-path/extra'),
                                 ('GET','/api/ontoapp-ontology/data/links/link/instance-path'),
                                 ('GET','/api/data/links/link/instances/edge/validity'),
                                 ('PUT','/api/data/links/link/instances/edge/validity/private'),
                                 ('PUT','/api/ontoapp-ontology/data/links/link/instances/edge/validity/extra'),
                                 ('POST','/api/data/schemas/model/instances/record/history'),
                                 ('PUT','/api/data/schemas/model/instances/record/history/revision'),
                                 ('DELETE','/api/data/schemas/model/instances/record/history/revision'),
                                 ('GET','/api/data/schemas/model/instances/record/history/revision/restore'),
                                 ('POST','/api/data/schemas/model/instances/record/history/revision/restore/extra'),
                                 ('POST','/api/ontoapp-ontology/data/schemas/model/instances/record/history'),
                                 ('GET','/api/ontoapp-ontology/data/schemas/model/instances/record/history/revision/restore'),
                                 ('PUT','/api/ontoapp-ontology/data/schemas/model/instances/record/history/revision'),
                                 ('POST','/api/data/schemas/model/quality'),
                                 ('GET','/api/data/schemas/model/quality/check'),
                                 ('PUT','/api/data/schemas/model/quality/check'),
                                 ('DELETE','/api/data/schemas/model/quality'),
                                 ('POST','/api/data/schemas/model/quality/check/extra'),
                                 ('POST','/api/ontoapp-ontology/data/schemas/model/quality'),
                                 ('GET','/api/ontoapp-ontology/data/schemas/model/quality/check'),
                                 ('POST','/api/ontoapp-ontology/data/schemas/model/quality/check/extra'),
                                 ('GET','/api/data/schemas/model/import-preview'),
                                 ('PUT','/api/data/schemas/model/import-preview'),
                                 ('POST','/api/data/schemas/model/import-preview/private'),
                                 ('GET','/api/data/schemas/model/import-match'),
                                 ('DELETE','/api/data/schemas/model/import-match'),
                                 ('POST','/api/data/schemas/model/import-match/private'),
                                 ('GET','/api/ontoapp-ontology/data/schemas/model/import-preview'),
                                 ('POST','/api/ontoapp-ontology/data/schemas/model/import-match/private'),
                                 ('GET','/api/data/csv-imports/aa/pause'),('POST','/api/data/csv-imports/aa/pause'),
                                 ('PUT','/api/data/csv-imports/aa/pause/extra'),
                                 ('GET','/api/data/csv-imports/aa/field-binding'),('PUT','/api/data/csv-imports/aa/field-binding/extra'),
                                 ('POST','/api/metadata/definitions/model/dependencies'),
                                 ('GET','/api/data/schemas/model/instances/record/lifecycle/runs/run/retry-notification'),
                                 ('GET','/api/data/schemas/model/instances/record/lifecycle/runs/run/retry-compute'),
                                 ('POST','/api/ontoapp-ontology/data/schemas/model/instances/record/lifecycle/runs/run/retry-compute'),
                                 ('POST','/api/execution/internal/lifecycle-computations'),
                                 ('POST','/internal/lifecycle-computations'),
                                 ('POST','/internal/execution/lifecycle-record'),
                                 ('POST','/internal/identity/approval-candidates'),
                                 ('POST','/internal/schema-families/prepare'),
                                 ('POST','/api/data/internal/schema-families/activate'),
                                 ('POST','/api/ontoapp-ontology/metadata/definitions/model/family-publish'),
                                 ('GET','/api/metadata/definitions/model/family-preview'),
                                 ('POST','/api/metadata/definitions/model/family-publication'),
                                 ('GET','/api/ontoapp-ontology/metadata/definitions/model/family-publication'),
                                 ('POST','/api/metadata/help'),
                                 ('GET','/api/metadata/help/ask'),
                                 ('PUT','/api/metadata/help/ask'),
                                 ('POST','/api/metadata/help/ask/extra'),
                                 ('POST','/api/ontoapp-ontology/metadata/help/ask'),
                                 ('GET','/api/metadata/schema-suggestions'),
                                 ('POST','/api/metadata/schema-suggestions/extra'),
                                 ('POST','/api/ontoapp-ontology/metadata/schema-suggestions'),
                                 ('GET','/api/data/semantic-search'),
                                 ('GET','/api/data/knowledge/ask'),
                                 ('POST','/api/data/knowledge/ask/extra'),
                                 ('POST','/api/ontoapp-ontology/data/knowledge/ask'),
                                 ('DELETE','/api/metadata/schema-family-publications/operation'),
                                 ('POST','/api/data/internal/execution/lifecycle-record'),
                                 ('POST','/api/ontoapp-ontology/data/schemas/model/instances/record/approvals/task/transfer'),
                                 ('GET','/api/ontoapp-ontology/data/schemas/model/instances/record/approvals/task/transfers'),
                                 ('POST','/api/ontoapp-ontology/data/schemas/model/instances/record/approvals/task/remind'),
                                 ('POST','/api/ontoapp-ontology/data/schemas/model/instances/record/approvals/task/delegations'),
                                 ('GET','/api/ontoapp-ontology/data/schemas/model/instances/record/approvals/task/delegations'),
                                 ('POST','/api/ontoapp-ontology/data/schemas/model/instances/record/approvals/task/reminders/stop'),
                                 ('POST','/api/ontoapp-ontology/data/internal/execution/lifecycle-record'),
                                 ('POST','/api/ontoapp-ontology/data/schemas/model/instances/record/lifecycle/runs/run'),
                                 ('POST','/api/metadata/definitions/model/delete-preview'),
                                 ('DELETE','/api/metadata/definitions/model/storage-recovery'),
                                 ('GET','/api/ontoapp-ontology/metadata/definitions/model/storage-recovery'),
                                 ('POST','/api/ontoapp-ontology/metadata/definitions/model/storage-recovery'),
                                 ('DELETE','/api/ontoapp-ontology/metadata/definitions/model/draft'),
                                 ('DELETE','/api/ontoapp-ontology/metadata/admin/policy/draft'),
                                 ('DELETE','/api/metadata/admin/policy'),
                                 ('DELETE','/api/ontoapp-ontology/metadata/definitions/model'),
                                 ('DELETE','/api/ontoapp-ontology/metadata/categories/category'),
                                 ('DELETE','/api/ontoapp-ontology/metadata/groups/group'),
                                 ('GET','/api/ontoapp-ontology/metadata/definitions/model/delete-preview'),
                                 ('GET','/internal/definitions/model/execution-impact'),
                                 ('GET','/api/internal/definitions/model/execution-impact'),
                                 ('GET','/api/execution/internal/definitions/model/execution-impact'),
                                 ('GET','/api/ontoapp-ontology/metadata/definitions/model/dependencies'),
                                 ('GET','/api/data/query/bind'),('PUT','/api/data/query/bind'),
                                 ('POST','/api/data/query/bind/execute'),('GET','/api/ontoapp-ontology/data/query/bind'),
                                 ('DELETE','/api/data/saved-queries'),('PATCH','/api/data/saved-queries/query-id'),
                                 ('GET','/api/data/saved-queries/query-id/execute'),('POST','/api/data/saved-queries/query-id'),
                                 ('GET','/api/ontoapp-ontology/data/saved-queries/query-id/execute'),
                                 ('POST','/api/data/transactions/unknown'),('POST','/internal/execution/transactions'),
                                 ('POST','/api/data/internal/execution/transactions'),('DELETE','/api/data/query'),('GET','/api/metadata/auth/unknown'),
                                 ('GET','/api/ontoapp-ontology/metadata/admin/users'),('GET','/api/execution/unknown'),
                                 ('POST','/api/data/schemas/model/instances/bulk-execute'),
                                 ('PUT','/api/data/schemas/model/instances/bulk-update'),
                                 ('POST','/api/data/../../internal/identity/session'),
                                 ('POST','/api/data/%2e%2e/%2e%2e/internal/identity/session'),
                                 ('GET','/api/%64ata/query/context')]:
                status, _, _ = request(method, path)
                assert status == 404, (method, path, status)
                checks += 1
            mcp = {'Authorization':'Bearer mcp_'+('a'*64), 'MCP-Protocol-Version':'2026-07-28'}
            status, _, value = request('POST','/mcp',mcp)
            assert status == 200 and value['authorization'] == mcp['Authorization'] and value['mcpVersion'] == mcp['MCP-Protocol-Version']
            status, _, value = request('POST','/mcp',{'Authorization':'Bearer '+synthetic})
            assert status == 200 and value['authorization'] == ''
            status, _, value = request('GET', '/api/metadata/auth/session', {'Authorization': mcp['Authorization']})
            assert status == 200 and value['authorization'] == mcp['Authorization']
            status, _, value = request('GET', '/api/ontoapp-ontology/metadata/auth/session', {'Authorization': mcp['Authorization']})
            assert status == 200 and value['authorization'] == ''
            checks += 4
            # Oversized declared length must fail before reading the body.
            status, response_headers, value = request('POST','/api/data/query',{'Content-Length':str(9<<20)})
            assert status == 413 and value['code'] == 'request_too_large' and response_headers.get('cache-control') == 'no-store'
            checks += 1
            # Different host/port cannot reach any upstream.
            try:
                request('GET','/api/data/query/context',{'Host':'attacker.test'})
            except http.client.RemoteDisconnected:
                checks += 1
            else:
                raise AssertionError('untrusted Host accepted')
            # Both public login prefixes share the same edge bucket. Previous
            # requests stay below the global burst; separate login buckets
            # would incorrectly admit all of these requests.
            login_statuses = []
            # The mutation route matrix can exhaust the unrelated global burst.
            time.sleep(1.5)
            for prefix in ['metadata'] * 6 + ['ontoapp-ontology/metadata'] * 6:
                status, response_headers, value = request('POST',f'/api/{prefix}/auth/login')
                login_statuses.append(status)
                if status == 429:
                    assert value['code'] == 'service_busy' and response_headers.get('retry-after') == '1'
            assert login_statuses[:6] == [200] * 6 and 429 in login_statuses[6:], login_statuses
            checks += 1
            logs = run('docker','exec',name,'cat','/var/log/nginx/ontology-access.log')
            assert all(marker not in logs for marker in (
                synthetic, 'PRIVATE_', 'review_marker', '/api/', 'cascade-delete', 'confirmation', 'idempotencyKey'))
            assert logs.strip(), 'privacy access log missing'
            checks += 1
            print(json.dumps({'checks':checks,'nginx':'passed','privacyLog':'passed','productionContacted':False}))
        finally:
            if started:
                run('docker','rm','-f',name)


if __name__ == '__main__':
    main()
