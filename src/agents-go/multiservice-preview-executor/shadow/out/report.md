# Shadow equivalence — Go vs Python (multiservice-preview-executor)

- Cases: **67**
- Verdicts: DECLARED-DIFF=12, DECLARED-NO-DIFF=1, GO-ONLY=1, MATCH=53
- Hard failures: **0**

| Environment | Value |
|---|---|
| go | `go version go1.26.3 windows/amd64` |
| python | `3.11.15` |
| reference | `E:\pgh-work\repos\cloudiff-work\components\runtime\current-apps\multiservice-preview-executor-current\cloudif-multiservice-preview-executor.py` |
| reference_sha256 | `25be1373b9b2ae5ccff5da297a33fa536e6851cc4e659c434d78686983e7a385` |
| reference_lines | `362` |
| contract | `multiservice-preview-v1` |

## Cases

| Case | Method | Path | Python | Go | Verdict | Notes |
|---|---|---|---:|---:|---|---|
| `health-initial` | GET | `/health` | 200 | 200 | MATCH |  |
| `unauthorized-create` | POST | `/v1/previews` | 401 | 401 | DECLARED-DIFF | declared §9.15: body.error.documentation: unexpected key in Go ('multiservice-preview-v1'); header.content-length: Python '86' != Go '128' |
| `not-found` | GET | `/nope` | 404 | 404 | DECLARED-DIFF | declared §9.15: body.error.documentation: unexpected key in Go ('multiservice-preview-v1'); header.content-length: Python '75' != Go '117' |
| `create-1svc` | POST | `/v1/previews` | 201 | 201 | MATCH |  |
| `status-1svc` | GET | `/v1/previews/pv_2f62e2e9b4857afcbeb8226d` | 200 | 200 | MATCH |  |
| `create-1svc-replay` | POST | `/v1/previews` | 201 | 201 | MATCH |  |
| `create-1svc-conflict` | POST | `/v1/previews` | 409 | 409 | MATCH |  |
| `proxy-echo` | GET | `/v1/proxy/pv_2f62e2e9b4857afcbeb8226d/echo?x=1&y=two` | 200 | 200 | MATCH |  |
| `proxy-post-body` | POST | `/v1/proxy/pv_2f62e2e9b4857afcbeb8226d/echo` | 200 | 200 | MATCH |  |
| `proxy-head` | HEAD | `/v1/proxy/pv_2f62e2e9b4857afcbeb8226d/echo` | 200 | 200 | MATCH |  |
| `proxy-cookie-response` | GET | `/v1/proxy/pv_2f62e2e9b4857afcbeb8226d/cookie` | 200 | 200 | MATCH |  |
| `proxy-redirect` | GET | `/v1/proxy/pv_2f62e2e9b4857afcbeb8226d/redirect` | 200 | 302 | DECLARED-DIFF | declared §9.3: body: Python 'ok:/target' != Go None; header.content-type: Python 'text/plain' != Go None; header.content-length: Python '10' != Go '0'; header.location: Python None != Go '/target |
| `proxy-too-large` | GET | `/v1/proxy/pv_2f62e2e9b4857afcbeb8226d/big` | 502 | 502 | MATCH |  |
| `proxy-unknown-preview` | GET | `/v1/proxy/pv_05dab085af3338a9c5f39f22/` | 404 | 404 | MATCH |  |
| `create-2svc` | POST | `/v1/previews` | 201 | 201 | MATCH |  |
| `status-2svc` | GET | `/v1/previews/pv_8edd28f2e2c30ce8aa7cefed` | 200 | 200 | MATCH |  |
| `proxy-strip` | GET | `/v1/proxy/pv_8edd28f2e2c30ce8aa7cefed/api/v2/echo?keep=1` | 200 | 200 | MATCH |  |
| `proxy-strip-prefix` | GET | `/v1/proxy/pv_8edd28f2e2c30ce8aa7cefed/api/echo` | 200 | 200 | MATCH |  |
| `create-16svc` | POST | `/v1/previews` | 201 | 201 | MATCH |  |
| `status-16svc` | GET | `/v1/previews/pv_67056f4036ab3e364e961159` | 200 | 200 | MATCH |  |
| `invalid-17svc` | POST | `/v1/previews` | 422 | 422 | MATCH |  |
| `invalid-0svc` | POST | `/v1/previews` | 422 | 422 | MATCH |  |
| `missing-fields` | POST | `/v1/previews` | 400 | 400 | MATCH |  |
| `invalid-preview-id` | POST | `/v1/previews` | 400 | 400 | MATCH |  |
| `invalid-slug` | POST | `/v1/previews` | 400 | 400 | MATCH |  |
| `invalid-build-job` | POST | `/v1/previews` | 400 | 400 | MATCH |  |
| `invalid-digest` | POST | `/v1/previews` | 400 | 400 | MATCH |  |
| `invalid-ttl-low` | POST | `/v1/previews` | 400 | 400 | MATCH |  |
| `invalid-ttl-high` | POST | `/v1/previews` | 400 | 400 | MATCH |  |
| `invalid-revision-zero` | POST | `/v1/previews` | 422 | 422 | MATCH |  |
| `duplicate-service` | POST | `/v1/previews` | 422 | 422 | MATCH |  |
| `invalid-port-low` | POST | `/v1/previews` | 422 | 422 | MATCH |  |
| `invalid-port-high` | POST | `/v1/previews` | 422 | 422 | MATCH |  |
| `invalid-healthcheck` | POST | `/v1/previews` | 422 | 422 | MATCH |  |
| `invalid-healthcheck-dotdot` | POST | `/v1/previews` | 422 | 422 | MATCH |  |
| `no-root-route` | POST | `/v1/previews` | 422 | 422 | MATCH |  |
| `duplicate-route` | POST | `/v1/previews` | 422 | 422 | MATCH |  |
| `route-unknown-service` | POST | `/v1/previews` | 422 | 422 | MATCH |  |
| `invalid-route-prefix` | POST | `/v1/previews` | 422 | 422 | MATCH |  |
| `applications-not-list` | POST | `/v1/previews` | 422 | 422 | MATCH |  |
| `application-not-object` | POST | `/v1/previews` | 422 | 422 | MATCH |  |
| `body-not-object` | POST | `/v1/previews` | 400 | 400 | MATCH |  |
| `invalid-json` | POST | `/v1/previews` | 500 | 400 | DECLARED-DIFF | declared §9.1: body.error.code: Python 'preview_executor_failed' != Go 'invalid_json'; body.error.documentation: unexpected key in Go ('multiservice-preview-v1'); body.error.message: Python 'O ex |
| `empty-body` | POST | `/v1/previews` | 400 | 400 | MATCH |  |
| `oversized-body` | POST | `/v1/previews` | 0 | 413 | GO-ONLY |  |
| `string-coercion` | POST | `/v1/previews` | 201 | 201 | MATCH |  |
| `fractional-port` | POST | `/v1/previews` | 201 | 422 | DECLARED-DIFF | declared §9.7: body.build_job_id: missing in Go (Python 'build_93306c2da04d40f08819ce27'); body.capabilities_dropped: missing in Go (Python True); body.created_at: missing in Go (Python '<timesta |
| `image-not-found` | POST | `/v1/previews` | 502 | 404 | DECLARED-DIFF | declared §9.14: body.error.code: Python 'docker_operation_failed' != Go 'image_not_found'; body.error.detail: missing in Go (Python {'operation': ['image', 'inspect', 'sha256:d354985f2a1726c265e85 |
| `image-label-mismatch` | POST | `/v1/previews` | 409 | 409 | MATCH |  |
| `image-root-user` | POST | `/v1/previews` | 409 | 409 | MATCH |  |
| `docker-run-failure` | POST | `/v1/previews` | 502 | 502 | DECLARED-DIFF | declared §9.6: body.error.detail.error: Python 'Error response from daemon: shadow forced failure' != Go 'docker api: status 500: shadow forced failure'; header.content-length: Python '253' != Go |
| `kill-container` | GET | `/health` | 200 | 200 | MATCH |  |
| `status-after-kill` | GET | `/v1/previews/pv_8edd28f2e2c30ce8aa7cefed` | 200 | 200 | DECLARED-DIFF | declared §9.4: body.error.code: unexpected key in Go ('preview_container_missing'); body.error.message: unexpected key in Go ('Um container do preview não está em execução.'); header.content-leng |
| `status-after-kill-again` | GET | `/v1/previews/pv_8edd28f2e2c30ce8aa7cefed` | 200 | 200 | MATCH |  |
| `proxy-failed-preview` | GET | `/v1/proxy/pv_8edd28f2e2c30ce8aa7cefed/echo` | 404 | 404 | MATCH |  |
| `delete-failed-preview` | DELETE | `/v1/previews/pv_8edd28f2e2c30ce8aa7cefed` | 200 | 200 | MATCH |  |
| `delete-1svc` | DELETE | `/v1/previews/pv_2f62e2e9b4857afcbeb8226d` | 200 | 200 | MATCH |  |
| `delete-1svc-again` | DELETE | `/v1/previews/pv_2f62e2e9b4857afcbeb8226d` | 200 | 200 | MATCH |  |
| `status-unknown` | GET | `/v1/previews/pv_05dab085af3338a9c5f39f22` | 404 | 404 | MATCH |  |
| `status-bad-id` | GET | `/v1/previews/pv_zzz` | 404 | 404 | DECLARED-DIFF | declared §9.15: body.error.documentation: unexpected key in Go ('multiservice-preview-v1'); header.content-length: Python '75' != Go '117' |
| `unsupported-method` | PUT | `/v1/previews/pv_67056f4036ab3e364e961159` | 404 | 404 | DECLARED-DIFF | declared §9.15: body.error.documentation: unexpected key in Go ('multiservice-preview-v1'); header.content-length: Python '75' != Go '117' |
| `options-request` | OPTIONS | `/v1/previews` | 501 | 404 | DECLARED-DIFF | declared §9.10: body: Python '<!DOCTYPE HTML>\n<html lang="en">\n    <head>\n        <meta charset="utf-8">\n        <title>Error response</title>\n    </head>\n    <body>\n        <h1>Error respo |
| `create-expiring` | POST | `/v1/previews` | 201 | 201 | MATCH |  |
| `proxy-expired` | GET | `/v1/proxy/pv_41a8a4c33c35ab1213c92750/echo` | 410 | 410 | MATCH |  |
| `status-expired` | GET | `/v1/previews/pv_41a8a4c33c35ab1213c92750` | 200 | 200 | DECLARED-NO-DIFF | declared §9.4:  |
| `health-final` | GET | `/health` | 200 | 200 | MATCH |  |
| `health-with-query` | GET | `/health?probe=1` | 401 | 200 | DECLARED-DIFF | declared §9.11: body.error: missing in Go (Python {'code': 'unauthorized', 'message': 'Credencial interna inválida.'}); body.networkInternal: unexpected key in Go (True); body.ok: Python False !=  |
