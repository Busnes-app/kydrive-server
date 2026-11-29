import argparse
import json
import re
from pathlib import Path
import tempfile
import unittest
from render import render, https_origin, pinned_image
class RenderTests(unittest.TestCase):
    def args(self, d):
        return argparse.Namespace(output=d+'/out',drive_url='https://drive.test',storage_class='local-path',ingress_class='nginx',drive_image='ghcr.io/busnes-app/kydrive-server@sha256:'+'a'*64,bulk_pvc='bulk')
    def test_boundary_and_workload(self):
        for invalid in ['http://drive.test', 'https://user:pass@drive.test', 'https://drive.test/path', 'https://drive.test?token=x']:
            with self.assertRaises(argparse.ArgumentTypeError):https_origin(invalid)
        with self.assertRaises(argparse.ArgumentTypeError):pinned_image('kydrive-server:latest')
        with tempfile.TemporaryDirectory() as d:
            a=self.args(d)
            render(a);items=json.loads((Path(a.output)/'stack.json').read_text())['items'];deps=[x for x in items if x['kind']=='Deployment']
            # Euro-Office is removed (whole-drive E2E D10): the drive is the only workload.
            self.assertEqual([x['metadata']['name'] for x in deps],['kydrive'])
            dep=deps[0];self.assertEqual(dep['spec']['replicas'],1);self.assertEqual(dep['spec']['strategy']['type'],'Recreate');self.assertEqual(dep['spec']['template']['spec']['nodeSelector']['kubernetes.io/arch'],'amd64');self.assertEqual((Path(a.output)/'stack.json').stat().st_mode&0o777,0o600)
            self.assertFalse(any('EDITOR' in e['name'] for e in dep['spec']['template']['spec']['containers'][0]['env']))
            with self.assertRaises(ValueError):render(a)
            # INSTALL.txt names only the origins the operator supplied.
            notes=(Path(a.output)/'INSTALL.txt').read_text()
            self.assertIn('pair KyRecovery at your KyRecovery origin', notes)
            self.assertEqual(set(re.findall(r'https?://[^\s/]+', notes)), {'https://drive.test'})
    def test_drive_container_is_locked_down(self):
        with tempfile.TemporaryDirectory() as d:
            a=self.args(d)
            render(a);items=json.loads((Path(a.output)/'stack.json').read_text())['items']
            pods={x['metadata']['name']:x['spec']['template']['spec'] for x in items if x['kind']=='Deployment'}
            drive=pods['kydrive']['containers'][0]
            self.assertEqual(drive['securityContext'],{'allowPrivilegeEscalation':False,'capabilities':{'drop':['ALL']},'seccompProfile':{'type':'RuntimeDefault'},'readOnlyRootFilesystem':True})
            self.assertIn({'name':'tmp','mountPath':'/tmp'},drive['volumeMounts'])
            self.assertIn({'name':'tmp','emptyDir':{}},pods['kydrive']['volumes'])
            self.assertEqual({m['mountPath'] for m in drive['volumeMounts']},{'/app/data','/app/backups','/app/bulk','/tmp'})
