#!/usr/bin/env python3
"""CloudIFF G3 — GitHub preview feedback worker (comment + commit status).

Loop:
  1. reconcile: compara o estado real dos slots de preview com o último estado
     enviado ao GitHub e enfileira transições (online/failed/expired/removed);
  2. process: entrega os jobs de feedback via API do GitHub usando a credencial
     G1 do projeto no OpenBao (PAT/OAuth/App). Token nunca é logado.

Serviço: cloudif-github-feedback.service (EnvironmentFile do portal G1).
"""
import fcntl
import os
import signal
import sys
import time

sys.path.insert(0, "/srv/cloudif/lib")

import cloudif_github_feedback as feedback  # noqa: E402

LOCK = "/run/cloudif/github-feedback-worker.lock"
INTERVAL = float(os.environ.get("CLOUDIF_GITHUB_FEEDBACK_INTERVAL", "10"))
BATCH = int(os.environ.get("CLOUDIF_GITHUB_FEEDBACK_BATCH", "20"))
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


def tick():
    con = feedback.connect()
    try:
        rec = feedback.reconcile(con)
        res = feedback.process_queue(con, limit=BATCH)
        return rec, res
    finally:
        con.close()


signal.signal(signal.SIGTERM, stop)
signal.signal(signal.SIGINT, stop)

while running:
    fd = acquire()
    try:
        rec, res = tick()
        if rec.get("enqueued") or res.get("processed"):
            print("github_feedback_tick reconciled=%s feedback_enqueued=%s processed=%s done=%s "
                  "retry=%s failed=%s skipped=%s" % (
                      rec.get("checked"), rec.get("enqueued"), res.get("processed"),
                      res.get("done"), res.get("retry"), res.get("failed"), res.get("skipped")),
                  flush=True)
    except Exception as exc:  # o worker nunca morre por erro de um tick
        print("github_feedback_tick_failed type=" + type(exc).__name__, flush=True)
    finally:
        release(fd)
    time.sleep(INTERVAL)
