#!/usr/bin/env python3
"""Render a reviewable deployment. Never invokes kubectl or deploys a NAS."""
import argparse
import json
import os
from pathlib import Path
import re
from urllib.parse import urlsplit

def https_origin(value):
    u = urlsplit(value)
    if u.scheme != 'https' or not u.hostname or u.username or u.password or u.path not in ('', '/') or u.query or u.fragment:
        raise argparse.ArgumentTypeError('HTTPS origin required')
    return value.rstrip('/')

def name(value):
    if not re.fullmatch(r'[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?', value):
        raise argparse.ArgumentTypeError('Kubernetes DNS label required')
    return value

def pinned_image(value):
    if not re.fullmatch(r'[a-zA-Z0-9./:_-]+@sha256:[a-f0-9]{64}', value):
        raise argparse.ArgumentTypeError('Image must include a sha256 digest')
    return value

def resource(kind, name, spec=None):
    r = {'apiVersion': 'v1', 'kind': kind, 'metadata': {'name': name, 'namespace': 'kydrive'}}
    if spec is not None: r['spec'] = spec
    return r

def pvc(n, storage, size):
    return resource('PersistentVolumeClaim', n, {'accessModes': ['ReadWriteOnce'], 'storageClassName': storage, 'resources': {'requests': {'storage': size}}})

def deployment(n, image, env, mounts, volumes, port):
    pod = {'nodeSelector': {'kubernetes.io/arch': 'amd64'}, 'terminationGracePeriodSeconds': 1210, 'containers': [{'name': n, 'image': image, 'ports': [{'containerPort': port}], 'env': [{'name': k, 'value': v} for k,v in env.items()], 'volumeMounts': mounts, 'resources': {'requests': {'cpu': '500m', 'memory': '256Mi'}, 'limits': {'memory': '1Gi'}}, 'readinessProbe': {'httpGet': {'path': '/readyz', 'port': port}, 'initialDelaySeconds': 5, 'periodSeconds': 1}, 'livenessProbe': {'httpGet': {'path': '/livez', 'port': port}, 'initialDelaySeconds': 30}}], 'volumes': volumes}
    pod['securityContext'] = {'runAsNonRoot': True, 'runAsUser': 1000, 'runAsGroup': 1000, 'fsGroup': 1000}
    # The drive writes only to its mounted volumes and /tmp (Restic packs, SQLite temp files).
    c = pod['containers'][0]
    c['securityContext'] = {'allowPrivilegeEscalation': False, 'capabilities': {'drop': ['ALL']}, 'seccompProfile': {'type': 'RuntimeDefault'}, 'readOnlyRootFilesystem': True}
    c['volumeMounts'] = mounts + [{'name': 'tmp', 'mountPath': '/tmp'}]
    pod['volumes'] = volumes + [{'name': 'tmp', 'emptyDir': {}}]
    d = resource('Deployment', n, {'replicas': 1, 'strategy': {'type': 'Recreate'}, 'selector': {'matchLabels': {'app': n}}, 'template': {'metadata': {'labels': {'app': n}}, 'spec': pod}})
    d['apiVersion'] = 'apps/v1'
    return d

def expose(n, origin, port, ingress_class):
    s = resource('Service', n, {'selector': {'app': n}, 'ports': [{'port': 80, 'targetPort': port}]})
    host = urlsplit(origin).hostname
    ing = resource('Ingress', n, {'ingressClassName': ingress_class, 'tls': [{'hosts': [host], 'secretName': n+'-tls'}], 'rules': [{'host': host, 'http': {'paths': [{'path': '/', 'pathType': 'Prefix', 'backend': {'service': {'name': n, 'port': {'number': 80}}}}]}}]})
    ing['apiVersion'] = 'networking.k8s.io/v1'
    ing['metadata']['annotations'] = {'nginx.ingress.kubernetes.io/proxy-read-timeout': '3600', 'nginx.ingress.kubernetes.io/proxy-send-timeout': '3600', 'nginx.ingress.kubernetes.io/proxy-body-size': '129m'}
    return [s, ing]

def render(a):
    output = Path(a.output)
    if output.exists() and any(output.iterdir()): raise ValueError('Output directory must be empty')
    output.mkdir(mode=0o700, parents=True, exist_ok=True); output.chmod(0o700)
    ns = {'apiVersion': 'v1', 'kind': 'Namespace', 'metadata': {'name': 'kydrive'}}
    items = [ns, pvc('drive-data', a.storage_class, '100Gi'), pvc('drive-capsules', a.storage_class, '10Gi')]
    env = {'KY_APP_NAME': 'KyDrive', 'KY_ENV': 'production', 'KY_HOST': '0.0.0.0', 'KY_PORT': '8080', 'KY_APP_URL': a.drive_url, 'KY_DATA_DIR': '/app/data', 'KY_DB_DRIVER': 'sqlite', 'KY_BACKUP_DIR': '/app/backups', 'KYDRIVE_BULK_BACKUP_REPOSITORY': '/app/bulk', 'KY_SSO_AUTO_PROVISION': 'false'}
    volumes = [{'name': n, 'persistentVolumeClaim': {'claimName': c}} for n,c in [('data','drive-data'),('capsules','drive-capsules'),('bulk',a.bulk_pvc)]]
    mounts = [{'name': n, 'mountPath': p} for n,p in [('data','/app/data'),('capsules','/app/backups'),('bulk','/app/bulk')]]
    d = deployment('kydrive', a.drive_image, env, mounts, volumes, 8080)
    d['spec']['template']['spec']['containers'][0]['envFrom'] = [{'secretRef': {'name': 'drive-integrations'}}]
    items += [d] + expose('kydrive', a.drive_url, 8080, a.ingress_class)
    package = {'apiVersion': 'v1', 'kind': 'List', 'items': items}
    manifest = output/'stack.json'; manifest.write_text(json.dumps(package, indent=2)+'\n'); manifest.chmod(0o600)
    notes = output/'INSTALL.txt'; notes.write_text(f'Profile: Kubernetes single-instance drive at {a.drive_url} (requires precreated drive-integrations Secret and independent bulk PVC)\nDrive image: {a.drive_image}\nRendered only; not installed or ready.\nSupply TLS Secret kydrive-tls using existing certificate tooling.\nReview storage ownership, HTTPS reachability, DNS and identity assignment before kubectl apply -f stack.json.\nInitialize the independent Restic repository with kydrive-server bulk-init.\nThen pair KyRecovery at your KyRecovery origin from the Recovery screen, or pin the ceremony public key manually.\nRead README.md and docs/DEPLOYMENT.md; readiness probes alone do not establish integration readiness.\n')
    print(str(manifest))

def main():
    p=argparse.ArgumentParser(description=__doc__)
    p.add_argument('--drive-url',required=True,type=https_origin);p.add_argument('--output',required=True)
    p.add_argument('--drive-image',required=True,type=pinned_image);p.add_argument('--bulk-pvc',required=True,type=name)
    p.add_argument('--storage-class',required=True,type=name);p.add_argument('--ingress-class',default='nginx',type=name)
    a=p.parse_args()
    try:render(a)
    except (ValueError,OSError) as e:p.error(str(e))
if __name__=='__main__':main()
