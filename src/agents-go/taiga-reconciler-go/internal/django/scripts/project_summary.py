
import json,sys
from django.db.models import Q
from taiga.projects.models import Project,Membership
from taiga.projects.tasks.models import Task
from taiga.projects.userstories.models import UserStory
from taiga.projects.milestones.models import Milestone
from taiga.projects.history.models import HistoryEntry
from taiga.users.models import User
payload=json.load(sys.stdin)
slug=payload['slug'];subject=str(payload.get('subject') or '').strip().lower();include_members=bool(payload.get('include_members'))
p=Project.objects.filter(slug=slug).first()
if not p:
    print(json.dumps({'ok':False,'error':'project_not_found','slug':slug,'secrets_exposed':False},separators=(',',':')));raise SystemExit()

def iso(value):
    return value.isoformat().replace('+00:00','Z') if value else None

def task_q(username):
    return Task.objects.filter(project=p).filter(Q(assigned_to__username__iexact=username)|Q(owner__username__iexact=username)).distinct()

def story_q(username):
    return UserStory.objects.filter(project=p).filter(Q(assigned_to__username__iexact=username)|Q(assigned_users__username__iexact=username)|Q(owner__username__iexact=username)).distinct()

def history_q(username=''):
    q=HistoryEntry.objects.filter(project=p,is_hidden=False)
    if username:
        u=User.objects.filter(username__iexact=username).first()
        if not u:return q.none()
        q=q.filter(user__pk=u.pk)
    return q

def metrics(username):
    tq=task_q(username);sq=story_q(username);hq=history_q(username)
    membership=Membership.objects.filter(project=p,user__username__iexact=username).select_related('user').first()
    u=membership.user if membership else None
    return {'username':username,'last_login':iso(getattr(u,'last_login',None)),'tasks_assigned':tq.count(),'tasks_closed':tq.filter(status__is_closed=True).count(),'stories_assigned':sq.count(),'stories_closed':sq.filter(is_closed=True).count(),'history_events':hq.count(),'last_activity':iso(hq.order_by('-created_at').values_list('created_at',flat=True).first())}
counts={'tasks':Task.objects.filter(project=p).count(),'tasks_closed':Task.objects.filter(project=p,status__is_closed=True).count(),'userstories':UserStory.objects.filter(project=p).count(),'userstories_closed':UserStory.objects.filter(project=p,is_closed=True).count(),'milestones':Milestone.objects.filter(project=p).count(),'milestones_closed':Milestone.objects.filter(project=p,closed=True).count(),'members':Membership.objects.filter(project=p,user__isnull=False).count()}
members=[]
if include_members:
    for m in Membership.objects.filter(project=p,user__isnull=False).select_related('user','role').order_by('user__username'):
        item=metrics(m.user.username.lower());item.update({'full_name':str(m.user.full_name or m.user.username)[:200],'role':str(getattr(m.role,'name','') or '')[:120],'is_admin':bool(m.is_admin)});members.append(item)
subject_metrics=metrics(subject) if subject else None
history=list(history_q(subject).order_by('-created_at')[:100])
user_ids=sorted({int((x.user or {}).get('pk')) for x in history if isinstance(x.user,dict) and str((x.user or {}).get('pk') or '').isdigit()})
usernames=dict(User.objects.filter(pk__in=user_ids).values_list('pk','username')) if user_ids else {}
timeline=[]
for x in history:
    raw=x.user if isinstance(x.user,dict) else {}
    try:uid=int(raw.get('pk'))
    except Exception:uid=0
    timeline.append({'ts':iso(x.created_at),'actor':str(usernames.get(uid) or '')[:150].lower(),'type':str(x.type or '')[:80],'key':str(x.key or '')[:180]})
print(json.dumps({'ok':True,'project':{'id':p.id,'slug':p.slug,'name':str(p.name)[:200]},'counts':counts,'subject':subject_metrics,'members':members,'timeline':timeline,'secrets_exposed':False},separators=(',',':')))
