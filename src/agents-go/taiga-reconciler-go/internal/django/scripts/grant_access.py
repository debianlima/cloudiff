
import json,sys
from django.db import transaction
from taiga.projects.models import Project,Membership
from taiga.users.models import User
payload=json.load(sys.stdin)
slug=str(payload.get('slug') or '').strip().lower()
username=str(payload.get('username') or '').strip().lower()
email=str(payload.get('email') or '').strip().lower()
full_name=str(payload.get('full_name') or username).strip() or username
p=Project.objects.filter(slug=slug).first()
if not p:
    print(json.dumps({'ok':False,'error':'project_not_found','secrets_exposed':False},separators=(',',':')));raise SystemExit()
u=User.objects.filter(username__iexact=username).first()
created_user=False
identity_pending=False
if not u:
    collision=bool(email and User.objects.filter(email__iexact=email).exists())
    effective_email=email if (email and not collision) else (username+'@pending.cloudif.invalid')
    identity_pending=collision or not bool(email)
    u=User.objects.create(username=username,email=effective_email,full_name=full_name,is_active=True,verified_email=not identity_pending)
    u.set_unusable_password();u.save(update_fields=['password']);created_user=True
else:
    changed=[]
    if email and not u.email:u.email=email;changed.append('email')
    if full_name and (not u.full_name or u.full_name==u.username) and u.full_name!=full_name:u.full_name=full_name;changed.append('full_name')
    if not u.is_active:u.is_active=True;changed.append('is_active')
    if changed:u.save(update_fields=changed)
with transaction.atomic():
    role=p.roles.filter(slug='product-owner').first() or p.roles.filter(computable=True).order_by('order','id').first() or p.roles.first()
    membership=Membership.objects.filter(project=p,user=u).first()
    created_membership=False
    if not membership:
        membership=Membership.objects.create(project=p,user=u,role=role,is_admin=True,email=u.email or None)
        created_membership=True
    else:
        changes=[]
        if role and membership.role_id!=role.id:membership.role=role;changes.append('role')
        if not membership.is_admin:membership.is_admin=True;changes.append('is_admin')
        if changes:membership.save(update_fields=changes)
print(json.dumps({'ok':True,'slug':slug,'taiga_username':u.username,'created_user':created_user,'created_membership':created_membership,'is_admin':True,'identity_pending':identity_pending or str(u.email or '').lower().endswith('@pending.cloudif.invalid'),'secrets_exposed':False},separators=(',',':')))
