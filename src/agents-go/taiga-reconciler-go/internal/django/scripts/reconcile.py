
import json,sys
from django.db import transaction
from taiga.projects.models import Project,ProjectTemplate,Membership
from taiga.users.models import User,Role
payload=json.load(sys.stdin)
slug=payload['slug']; name=payload.get('name') or slug; description=payload.get('description') or ('Projeto CloudIFF: '+slug)
members=payload.get('desired_members') or []
owner_name=(payload.get('owner') or '').strip().lower()
by_name={str(x.get('username') or '').strip().lower():x for x in members if str(x.get('username') or '').strip()}
if owner_name and owner_name not in by_name: by_name[owner_name]={'username':owner_name,'email':'','full_name':owner_name,'is_owner':True}
unresolved=[]; pending_identity=[]; created_users=[]
def user_for(spec):
    username=str(spec.get('username') or '').strip().lower(); source_email=str(spec.get('email') or '').strip().lower(); full=str(spec.get('full_name') or username).strip() or username
    if not username:return None
    email_collision=bool(source_email and User.objects.filter(email__iexact=source_email).exists())
    placeholder=(not bool(source_email)) or email_collision
    email=(username+'@pending.cloudif.invalid') if placeholder else source_email
    u=User.objects.filter(username__iexact=username).first()
    if not u:
        u=User.objects.create(username=username,email=email,full_name=full,is_active=True,verified_email=not placeholder)
        u.set_unusable_password();u.save(update_fields=['password'])
        created_users.append(username)
    else:
        changed=[]
        current_email=str(u.email or '').strip().lower()
        if source_email and source_email!=current_email and (not current_email or current_email.endswith('@pending.cloudif.invalid')):
            collision=User.objects.filter(email__iexact=source_email).exclude(pk=u.pk).exists()
            if not collision:
                u.email=source_email;changed.append('email')
                if hasattr(u,'verified_email') and not u.verified_email:
                    u.verified_email=True;changed.append('verified_email')
        if full and (not u.full_name or u.full_name==u.username) and u.full_name!=full:
            u.full_name=full;changed.append('full_name')
        if not u.is_active:
            u.is_active=True;changed.append('is_active')
        if changed:u.save(update_fields=changed)
    if str(u.email or '').strip().lower().endswith('@pending.cloudif.invalid'):
        pending_identity.append(username)
    return u
with transaction.atomic():
    resolved={}
    for username,spec in by_name.items():
        u=user_for(spec)
        if u:resolved[username]=u
    owner=resolved.get(owner_name)
    p=Project.objects.filter(slug=slug).first()
    if not p and not owner:
        print(json.dumps({'ok':True,'status':'waiting_identity','slug':slug,'project_created':False,'unresolved':sorted(set(unresolved)),'added':[],'removed':[],'kept':[],'secrets_exposed':False},separators=(',',':')));raise SystemExit()
    created=False
    if not p:
        tmpl=ProjectTemplate.objects.get(slug='scrum')
        p=Project.objects.create(name=name,slug=slug,description=description,owner=owner,creation_template=tmpl,is_private=True)
        created=True
    else:
        changed=[]
        if p.name!=name:p.name=name;changed.append('name')
        if owner and p.owner_id!=owner.id:p.owner=owner;changed.append('owner')
        if changed:p.save(update_fields=changed)
    # Managed role with full member permissions cloned from the template's first computable role.
    base=p.roles.filter(computable=True).order_by('order','id').first() or p.roles.first()
    role=p.roles.filter(slug='cloudiff-member').first()
    if not role:
        role=Role.objects.create(project=p,name='Membro CloudIFF',slug='cloudiff-member',permissions=list(base.permissions or []),order=45,computable=True)
    elif list(role.permissions or [])!=list(base.permissions or []):
        role.permissions=list(base.permissions or []);role.save(update_fields=['permissions'])
    owner_role=p.roles.filter(slug='product-owner').first() or p.roles.first()
    desired_user_ids={u.id for u in resolved.values()}
    current_by_uid={m.user_id:m for m in p.memberships.select_related('user','role').filter(user__isnull=False)}
    added=[];kept=[];removed=[]
    for username,u in resolved.items():
        target_role=owner_role if username==owner_name else role
        is_admin=(username==owner_name)
        m=current_by_uid.get(u.id)
        if not m:
            Membership.objects.create(user=u,project=p,role=target_role,is_admin=is_admin,email=u.email or None)
            added.append(username)
        else:
            changes=[]
            if m.role_id!=target_role.id:m.role=target_role;changes.append('role')
            if m.is_admin!=is_admin:m.is_admin=is_admin;changes.append('is_admin')
            if changes:m.save(update_fields=changes)
            kept.append(username)
    # CloudIFF is authoritative for project membership. Compare by immutable Taiga user_id,
    # because OIDC nickname may differ from the institutional CloudIFF username.
    for uid,m in list(current_by_uid.items()):
        if uid not in desired_user_ids:
            actual=m.user.username
            m.delete();removed.append(actual)
    status='waiting_identity' if unresolved else 'ready'
    print(json.dumps({'ok':True,'status':status,'slug':slug,'project_id':p.id,'project_created':created,'created_users':sorted(created_users),'unresolved':sorted(set(unresolved)),'pending_identity':sorted(set(pending_identity)),'added':sorted(added),'removed':sorted(removed),'kept':sorted(kept),'desired_count':len(by_name),'secrets_exposed':False},separators=(',',':')))
