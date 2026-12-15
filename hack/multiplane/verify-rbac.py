#!/usr/bin/env python3
"""Negative writes and credential revocation against real API servers."""
import json,os,pathlib,subprocess,sys,time
s=pathlib.Path(sys.argv[1]);ns='fleet-coordination'
def call(config,*args,input=None):return subprocess.run(['kubectl','--kubeconfig',str(config),'--request-timeout=15s',*args],input=input,text=True,capture_output=True)
def forbidden(config,*args):
 r=call(config,*args)
 if r.returncode==0 or 'forbidden' not in r.stderr.lower():raise SystemExit('Expected Forbidden for '+config.name+' '+args[0]+': '+r.stderr[:200])
# The site process is the only cell identity that writes handoff status.
token=call(s/'cell-admin.yaml','-n','fleet-site','create','token','fleet-site','--duration=10m')
if token.returncode:raise SystemExit(token.stderr)
admin=json.loads(call(s/'cell-admin.yaml','config','view','--raw','--minify','-o','json').stdout)
admin['users']=[{'name':'site','user':{'token':token.stdout.strip()}}];admin['contexts'][0]['context']['user']='site'
local=s/'site-kubeconfig.json';local.write_text(json.dumps(admin));local.chmod(0o600)
try:
 r=call(local,'-n',ns,'get','machineallocationhandoffs')
 if r.returncode:raise SystemExit('the site cannot list delivered intent: '+r.stderr[:200])
 forbidden(local,'-n',ns,'create','configmap','forbidden-write','--from-literal=x=y')
 forbidden(local,'-n',ns,'patch','machineallocationhandoff','forbidden-write','--type=merge','-p','{"spec":{"cell":"other"}}')
 forbidden(local,'-n',ns,'delete','machineallocationhandoff','forbidden-write')
 forbidden(local,'-n',ns,'get','secrets')
 forbidden(local,'-n','fleet-site','create','job','forbidden','--image=x')
 forbidden(s/'management-hub.json','-n',ns,'patch','machineallocationhandoff','forbidden-write','--subresource=status','--type=merge','-p','{"status":{}}')
 for name in ('consumer-a','consumer-b'):
  forbidden(s/name/'customer-project.json','-n','default','patch','machine','allocation','--subresource=status','--type=merge','-p','{"status":{"phase":"Ready"}}')
  forbidden(s/name/'customer-project.json','-n','default','get','secrets')
 # Revoke the site's actual RoleBinding and prove denied reads. The harness
 # never restores it: the cell's Flux recreates it from the source.
 old=json.loads(call(s/'cell-admin.yaml','-n',ns,'get','rolebinding','fleet-site','-o','json').stdout)['metadata']['uid']
 r=call(s/'cell-admin.yaml','-n',ns,'delete','rolebinding','fleet-site')
 if r.returncode:raise SystemExit(r.stderr)
 forbidden(local,'-n',ns,'get','machineallocationhandoffs')
 r=call(s/'cell-admin.yaml','-n','flux-system','annotate','--overwrite','kustomization','fleet-site-base','reconcile.fluxcd.io/requestedAt=%f'%time.time())
 if r.returncode:raise SystemExit(r.stderr)
 for _ in range(150):
  b=call(s/'cell-admin.yaml','-n',ns,'get','rolebinding','fleet-site','-o','json')
  if b.returncode==0 and call(local,'-n',ns,'get','machineallocationhandoffs').returncode==0:break
  time.sleep(2)
 else:raise SystemExit('Flux did not restore the revoked site RoleBinding')
 binding=json.loads(b.stdout)
 if binding['metadata']['uid']==old or binding['metadata'].get('labels',{}).get('kustomize.toolkit.fluxcd.io/name')!='fleet-site-base':
  raise SystemExit('the site RoleBinding was not recreated by Flux')
 (s/'evidence'/'flux-rbac-restore.json').write_text(json.dumps({'object':'fleet-coordination/RoleBinding/fleet-site','revokedUID':old,'restoredUID':binding['metadata']['uid'],
  'restoredBy':'kustomize-controller (Kustomization fleet-site-base)','deniedWhileRevoked':True,'siteReadsRestored':True},indent=2)+'\n')
finally:
 local.unlink(missing_ok=True)
print('Verified forbidden site/project/hub writes and site RoleBinding revocation; Flux restored the binding')
# The site process's whole grant, checked as its own identity through
# impersonation: it reads its cell's handoffs, writes only their status, gets
# a payload by name, holds its own leader lease, and holds nothing else. It
# claims no volume.
identity='system:serviceaccount:fleet-site:fleet-site';site='fleet-site';h='machineallocationhandoffs.coordination.fleet.datumapis.com'
p='machineallocationpayloads.coordination.fleet.datumapis.com'
def can(*args):
 r=call(s/'cell-admin.yaml','auth','can-i',*args,'--as',identity)
 if r.stdout.strip() not in ('yes','no'):raise SystemExit('auth can-i failed: '+r.stderr[:200])
 return r.stdout.strip()=='yes'
allowed=[('get',h,'-n',ns),('list',h,'-n',ns),('watch',h,'-n',ns),('update',h,'--subresource=status','-n',ns),('patch',h,'--subresource=status','-n',ns),('get',p,'-n',ns)]
# The site lease: create, and get and update of its own lease only, with the
# Events leader election records.
lease='leases.coordination.k8s.io';own=lease+'/fleet-site.fleet.datumapis.com'
allowed+=[('create',lease,'-n',site),('get',own,'-n',site),('update',own,'-n',site),('create','events','-n',site),('patch','events','-n',site)]
redfish=os.environ.get('FLEET_SITE_PROVIDER')=='redfish';creds_ns='fleet-site-credentials';ident_ns='fleet-site-worker-identity'
if redfish:
 # Redfish mode: the site gets a Device's BMC credential Secret by name and
 # its own media identity Secret, and can list or watch neither.
 allowed+=[('get','secrets','-n',creds_ns),('get','secrets/fleet-site-worker-media','-n',ident_ns)]
denied=[('create',h,'-n',ns),('update',h,'-n',ns),('patch',h,'-n',ns),('delete',h,'-n',ns),('list',p,'-n',ns),('watch',p,'-n',ns),('create',p,'-n',ns),('delete',p,'-n',ns),
 ('get','secrets','-n',ns),('get','secrets','-n',site),('list','secrets','-n',site),('get','configmaps','-n',site),('create','pods','-n',site),('create','jobs','-n',site),
 ('patch','deployments','-n',site),('delete','services','-n',site),('create','persistentvolumeclaims','-n',site),('create','roles','-n',ns),('create','rolebindings','-n',ns),
 ('create','clusterroles'),('create','clusterrolebindings'),('list',h,'-A'),('get','secrets','-n','kube-system'),
 ('list',lease,'-n',site),('watch',lease,'-n',site),('delete',own,'-n',site),('get',lease+'/another-lease','-n',site),('update',lease+'/another-lease','-n',site),
 ('create',lease,'-n',ns),('get',own,'-n',ns),('list','events','-n',site),('create','events','-n',ns)]+(
 [('list','secrets','-n',creds_ns),('watch','secrets','-n',creds_ns),('create','secrets','-n',creds_ns),
  ('get','secrets/fleet-site-worker-media-another-cell','-n',ident_ns),('list','secrets','-n',ident_ns),('watch','secrets','-n',ident_ns)] if redfish else [])
bad=[' '.join(a) for a in allowed if not can(*a)]+['denied '+' '.join(a) for a in denied if can(*a)]
if bad:raise SystemExit('the site RBAC is not its narrow grant: '+'; '.join(bad))
claims=json.loads(call(s/'cell-admin.yaml','-n',site,'get','persistentvolumeclaims','-o','json').stdout)['items']
if claims:raise SystemExit('the site claims a volume: %s'%[c['metadata']['name'] for c in claims])
(s/'evidence'/'site-rbac.json').write_text(json.dumps({'identity':identity,'allowed':[' '.join(a) for a in allowed],'denied':[' '.join(a) for a in denied],'persistentVolumeClaims':0},indent=2,sort_keys=True)+'\n')
print('site-rbac: the site process reads and reports only its own handoffs: %d allowed, %d denied verbs; no volume claim'%(len(allowed),len(denied)))
