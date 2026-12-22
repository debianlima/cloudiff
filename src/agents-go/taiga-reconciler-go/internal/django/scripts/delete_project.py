
import json,sys
from django.db import transaction
from taiga.projects.models import Project
payload=json.load(sys.stdin)
slug=payload['slug']
with transaction.atomic():
    p=Project.objects.filter(slug=slug).first()
    if not p:
        print(json.dumps({'ok':True,'status':'already_absent','slug':slug,'project_deleted':False,'memberships_removed':0,'global_users_deleted':0,'secrets_exposed':False},separators=(',',':')))
        raise SystemExit()
    project_id=p.id
    memberships=p.memberships.filter(user__isnull=False).count()
    p.delete()
    print(json.dumps({'ok':True,'status':'deleted','slug':slug,'project_id':project_id,'project_deleted':True,'memberships_removed':memberships,'global_users_deleted':0,'secrets_exposed':False},separators=(',',':')))
