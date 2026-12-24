#!/usr/bin/env python3
"""CloudIFF publication worker — jobs de publicação + housekeeping da fila de preview.

O loop principal (reivindicar/executar `publication_jobs` environment<>'preview') é o
mesmo de sempre, sob o flock `portal-publication-lifecycle.lock`. Ao ficar ocioso,
faz o housekeeping da fila de preview (P1-B):

  * aplica cancelamentos pedidos em jobs `queued` e, após a carência, em `running`;
  * elimina duplicatas teimosas da mesma chave `dedupe_key`;
  * nunca reivindica jobs de preview — esses são executados pelo runner do bastião,
    com concorrência por nó (`preview_queue.claim_next_preview_job`).
"""
import fcntl
import os
import signal
import time

from cloudif_portal_publications import claim_next_job, run_job

try:
    import preview_queue
except Exception as _preview_queue_exc:  # fila antiga sem o módulo não derruba o worker
    preview_queue = None
    print("cloudif_publication_worker_preview_queue_unavailable type="
          + type(_preview_queue_exc).__name__, flush=True)

LOCK = "/run/cloudif/portal-publication-lifecycle.lock"
HOUSEKEEPING_INTERVAL = float(os.environ.get("CLOUDIF_PREVIEW_HOUSEKEEPING_INTERVAL", "5"))
running = True


def stop(*_):
    global running
    running = False


def acquire():
    os.makedirs(os.path.dirname(LOCK), exist_ok=True)
    fd = os.open(LOCK, os.O_CREAT | os.O_RDWR, 0o600)
    fcntl.flock(fd, fcntl.LOCK_EX)
    return fd


def release(fd):
    try:
        fcntl.flock(fd, fcntl.LOCK_UN)
    finally:
        os.close(fd)


def preview_housekeeping():
    if preview_queue is None:
        return None
    try:
        con = preview_queue.connect()
        try:
            result = preview_queue.housekeeping(con)
        finally:
            con.close()
        if result.get("changed"):
            print("cloudif_publication_worker_preview_housekeeping changed=%s queuedCancelled=%s "
                  "runningCancelled=%s duplicateCancelled=%s" % (
                      result.get("changed"), result.get("queuedCancelled"),
                      result.get("runningCancelled"), result.get("duplicateCancelled")), flush=True)
        return result
    except Exception as exc:  # housekeeping nunca pode derrubar o worker de publicação
        print("cloudif_publication_worker_preview_housekeeping_failed type="
              + type(exc).__name__, flush=True)
        return None


signal.signal(signal.SIGTERM, stop)
signal.signal(signal.SIGINT, stop)
last_housekeeping = 0.0
while running:
    fd = acquire()
    try:
        job = claim_next_job()
        if job:
            run_job(job)
    finally:
        release(fd)
    now = time.time()
    if now - last_housekeeping >= HOUSEKEEPING_INTERVAL:
        preview_housekeeping()
        last_housekeeping = now
    if not job:
        time.sleep(2)
