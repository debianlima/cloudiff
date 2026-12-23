/*!
 * publication-integrations.js — CloudIFF Portal
 * Aba "Integrações" do modal de publicação (nona ferramenta).
 *
 * Contrato:
 *   window.CloudIFIntegrations = { mount, unmount, refresh, isMounted }
 *   document.addEventListener('cloudif:publication-integrations-mount', ...)
 *
 * Regras invioláveis materializadas neste asset:
 *   - nenhum segredo é renderizado, ecoado, logado ou guardado em estado;
 *   - o campo de credencial nasce vazio e é limpo logo após o POST;
 *   - nenhuma imagem, CDN ou dependência externa;
 *   - CSS injetado em runtime, escopado em #cloudif-publication-environments.
 *
 * Versão: 2.0.0 (integracoes-v3 — 5 passos, somente Preview)
 */
(function (global) {
  'use strict';

  var VERSION = '2.0.0';
  var MODULE_ID = 'publication-integrations';
  var STYLE_ID = 'cloudiff-integrations-style';
  var EVENT_NAME = 'cloudif:publication-integrations-mount';
  var API_PREFIX = '/cloudiff/portal/api/projects/';

  var RE_OWNER = /^[A-Za-z0-9](?:[A-Za-z0-9-]{0,38})$/;
  var RE_REPO = /^[A-Za-z0-9._-]{1,100}$/;
  var RE_REF = /^[A-Za-z0-9._*/-]{1,120}$/;

  var EVENT_CATALOG = [
    { id: 'push', cat: 'repo', label: 'push', hint: 'commits enviados a uma branch' },
    { id: 'create', cat: 'repo', label: 'create', hint: 'branch ou tag criada' },
    { id: 'delete', cat: 'repo', label: 'delete', hint: 'branch ou tag removida' },
    { id: 'repository', cat: 'repo', label: 'repository', hint: 'renomeado, transferido ou arquivado' },
    { id: 'release', cat: 'repo', label: 'release', hint: 'release publicada' },
    { id: 'issues', cat: 'repo', label: 'issues', hint: 'issue aberta ou fechada' },
    { id: 'action_run_success', cat: 'pipe', label: 'action_run_success', hint: 'pipeline concluiu com sucesso' },
    { id: 'action_run_failure', cat: 'pipe', label: 'action_run_failure', hint: 'pipeline falhou' },
    { id: 'action_run_recover', cat: 'pipe', label: 'action_run_recover', hint: 'pipeline voltou a passar' }
  ];

  var state = {
    mounted: false,
    host: null,
    slug: '',
    csrf: '',
    revision: 0,
    featureEnabled: true,
    canView: true,
    canManage: true,
    status: 'idle',
    data: null,
    github: null,
    hooks: [],
    hooksWarning: '',
    saved: null,
    form: null,
    dirty: false,
    hookForm: { open: false, url: '', secret: '', events: {} },
    uiTabs: { github: 0, hooks: 0 },
    dialog: null,
    focusAction: '',
    notice: null,
    busy: false,
    busyLabel: '',
    loadToken: 0,
    controllers: [],
    poll: { active: false, until: 0, timer: null, attempts: 0 },
    listeners: null,
    afterRender: null,
    currentStep: 'gitkomodo',
    errorMessage: ''
  };

  /* ------------------------------------------------------------------ util */

  function esc(value) {
    return String(value === undefined || value === null ? '' : value)
      .replace(/[&<>"']/g, function (char) {
        return { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[char];
      });
  }

  function text(value) {
    return String(value === undefined || value === null ? '' : value).trim();
  }

  function pad2(value) {
    return (value < 10 ? '0' : '') + value;
  }

  function fmtDate(value) {
    if (!value) return '—';
    var date = new Date(value);
    if (isNaN(date.getTime())) return text(value).replace('T', ' ').slice(0, 19);
    return pad2(date.getDate()) + '/' + pad2(date.getMonth() + 1) + '/' + date.getFullYear() +
      ' ' + pad2(date.getHours()) + ':' + pad2(date.getMinutes());
  }

  function redact(message) {
    return String(message === undefined || message === null ? '' : message)
      .replace(/ghp_[A-Za-z0-9_]{8,}/g, '[credencial omitida]')
      .replace(/github_pat_[A-Za-z0-9_]{8,}/g, '[credencial omitida]')
      .replace(/(token|secret|senha|password)\s*[:=]\s*\S+/gi, '$1=[omitido]');
  }

  function fmtCode(code) {
    var number = Number(code);
    return isFinite(number) && number > 0 ? String(number) : '';
  }

  function intervalMinutes(value) {
    if (typeof value === 'number' && isFinite(value)) return Math.round(value);
    var source = text(value);
    if (!source) return 10;
    var hours = /^(\d+)h/.exec(source);
    var minutes = /(?:^|h)(\d+)m/.exec(source);
    if (hours || minutes) {
      return (hours ? Number(hours[1]) * 60 : 0) + (minutes ? Number(minutes[1]) : 0);
    }
    var numeric = Number(source);
    return isFinite(numeric) ? Math.round(numeric) : 10;
  }

  function durationFromMinutes(value) {
    var minutes = Number(value);
    if (!isFinite(minutes) || minutes < 10 || minutes > 1440) return '';
    if (minutes % 60 === 0) return (minutes / 60) + 'h0m0s';
    return minutes + 'm0s';
  }

  function apiBase() {
    return API_PREFIX + encodeURIComponent(state.slug) + '/integrations';
  }

  function readCsrf() {
    try {
      var input = document.querySelector('input[name="csrf_token"]');
      return input && input.value ? String(input.value) : '';
    } catch (_) {
      return '';
    }
  }

  function clearTimer() {
    if (state.poll.timer) {
      clearTimeout(state.poll.timer);
      state.poll.timer = null;
    }
  }

  function stopPolling() {
    state.poll.active = false;
    clearTimer();
  }

  function abortInflight() {
    var controllers = state.controllers || [];
    state.controllers = [];
    controllers.forEach(function (controller) {
      try { controller.abort(); } catch (_) { /* ignora */ }
    });
  }

  /* ------------------------------------------------------------------ HTTP */

  function errorMessage(body, status) {
    var error = body && body.error;
    if (typeof error === 'string' && error) return error.slice(0, 200);
    if (error && typeof error.message === 'string' && error.message) return error.message.slice(0, 200);
    if (error && typeof error.code === 'string' && error.code) {
      var labels = {
        overwrite_not_acknowledged: 'Confirme o aviso de sobrescrita do destino.',
        confirm_mismatch: 'O nome digitado não confere com o repositório de destino.',
        source_is_pull_mirror: 'O repositório de origem é espelho de entrada (pull mirror).',
        forbidden: 'Você não tem permissão para alterar integrações deste projeto.',
        integration_key_unavailable: 'A chave de cifra do servidor não está disponível.'
      };
      return labels[error.code] || error.code;
    }
    if (status === 401 || status === 403) return 'Sem permissão para esta operação.';
    if (status === 404) return 'Recurso de integrações indisponível neste ambiente.';
    if (status === 409) return 'O estado mudou desde o último carregamento. Atualize e tente novamente.';
    if (status === 413) return 'O conteúdo enviado excede o limite do servidor.';
    if (status === 429) return 'Muitas requisições. Aguarde alguns segundos.';
    if (status >= 500) return 'O servidor falhou ao processar a solicitação.';
    if (!status) return 'Falha de rede ao falar com o servidor.';
    return 'Falha de comunicação com o servidor (HTTP ' + status + ').';
  }

  function fetchJSON(url, init) {
    var options = init || {};
    var controller = typeof AbortController === 'function' ? new AbortController() : null;
    if (controller) state.controllers.push(controller);
    var headers = options.headers || {};
    headers.Accept = 'application/json';
    options.headers = headers;
    options.credentials = 'same-origin';
    options.cache = 'no-store';
    if (controller) options.signal = controller.signal;

    return fetch(url, options).then(function (response) {
      return response.json().catch(function () {
        return { ok: false, error: { code: 'invalid_response', message: 'Resposta inválida do servidor.' } };
      }).then(function (body) {
        if (!response.ok || !body || body.ok === false) {
          var error = new Error(redact(errorMessage(body, response.status)));
          error.status = response.status;
          error.code = body && body.error && body.error.code ? body.error.code : '';
          throw error;
        }
        return body;
      });
    }).then(function (body) {
      cleanup(controller);
      return body;
    }, function (error) {
      cleanup(controller);
      throw error;
    });
  }

  function cleanup(controller) {
    if (!controller) return;
    var index = state.controllers.indexOf(controller);
    if (index >= 0) state.controllers.splice(index, 1);
  }

  function postJSON(path, body) {
    var headers = { 'Content-Type': 'application/json' };
    if (state.csrf) headers['X-CSRF-Token'] = state.csrf;
    return fetchJSON(apiBase() + path, {
      method: 'POST',
      headers: headers,
      body: JSON.stringify(body || {})
    });
  }

  /* ------------------------------------------------------------------- CSS */

  var TAB_CSS = '#cloudif-publication-environments .pi-tabs{margin-top:var(--s4,16px)}#cloudif-publication-environments .pi-tablist{display:flex;gap:2px;border-bottom:1px solid var(--rule,#dce2de);overflow-x:auto;scrollbar-width:none}#cloudif-publication-environments .pi-tablist::-webkit-scrollbar{display:none}#cloudif-publication-environments .pi-tab{display:inline-flex;align-items:center;gap:8px;flex:0 0 auto;margin:0 0 -1px;padding:9px 12px;border:0;border-bottom:2px solid transparent;border-radius:10px 10px 0 0;background:transparent;color:var(--ink-3,#738078);font:inherit;font-size:.86rem;font-weight:600;cursor:pointer;white-space:nowrap}#cloudif-publication-environments .pi-tab:hover{color:var(--ink,#17201b);background:var(--paper,#f6f8f6)}#cloudif-publication-environments .pi-tab[aria-selected="true"]{color:var(--accent,#14733f);border-bottom-color:var(--accent,#14733f);background:rgba(20,115,63,.08)}#cloudif-publication-environments .pi-tab:focus-visible{outline:2px solid var(--accent,#14733f);outline-offset:-2px}#cloudif-publication-environments .pi-tab-n{display:inline-flex;align-items:center;justify-content:center;width:18px;height:18px;border:1px solid currentColor;border-radius:50%;font-size:.68rem;font-weight:700;line-height:1;opacity:.8}#cloudif-publication-environments .pi-panel{padding-top:var(--s4,16px)}#cloudif-publication-environments .pi-panel[hidden]{display:none!important}#cloudif-publication-environments .pi-slots{list-style:none;margin:0;padding:0;display:grid;gap:8px}#cloudif-publication-environments .pi-slot{display:flex;flex-wrap:wrap;align-items:center;gap:6px 10px;padding:8px 10px;border:1px solid var(--rule,#dce2de);border-radius:9px;background:var(--paper,#f6f8f6);font-size:.82rem}#cloudif-publication-environments .pi-slot .pi-hook-url{flex:1 1 240px;min-width:0;overflow-wrap:anywhere}';
  var CSS = [
    '#cloudif-publication-environments .publication-integrations-host{display:block;min-width:0;color:var(--ink,#17201b)}',
    '#cloudif-publication-environments .pi-root{display:grid;gap:var(--s4,16px);align-content:start;font-family:var(--body,ui-sans-serif,system-ui,sans-serif);font-size:14px;line-height:1.5;color:var(--ink,#17201b)}',
    '#cloudif-publication-environments .pi-root *{box-sizing:border-box}',
    '#cloudif-publication-environments .pi-scope{display:flex;gap:var(--s3,12px);align-items:flex-start;padding:var(--s3,12px) var(--s4,16px);border:1px solid var(--rule-soft,#edf0ee);border-left:3px solid var(--iff,#147a33);border-radius:var(--r-md,10px);background:var(--surface-2,#f9faf9)}',
    '#cloudif-publication-environments .pi-scope-mark{flex:0 0 20px;height:20px;border-radius:50%;display:grid;place-items:center;background:var(--surface,#fff);border:1px solid var(--iff,#147a33);color:var(--iff,#147a33);font-family:var(--data,ui-monospace,monospace);font-size:11px;font-weight:800}',
    '#cloudif-publication-environments .pi-scope p{margin:0;font-size:.82rem;color:var(--ink-2,#4c5851);max-width:90ch}',
    '#cloudif-publication-environments .pi-scope strong{color:var(--ink,#17201b)}',
    '#cloudif-publication-environments .pi-sec{border:1px solid var(--rule-soft,#edf0ee);border-radius:var(--r-lg,14px);background:var(--surface,#fff);padding:var(--s5,24px)}',
    '#cloudif-publication-environments .pi-sec-head{display:flex;gap:var(--s4,16px);align-items:flex-start;justify-content:space-between;flex-wrap:wrap;margin:0 0 var(--s4,16px)}',
    '#cloudif-publication-environments .pi-sec-title{margin:0;font-family:var(--display,ui-sans-serif,system-ui,sans-serif);font-size:1rem;letter-spacing:-.01em;color:var(--ink,#17201b)}',
    '#cloudif-publication-environments .pi-sec-sub{margin:var(--s1,4px) 0 0;font-size:.82rem;color:var(--ink-3,#738078);max-width:72ch}',
    '#cloudif-publication-environments .pi-pill{display:inline-flex;align-items:center;gap:6px;padding:3px 10px;border:1px solid var(--rule,#dce2de);border-radius:999px;background:var(--surface-2,#f9faf9);color:var(--ink-2,#4c5851);font-family:var(--data,ui-monospace,monospace);font-size:11px;font-weight:700;white-space:nowrap}',
    '#cloudif-publication-environments .pi-pill-dot{width:7px;height:7px;border-radius:50%;background:currentColor;flex:0 0 auto}',
    '#cloudif-publication-environments .pi-pill.is-ok{border-color:var(--iff,#147a33);color:var(--iff,#147a33);background:var(--surface,#fff)}',
    '#cloudif-publication-environments .pi-pill.is-warn{border-color:var(--drift,#9a5a12);color:var(--drift,#9a5a12);background:var(--drift-wash,#fbf1e5)}',
    '#cloudif-publication-environments .pi-pill.is-bad{border-color:var(--halt,#a3262e);color:var(--halt,#a3262e);background:var(--halt-wash,#faecee)}',
    '#cloudif-publication-environments .pi-pill.is-muted{color:var(--ink-3,#738078)}',
    '#cloudif-publication-environments .pi-pill.is-pulse .pi-pill-dot{animation:pi-pulse 1.4s ease-in-out infinite}',
    '@keyframes pi-pulse{0%,100%{opacity:1;transform:scale(1)}50%{opacity:.35;transform:scale(.7)}}',
    '#cloudif-publication-environments .pi-grid2{display:grid;grid-template-columns:minmax(0,1.35fr) minmax(0,1fr);gap:var(--s5,24px);align-items:start}',
    '#cloudif-publication-environments .pi-field{display:grid;gap:5px;min-width:0;margin:0 0 var(--s4,16px)}',
    '#cloudif-publication-environments .pi-field:last-child{margin-bottom:0}',
    '#cloudif-publication-environments .pi-field-label{display:block;font-size:.8rem;font-weight:700;color:var(--ink-2,#4c5851)}',
    '#cloudif-publication-environments .pi-req{color:var(--halt,#a3262e)}',
    '#cloudif-publication-environments .pi-input{width:100%;min-width:0;font:inherit;font-size:.86rem;padding:8px 10px;border:1px solid var(--rule,#dce2de);border-radius:var(--r-sm,6px);background:var(--surface,#fff);color:var(--ink,#17201b)}',
    '#cloudif-publication-environments .pi-input:focus-visible{outline:2px solid var(--focus,#2f6fed);outline-offset:1px;border-color:var(--focus,#2f6fed)}',
    '#cloudif-publication-environments .pi-input:disabled{background:var(--surface-2,#f9faf9);color:var(--ink-3,#738078);cursor:not-allowed}',
    '#cloudif-publication-environments .pi-mono{font-family:var(--data,ui-monospace,monospace);font-size:.8rem}',
    '#cloudif-publication-environments .pi-secret{font-family:var(--data,ui-monospace,monospace);letter-spacing:.06em}',
    '#cloudif-publication-environments .pi-help{display:block;margin:0;font-size:.76rem;color:var(--ink-3,#738078);line-height:1.45}',
    '#cloudif-publication-environments .pi-help code,#cloudif-publication-environments .pi-diag code,#cloudif-publication-environments .pi-meta code,#cloudif-publication-environments .pi-dialog code{font-family:var(--data,ui-monospace,monospace);font-size:.74rem;background:var(--surface-2,#f9faf9);border:1px solid var(--rule-soft,#edf0ee);border-radius:4px;padding:0 4px;color:var(--ink-2,#4c5851);overflow-wrap:anywhere}',
    '#cloudif-publication-environments .pi-help--warn{color:var(--drift,#9a5a12)}',
    '#cloudif-publication-environments .pi-split{display:grid;grid-template-columns:1fr 1fr;gap:var(--s3,12px)}',
    '#cloudif-publication-environments .pi-switch{display:flex;gap:var(--s3,12px);align-items:flex-start;margin:0 0 var(--s3,12px)}',
    '#cloudif-publication-environments .pi-switch input{flex:0 0 auto;width:16px;height:16px;margin:3px 0 0;accent-color:var(--iff,#147a33);cursor:pointer}',
    '#cloudif-publication-environments .pi-switch label{font-size:.84rem;color:var(--ink,#17201b);cursor:pointer}',
    '#cloudif-publication-environments .pi-switch small{display:block;font-size:.76rem;color:var(--ink-3,#738078);font-weight:400}',
    '#cloudif-publication-environments .pi-meta{margin:0;display:grid;gap:var(--s3,12px)}',
    '#cloudif-publication-environments .pi-meta-row{display:grid;grid-template-columns:132px minmax(0,1fr);gap:var(--s3,12px);align-items:baseline}',
    '#cloudif-publication-environments .pi-meta-row dt{font-size:.76rem;font-weight:600;color:var(--ink-3,#738078)}',
    '#cloudif-publication-environments .pi-meta-row dd{margin:0;min-width:0;font-size:.84rem;color:var(--ink,#17201b);overflow-wrap:anywhere}',
    '#cloudif-publication-environments .pi-diag{border:1px solid var(--halt,#a3262e);border-left-width:4px;border-radius:var(--r-md,10px);background:var(--halt-wash,#faecee);padding:var(--s4,16px);margin:0 0 var(--s4,16px)}',
    '#cloudif-publication-environments .pi-diag--warn{border-color:var(--drift,#9a5a12);background:var(--drift-wash,#fbf1e5)}',
    '#cloudif-publication-environments .pi-diag--ok{border-color:var(--iff,#147a33);background:var(--surface-2,#f9faf9)}',
    '#cloudif-publication-environments .pi-diag-title{display:flex;gap:var(--s2,8px);align-items:center;margin:0 0 var(--s2,8px);font-size:.88rem;font-weight:700;color:var(--halt,#a3262e)}',
    '#cloudif-publication-environments .pi-diag--warn .pi-diag-title{color:var(--drift,#9a5a12)}',
    '#cloudif-publication-environments .pi-diag--ok .pi-diag-title{color:var(--iff,#147a33)}',
    '#cloudif-publication-environments .pi-diag-mark{flex:0 0 18px;height:18px;border-radius:50%;display:grid;place-items:center;background:currentColor;color:var(--surface,#fff);font-size:11px;font-weight:800}',
    '#cloudif-publication-environments .pi-diag-cause{margin:0 0 var(--s3,12px);font-size:.82rem;color:var(--ink,#17201b)}',
    '#cloudif-publication-environments .pi-checks{margin:0;padding:0;list-style:none;display:grid;gap:6px}',
    '#cloudif-publication-environments .pi-checks li{display:flex;gap:var(--s2,8px);align-items:flex-start;font-size:.8rem;color:var(--ink-2,#4c5851)}',
    '#cloudif-publication-environments .pi-check{flex:0 0 16px;height:16px;border-radius:3px;display:grid;place-items:center;font-size:10px;font-weight:800;margin-top:1px;border:1px solid var(--rule,#dce2de);background:var(--surface,#fff);color:var(--ink-3,#738078)}',
    '#cloudif-publication-environments .pi-check[data-ok="true"]{background:var(--iff,#147a33);border-color:var(--iff,#147a33);color:var(--on-iff,#fff)}',
    '#cloudif-publication-environments .pi-check[data-ok="false"]{background:var(--halt,#a3262e);border-color:var(--halt,#a3262e);color:var(--surface,#fff)}',
    '#cloudif-publication-environments .pi-diag-actions{display:flex;gap:var(--s2,8px);flex-wrap:wrap;margin-top:var(--s3,12px)}',
    '#cloudif-publication-environments .pi-actions{display:flex;gap:var(--s2,8px);flex-wrap:wrap;align-items:center;margin-top:var(--s4,16px);padding-top:var(--s4,16px);border-top:1px solid var(--rule-soft,#edf0ee)}',
    '#cloudif-publication-environments .pi-spacer{flex:1 1 auto}',
    '#cloudif-publication-environments .pi-btn{display:inline-flex;align-items:center;justify-content:center;gap:6px;min-height:40px;padding:0 var(--s4,16px);border:1px solid var(--rule,#dce2de);border-radius:var(--r-sm,6px);background:var(--surface,#fff);color:var(--ink-2,#4c5851);font:inherit;font-size:.84rem;font-weight:700;cursor:pointer;text-decoration:none}',
    '#cloudif-publication-environments .pi-btn:hover:not(:disabled){background:var(--surface-2,#f9faf9);color:var(--ink,#17201b)}',
    '#cloudif-publication-environments .pi-btn:focus-visible{outline:2px solid var(--focus,#2f6fed);outline-offset:2px}',
    '#cloudif-publication-environments .pi-btn:disabled{opacity:.55;cursor:not-allowed}',
    '#cloudif-publication-environments .pi-btn--primary{background:var(--iff,#147a33);border-color:var(--iff,#147a33);color:var(--on-iff,#fff)}',
    '#cloudif-publication-environments .pi-btn--primary:hover:not(:disabled){background:var(--iff-dark,#0e6228);border-color:var(--iff-dark,#0e6228);color:var(--on-iff,#fff)}',
    '#cloudif-publication-environments .pi-btn--danger{background:var(--surface,#fff);border-color:var(--halt,#a3262e);color:var(--halt,#a3262e)}',
    '#cloudif-publication-environments .pi-btn--danger:hover:not(:disabled){background:var(--halt-wash,#faecee)}',
    '#cloudif-publication-environments .pi-btn--quiet{border-color:transparent;background:none;color:var(--ink-3,#738078);padding:0 var(--s2,8px)}',
    '#cloudif-publication-environments .pi-btn--sm{min-height:32px;font-size:.76rem;padding:0 10px}',
    '#cloudif-publication-environments .pi-secret-tag{display:inline-flex;align-items:center;gap:6px;padding:2px 8px;border:1px dashed var(--rule,#dce2de);border-radius:var(--r-sm,6px);background:var(--surface-2,#f9faf9);font-family:var(--data,ui-monospace,monospace);font-size:.74rem;color:var(--ink-3,#738078)}',
    '#cloudif-publication-environments .pi-table-wrap{border:1px solid var(--rule-soft,#edf0ee);border-radius:var(--r-md,10px);overflow:hidden;background:var(--surface,#fff)}',
    '#cloudif-publication-environments table.pi-table{width:100%;border-collapse:collapse;font-size:.82rem}',
    '#cloudif-publication-environments table.pi-table caption{text-align:left;padding:var(--s3,12px) var(--s4,16px);font-size:.76rem;color:var(--ink-3,#738078);border-bottom:1px solid var(--rule-soft,#edf0ee);background:var(--surface-2,#f9faf9)}',
    '#cloudif-publication-environments table.pi-table th{text-align:left;font-size:.7rem;font-weight:700;letter-spacing:.04em;text-transform:uppercase;color:var(--ink-3,#738078);padding:var(--s2,8px) var(--s3,12px);border-bottom:1px solid var(--rule-soft,#edf0ee);background:var(--surface-2,#f9faf9);white-space:nowrap}',
    '#cloudif-publication-environments table.pi-table td{padding:var(--s3,12px);border-bottom:1px solid var(--rule-soft,#edf0ee);vertical-align:top}',
    '#cloudif-publication-environments table.pi-table tr:last-child td{border-bottom:0}',
    '#cloudif-publication-environments table.pi-table tbody tr:hover{background:var(--surface-2,#f9faf9)}',
    '#cloudif-publication-environments .pi-hook-url{display:block;max-width:34ch;font-family:var(--data,ui-monospace,monospace);font-size:.76rem;color:var(--ink,#17201b);overflow-wrap:anywhere}',
    '#cloudif-publication-environments .pi-hook-events{display:flex;gap:4px;flex-wrap:wrap}',
    '#cloudif-publication-environments .pi-tag{display:inline-flex;padding:1px 6px;border:1px solid var(--rule,#dce2de);border-radius:999px;background:var(--surface-2,#f9faf9);color:var(--ink-2,#4c5851);font-family:var(--data,ui-monospace,monospace);font-size:10px;font-weight:600;white-space:nowrap}',
    '#cloudif-publication-environments .pi-tag--repo{border-color:var(--iff,#147a33);color:var(--iff,#147a33)}',
    '#cloudif-publication-environments .pi-tag--pipe{border-color:var(--focus,#2f6fed);color:var(--focus,#2f6fed)}',
    '#cloudif-publication-environments .pi-tag--out{border-style:dashed;color:var(--ink-3,#738078)}',
    '#cloudif-publication-environments .pi-hook-actions{display:flex;gap:var(--s1,4px);flex-wrap:wrap}',
    '#cloudif-publication-environments .pi-hook-delivery{display:grid;gap:2px;font-size:.76rem;color:var(--ink-2,#4c5851)}',
    '#cloudif-publication-environments .pi-hook-delivery code{font-family:var(--data,ui-monospace,monospace);font-size:.72rem;color:var(--ink-3,#738078)}',
    '#cloudif-publication-environments .pi-events{border:0;padding:0;margin:0;min-width:0}',
    '#cloudif-publication-environments .pi-events legend{font-size:.8rem;font-weight:700;color:var(--ink-2,#4c5851);margin:0 0 var(--s2,8px)}',
    '#cloudif-publication-environments .pi-events ul{margin:0;padding:0;list-style:none;display:grid;gap:6px}',
    '#cloudif-publication-environments .pi-events label{display:flex;gap:var(--s2,8px);align-items:flex-start;font-size:.82rem;color:var(--ink,#17201b);cursor:pointer}',
    '#cloudif-publication-environments .pi-events input{flex:0 0 auto;margin:2px 0 0;accent-color:var(--iff,#147a33)}',
    '#cloudif-publication-environments .pi-events .pi-tag{margin-left:auto}',
    '#cloudif-publication-environments .pi-events small{display:block;font-size:.74rem;font-weight:400;color:var(--ink-3,#738078)}',
    '#cloudif-publication-environments .pi-notice{display:flex;gap:var(--s2,8px);align-items:flex-start;padding:var(--s3,12px) var(--s4,16px);border:1px solid var(--rule,#dce2de);border-radius:var(--r-md,10px);background:var(--surface-2,#f9faf9);font-size:.8rem;color:var(--ink-2,#4c5851)}',
    '#cloudif-publication-environments .pi-notice strong{color:var(--ink,#17201b)}',
    '#cloudif-publication-environments .pi-notice--warn{border-color:var(--drift,#9a5a12);background:var(--drift-wash,#fbf1e5)}',
    '#cloudif-publication-environments .pi-live:empty{display:none}',
    '#cloudif-publication-environments .pi-live{font-size:.8rem;color:var(--ink-2,#4c5851)}',
    '#cloudif-publication-environments .pi-live.is-bad{color:var(--halt,#a3262e)}',
    '#cloudif-publication-environments .pi-live.is-warn{color:var(--drift,#9a5a12)}',
    '#cloudif-publication-environments .pi-live.is-ok{color:var(--iff,#147a33)}',
    '#cloudif-publication-environments .pi-skel{display:grid;gap:var(--s3,12px);padding:var(--s4,16px);border:1px solid var(--rule-soft,#edf0ee);border-radius:var(--r-md,10px);background:var(--surface-2,#f9faf9)}',
    '#cloudif-publication-environments .pi-skel-line{height:10px;border-radius:999px;background:linear-gradient(90deg,var(--rule-soft,#edf0ee) 0%,var(--rule,#dce2de) 50%,var(--rule-soft,#edf0ee) 100%);background-size:220% 100%;animation:pi-shimmer 1.5s linear infinite}',
    '#cloudif-publication-environments .pi-skel-line:nth-child(1){width:46%}',
    '#cloudif-publication-environments .pi-skel-line:nth-child(2){width:78%}',
    '#cloudif-publication-environments .pi-skel-line:nth-child(3){width:62%}',
    '@keyframes pi-shimmer{0%{background-position:120% 0}100%{background-position:-120% 0}}',
    '#cloudif-publication-environments .pi-forbid{text-align:center;padding:var(--s6,32px) var(--s5,24px);border:1px dashed var(--rule,#dce2de);border-radius:var(--r-md,10px);background:var(--surface-2,#f9faf9)}',
    '#cloudif-publication-environments .pi-forbid-mark{width:40px;height:40px;margin:0 auto var(--s3,12px);border-radius:50%;display:grid;place-items:center;border:1px solid var(--drift,#9a5a12);background:var(--drift-wash,#fbf1e5);color:var(--drift,#9a5a12);font-weight:800}',
    '#cloudif-publication-environments .pi-forbid-title{margin:0 0 var(--s2,8px);font-size:.95rem;color:var(--ink,#17201b)}',
    '#cloudif-publication-environments .pi-forbid p{margin:0 auto;max-width:52ch;font-size:.84rem;color:var(--ink-2,#4c5851)}',
    '#cloudif-publication-environments .pi-dialog-overlay{position:fixed;inset:0;z-index:60;display:grid;place-items:center;padding:var(--s4,16px);background:var(--overlay,rgba(9,16,12,.46))}',
    '#cloudif-publication-environments .pi-dialog{width:min(480px,100%);max-height:90vh;overflow:auto;padding:var(--s5,24px);border:1px solid var(--halt,#a3262e);border-radius:var(--r-lg,14px);background:var(--surface,#fff);box-shadow:0 18px 46px rgba(0,0,0,.22)}',
    '#cloudif-publication-environments .pi-dialog-eyebrow{margin:0 0 var(--s1,4px);font-family:var(--data,ui-monospace,monospace);font-size:10px;font-weight:800;letter-spacing:.08em;text-transform:uppercase;color:var(--halt,#a3262e)}',
    '#cloudif-publication-environments .pi-dialog-title{margin:0 0 var(--s3,12px);font-size:1.02rem;color:var(--ink,#17201b)}',
    '#cloudif-publication-environments .pi-dialog-body{margin:0 0 var(--s4,16px);font-size:.84rem;color:var(--ink-2,#4c5851)}',
    '#cloudif-publication-environments .pi-dialog-actions{display:flex;gap:var(--s2,8px);justify-content:flex-end;margin-top:var(--s4,16px)}',
    '#cloudif-publication-environments .pi-head{display:flex;gap:var(--s4,16px);align-items:flex-start;justify-content:space-between;flex-wrap:wrap}',
    '#cloudif-publication-environments .pi-head-text{display:grid;gap:4px;min-width:0;max-width:860px}',
    '#cloudif-publication-environments .pi-eyebrow{font-family:var(--data,ui-monospace,monospace);font-size:10px;font-weight:800;letter-spacing:.08em;text-transform:uppercase;color:var(--iff,#147a33)}',
    '#cloudif-publication-environments .pi-title{margin:0;font-family:var(--display,ui-sans-serif,system-ui,sans-serif);font-size:1.5rem;line-height:1.15;letter-spacing:-.02em;color:var(--ink,#17201b)}',
    '#cloudif-publication-environments .pi-sub{margin:0;font-size:.86rem;line-height:1.5;color:var(--ink-3,#738078);max-width:78ch}',
    '#cloudif-publication-environments .pi-env-pill{display:inline-flex;align-items:center;gap:7px;flex:0 0 auto;padding:5px 12px;border:1px solid var(--iff,#147a33);border-radius:999px;background:var(--surface,#fff);color:var(--iff,#147a33);font-family:var(--data,ui-monospace,monospace);font-size:11px;font-weight:800;letter-spacing:.04em;text-transform:uppercase}',
    '#cloudif-publication-environments .pi-stepper{display:flex;gap:4px;align-items:stretch;padding:4px;border:1px solid var(--rule,#dce2de);border-radius:var(--r-md,10px);background:var(--surface,#fff);overflow-x:auto;scrollbar-width:thin}',
    '#cloudif-publication-environments .pi-jump{display:inline-flex;align-items:center;gap:8px;flex:1 0 auto;min-height:40px;padding:6px 12px;border:0;border-radius:8px;background:transparent;color:var(--ink-2,#4c5851);font:inherit;font-size:.8rem;font-weight:700;cursor:pointer;white-space:nowrap}',
    '#cloudif-publication-environments .pi-jump:hover{background:var(--surface-2,#f9faf9);color:var(--ink,#17201b)}',
    '#cloudif-publication-environments .pi-jump:focus-visible{outline:2px solid var(--focus,#2f6fed);outline-offset:-2px}',
    '#cloudif-publication-environments .pi-jump.is-current{background:var(--iff-wash,rgba(20,115,63,.10));color:var(--iff,#147a33)}',
    '#cloudif-publication-environments .pi-jump.is-current .pi-step-n{border-color:var(--iff,#147a33);background:var(--iff,#147a33);color:var(--on-iff,#fff)}',
    '#cloudif-publication-environments .pi-steps{display:grid;gap:var(--s4,16px);align-content:start}',
    '#cloudif-publication-environments .pi-step{border:1px solid var(--rule,#dce2de);border-radius:var(--r-lg,14px);background:var(--surface,#fff);padding:var(--s5,24px);display:grid;gap:var(--s4,16px);scroll-margin-top:16px;transition:box-shadow .2s ease,border-color .2s ease}',
    '#cloudif-publication-environments .pi-step--target{border-color:var(--iff,#147a33);box-shadow:0 0 0 3px rgba(20,115,63,.16)}',
    '#cloudif-publication-environments .pi-step-head{display:grid;grid-template-columns:auto minmax(0,1fr) auto;gap:var(--s3,12px);align-items:start}',
    '#cloudif-publication-environments .pi-step-heading{min-width:0;display:grid;gap:4px}',
    '#cloudif-publication-environments .pi-step-n{display:inline-grid;place-items:center;flex:0 0 28px;width:28px;height:28px;border-radius:50%;border:1px solid var(--iff,#147a33);background:var(--iff-wash,rgba(20,115,63,.10));color:var(--iff,#147a33);font-family:var(--data,ui-monospace,monospace);font-size:.78rem;font-weight:800;line-height:1}',
    '#cloudif-publication-environments .pi-jump .pi-step-n{width:22px;height:22px;flex-basis:22px;font-size:.7rem;border-color:currentColor;background:var(--surface-2,#f9faf9);color:inherit}',
    '#cloudif-publication-environments .pi-step-title{margin:0;font-family:var(--display,ui-sans-serif,system-ui,sans-serif);font-size:1.02rem;line-height:1.3;letter-spacing:-.01em;color:var(--ink,#17201b)}',
    '#cloudif-publication-environments .pi-step-sub{margin:0;font-size:.82rem;line-height:1.5;color:var(--ink-3,#738078);max-width:80ch}',
    '#cloudif-publication-environments .pi-step-body{min-width:0}',
    '#cloudif-publication-environments .pi-step-body .pi-sec{border:0;padding:0;border-radius:0;background:transparent}',
    '#cloudif-publication-environments .pi-ext-host{display:block;min-width:0}',
    '#cloudif-publication-environments .pi-step-body .ghi-card,#cloudif-publication-environments .pi-step-body .gop-card{margin:0!important;padding:0!important;border:0!important;border-radius:0!important;background:transparent!important;box-shadow:none!important}',
    '#cloudif-publication-environments .pi-step-body .ghi-card .ghi-head-text,#cloudif-publication-environments .pi-step-body .gop-card .gop-head>div{display:none}',
    '#cloudif-publication-environments .pi-step-body .ghi-card .ghi-head,#cloudif-publication-environments .pi-step-body .gop-card .gop-head{margin:0}',
    '#cloudif-publication-environments .pi-step-body .ghi-card .ghi-tabs{margin-top:0}',
    '@media(max-width:1100px){#cloudif-publication-environments .publication-workspace-tools{flex-wrap:wrap;overflow-x:visible}}',
    '@media(max-width:700px){#cloudif-publication-environments .pi-grid2{grid-template-columns:minmax(0,1fr)}#cloudif-publication-environments .pi-sec{padding:var(--s4,16px)}#cloudif-publication-environments .pi-step{padding:var(--s4,16px)}#cloudif-publication-environments .pi-step-head{grid-template-columns:auto minmax(0,1fr)}#cloudif-publication-environments .pi-step-head>.pi-pill{grid-column:2;justify-self:start}#cloudif-publication-environments .pi-actions>.pi-btn{flex:1 1 auto}#cloudif-publication-environments .pi-split{grid-template-columns:1fr}}',
    '@media(max-width:520px){#cloudif-publication-environments .pi-root{font-size:13.5px}#cloudif-publication-environments .pi-title{font-size:1.25rem}#cloudif-publication-environments .pi-sec{padding:var(--s3,12px);border-radius:var(--r-md,10px)}#cloudif-publication-environments .pi-step{padding:var(--s3,12px);border-radius:var(--r-md,10px)}#cloudif-publication-environments .pi-meta-row{grid-template-columns:1fr;gap:2px}#cloudif-publication-environments .pi-actions>.pi-btn{flex:1 1 100%}#cloudif-publication-environments .pi-actions .pi-spacer{display:none}#cloudif-publication-environments table.pi-table,#cloudif-publication-environments table.pi-table tbody,#cloudif-publication-environments table.pi-table tr,#cloudif-publication-environments table.pi-table td{display:block;width:100%}#cloudif-publication-environments table.pi-table thead{display:none}#cloudif-publication-environments table.pi-table tr{border-bottom:1px solid var(--rule,#dce2de);padding:var(--s2,8px) var(--s3,12px) var(--s3,12px)}#cloudif-publication-environments table.pi-table tr:last-child{border-bottom:0}#cloudif-publication-environments table.pi-table td{border:0;padding:2px 0}#cloudif-publication-environments table.pi-table td::before{content:attr(data-th);display:block;font-size:10px;font-weight:700;letter-spacing:.04em;text-transform:uppercase;color:var(--ink-3,#738078);margin-bottom:1px}#cloudif-publication-environments .pi-hook-url{max-width:none}}',
    '@media(max-width:390px){#cloudif-publication-environments .pi-sec{padding:var(--s2,8px);border-left:0;border-right:0;border-radius:0}#cloudif-publication-environments .pi-btn{font-size:.8rem;padding:0 10px}#cloudif-publication-environments .pi-actions>.pi-btn{flex:1 1 100%}#cloudif-publication-environments .pi-dialog{padding:var(--s4,16px)}#cloudif-publication-environments .pi-dialog-actions{flex-direction:column-reverse}#cloudif-publication-environments .pi-dialog-actions>.pi-btn{width:100%}}',
    '@media(prefers-reduced-motion:reduce){#cloudif-publication-environments .pi-root *,#cloudif-publication-environments .pi-skel-line{animation:none!important;transition:none!important}}'
  ].join('') + TAB_CSS;

  function ensureStyle() {
    if (document.getElementById(STYLE_ID)) return;
    var style = document.createElement('style');
    style.id = STYLE_ID;
    style.textContent = CSS;
    (document.head || document.documentElement).appendChild(style);
  }

  function tabShell(key, labels, panels, activeIndex) {
    var active = Math.max(0, Math.min(Number(activeIndex) || 0, panels.length - 1));
    var prefix = 'pi-' + key;
    var tabs = labels.map(function (label, index) {
      return '<button type="button" class="pi-tab" role="tab" id="' + prefix + '-tab-' + index + '"' +
        ' aria-controls="' + prefix + '-panel-' + index + '" aria-selected="' + (index === active ? 'true' : 'false') + '"' +
        ' tabindex="' + (index === active ? '0' : '-1') + '" data-pi-tab-index="' + index + '">' +
        '<span class="pi-tab-n" aria-hidden="true">' + (index + 1) + '</span><span>' + esc(label) + '</span></button>';
    }).join('');
    var panes = panels.map(function (html, index) {
      return '<div class="pi-panel" role="tabpanel" id="' + prefix + '-panel-' + index + '"' +
        ' aria-labelledby="' + prefix + '-tab-' + index + '"' + (index === active ? '' : ' hidden') + '>' + html + '</div>';
    }).join('');
    return '<div class="pi-tabs" data-pi-tabs="' + esc(key) + '"><div class="pi-tablist" role="tablist" aria-label="' + esc(labels.join(' / ')) + '">' + tabs + '</div>' + panes + '</div>';
  }

  function activateTab(button) {
    var wrap = button && button.closest ? button.closest('.pi-tabs') : null;
    var list = wrap ? wrap.querySelector('.pi-tablist') : null;
    if (!wrap || !list) return;
    var index = Number(button.getAttribute('data-pi-tab-index')) || 0;
    var buttons = list.querySelectorAll('[data-pi-tab-index]');
    for (var i = 0; i < buttons.length; i++) {
      var on = Number(buttons[i].getAttribute('data-pi-tab-index')) === index;
      buttons[i].setAttribute('aria-selected', on ? 'true' : 'false');
      buttons[i].tabIndex = on ? 0 : -1;
    }
    var panels = wrap.querySelectorAll('.pi-panel');
    for (var j = 0; j < panels.length; j++) { panels[j].hidden = j !== index; }
    var key = wrap.getAttribute('data-pi-tabs');
    if (key && state.uiTabs) { state.uiTabs[key] = index; }
  }

  function onTabKey(event) {
    var tab = event.target && event.target.closest ? event.target.closest('[data-pi-tab-index]') : null;
    if (!tab) return;
    var list = tab.closest('.pi-tablist');
    if (!list) return;
    var buttons = Array.prototype.slice.call(list.querySelectorAll('[data-pi-tab-index]'));
    var index = buttons.indexOf(tab);
    var next = null;
    if (event.key === 'ArrowRight') next = (index + 1) % buttons.length;
    else if (event.key === 'ArrowLeft') next = (index - 1 + buttons.length) % buttons.length;
    else if (event.key === 'Home') next = 0;
    else if (event.key === 'End') next = buttons.length - 1;
    if (next === null) return;
    event.preventDefault();
    buttons[next].focus();
    activateTab(buttons[next]);
  }

  /* ------------------------------------------------------------- normalize */

  function normalizeGithub(payload) {
    var source = (payload && (payload.github || payload.integration)) || {};
    var destination = source.destination || {};
    var credential = source.credential || {};
    var lastSync = source.lastSync || source.last_sync || null;
    var rawState = text(source.state || source.status || '');
    var stateName = rawState || (destination.repo ? 'active' : 'disabled');
    return {
      state: stateName,
      source: source.source || {},
      destination: {
        owner: text(destination.owner),
        repo: text(destination.repo),
        exists: destination.exists !== false
      },
      branches: text(source.branches),
      interval: source.interval || '10m0s',
      syncOnCommit: source.syncOnCommit !== false,
      credential: {
        present: !!(credential && credential.present),
        updatedAt: text(credential.updatedAt || credential.updated_at),
        updatedBy: text(credential.updatedBy || credential.updated_by)
      },
      lastSync: lastSync,
      blocked: stateName === 'blocked' || !!(source.source && source.source.readOnlyPullMirror === true && stateName !== 'active'),
      unavailable: stateName === 'unavailable'
    };
  }

  function normalizeHooks(payload) {
    var source = payload || {};
    if (Array.isArray(source)) source = { hooks: source };
    var list = source.hooks || source.items || source.entries || [];
    if (!Array.isArray(list)) list = [];
    return list.map(function (hook, index) {
      var secret = hook.secret || {};
      var managed = hook.managed !== undefined ? !!hook.managed : hook.remoteId !== undefined && hook.remoteId !== null;
      var rawEvents = hook.events || hook.events_json || [];
      if (typeof rawEvents === 'string') {
        try { rawEvents = JSON.parse(rawEvents); } catch (_) { rawEvents = [rawEvents]; }
      }
      return {
        key: String(hook.id !== undefined ? hook.id : (hook.remoteId !== undefined ? hook.remoteId : index)),
        id: hook.id !== undefined ? hook.id : hook.remoteId,
        remoteId: hook.remoteId !== undefined ? hook.remoteId : null,
        url: text(hook.url || (hook.config && hook.config.url)),
        events: Array.isArray(rawEvents) ? rawEvents.map(String) : [],
        secretPresent: !!(secret.present || hook.secretPresent),
        secretUpdatedAt: text(secret.updatedAt || secret.updated_at || hook.secretUpdatedAt),
        status: text(hook.status || (hook.active === false ? 'disabled' : 'pending')),
        lastDelivery: hook.lastDelivery || hook.last_delivery || null,
        managed: managed,
        system: !!hook.system || !!hook.systemManaged || /system/i.test(text(hook.origin))
      };
    });
  }

  function deriveStatus() {
    if (!state.featureEnabled) return 'error';
    if (!state.canView) return 'forbidden';
    if (!state.canManage) return 'forbidden';
    if (!state.github) return state.errorMessage ? 'error' : 'only-forgejo';
    var name = state.github.state;
    if (name === 'active' || name === 'pending') return 'active';
    if (name === 'error') return 'error';
    if (name === 'unavailable') return 'only-forgejo';
    return 'only-forgejo';
  }

  function seedForm() {
    var github = state.github || { destination: {}, branches: '', interval: '10m0s', syncOnCommit: true };
    var minutes = intervalMinutes(github.interval);
    if (minutes < 10) minutes = 10;
    if (minutes > 1440) minutes = 1440;
    state.saved = {
      owner: github.destination.owner || '',
      repo: github.destination.repo || '',
      branches: github.branches || 'main',
      interval: String(minutes),
      syncOnCommit: github.syncOnCommit !== false
    };
    state.form = {
      owner: state.saved.owner,
      repo: state.saved.repo,
      branches: state.saved.branches,
      interval: state.saved.interval,
      syncOnCommit: state.saved.syncOnCommit,
      credential: '',
      ack: false
    };
    state.dirty = false;
  }

  /* -------------------------------------------------------------- fetch/load */

  function applyData(integrations, hooksPayload, preserveForm) {
    var payload = integrations || {};
    state.data = payload;
    state.revision = Number(payload.revision || 0) || 0;
    state.featureEnabled = payload.featureEnabled !== false;
    var permissions = payload.permissions || {};
    state.canView = permissions.canView !== undefined ? !!permissions.canView : true;
    state.canManage = permissions.canManage !== undefined ? !!permissions.canManage : payload.canWrite !== false;
    state.github = normalizeGithub(payload);
    state.hooks = normalizeHooks(hooksPayload !== undefined ? hooksPayload : payload.hooks);
    state.hooksWarning = redact(text(payload.hooksWarning || payload.hooks_warning || ''));
    if (!preserveForm) seedForm();
  }

  function load() {
    var token = ++state.loadToken;
    var soft = !!(state.data && state.mounted);
    if (!soft) {
      state.status = 'loading';
      render();
    }
    state.errorMessage = '';
    state.controllers.forEach(function (controller) { try { controller.abort(); } catch (_) { /* ignora */ } });
    state.controllers = [];
    var base = apiBase();
    return Promise.all([
      fetchJSON(base),
      fetchJSON(base + '/hooks').catch(function () {
        return { ok: true, hooks: [] };
      })
    ]).then(function (results) {
      if (token !== state.loadToken || !state.mounted) return;
      applyData(results[0], results[1]);
      state.status = deriveStatus();
      render();
    }).catch(function (error) {
      if (token !== state.loadToken || !state.mounted) return;
      var status = Number(error && error.status ? error.status : 0);
      if (status === 401 || status === 403) {
        state.canView = false;
        state.status = 'forbidden';
      } else {
        state.errorMessage = (error && error.message) || 'Não foi possível carregar as integrações.';
        if (status === 404) state.featureEnabled = false;
        if (state.github) {
          state.status = deriveStatus();
          if (state.status === 'only-forgejo') state.status = 'error';
        } else {
          state.status = 'error';
          state.canManage = false;
        }
        setNotice('bad', state.errorMessage);
      }
      render();
    });
  }

  /* ------------------------------------------------------------------ render */

  function pill(kind, label, pulse) {
    return '<span class="pi-pill is-' + kind + (pulse ? ' is-pulse' : '') + '">' +
      '<span class="pi-pill-dot" aria-hidden="true"></span>' + esc(label) + '</span>';
  }

  function tag(value, category) {
    return '<span class="pi-tag pi-tag--' + esc(category) + '">' + esc(value) + '</span>';
  }

  var STEP_LIST = [
    { key: 'gitkomodo', n: 1, label: 'Git + Komodo' },
    { key: 'github-origin', n: 2, label: 'Origem GitHub' },
    { key: 'github-mirror', n: 3, label: 'Espelho → GitHub' },
    { key: 'hooks', n: 4, label: 'Webhooks' },
    { key: 'google', n: 5, label: 'Google' }
  ];

  function scopeHTML() {
    return '<div class="pi-scope">' +
      '<span class="pi-scope-mark" aria-hidden="true">i</span>' +
      '<p><strong>Escopo do projeto.</strong> As integrações abaixo são configuradas uma única vez no <strong>Preview</strong> ' +
      'e valem para o projeto e para todas as branches desse ambiente. <strong>Homologação</strong> e ' +
      '<strong>Produção</strong> apenas herdam o resultado e não são editadas aqui. O Forgejo é a fonte do ' +
      'código; o GitHub é opcional como origem (Passo 2) e, separadamente, como destino de um espelho de saída (Passo 3).</p>' +
      '</div>';
  }

  function piHeadHTML() {
    return '<header class="pi-head">' +
      '<div class="pi-head-text">' +
      '<span class="pi-eyebrow">Configuração do projeto</span>' +
      '<h1 class="pi-title">Integrações</h1>' +
      '<p class="pi-sub">Cinco passos para ligar código, repositório e login. Tudo o que você altera aqui vale para o ' +
      '<strong>Preview</strong>; Homologação e Produção usam o resultado.</p>' +
      '</div>' +
      '<span class="pi-env-pill"><span class="pi-pill-dot" aria-hidden="true"></span>Preview</span>' +
      '</header>';
  }

  function stepperHTML() {
    var buttons = STEP_LIST.map(function (item) {
      return '<button type="button" class="pi-jump" data-pi-action="jump-step" data-pi-jump="' + esc(item.key) + '">' +
        '<span class="pi-step-n" aria-hidden="true">' + item.n + '</span><span>' + esc(item.label) + '</span></button>';
    }).join('');
    return '<nav class="pi-stepper" aria-label="Passos de Integrações">' + buttons + '</nav>';
  }

  function stepHTML(key, number, title, subtitle, statusHTML, bodyHTML, titleId) {
    var headingId = titleId || ('pi-step-title-' + key);
    return '<section class="pi-step" data-pi-step="' + esc(key) + '" id="pi-step-' + esc(key) + '" aria-labelledby="' + esc(headingId) + '">' +
      '<header class="pi-step-head">' +
      '<span class="pi-step-n" aria-hidden="true">' + number + '</span>' +
      '<div class="pi-step-heading">' +
      '<h2 class="pi-step-title" id="' + esc(headingId) + '">' + esc(title) + '</h2>' +
      (subtitle ? '<p class="pi-step-sub">' + subtitle + '</p>' : '') +
      '</div>' +
      (statusHTML || '') +
      '</header>' +
      '<div class="pi-step-body">' + bodyHTML + '</div>' +
      '</section>';
  }

  function invokeAfterRender() {
    if (typeof state.afterRender !== 'function' || !state.host) return;
    try { state.afterRender(state.host); } catch (_) { /* uma extensão nunca derruba o painel */ }
  }

  function markCurrentStep(key) {
    if (!state.host) return;
    var current = key || state.currentStep || 'gitkomodo';
    try {
      var buttons = state.host.querySelectorAll('.pi-stepper .pi-jump');
      for (var i = 0; i < buttons.length; i++) {
        var on = buttons[i].getAttribute('data-pi-jump') === current;
        buttons[i].classList.toggle('is-current', on);
        if (on) buttons[i].setAttribute('aria-current', 'step'); else buttons[i].removeAttribute('aria-current');
      }
    } catch (_) { /* ignora */ }
  }

  function gitKomodoStep() {
    var hasData = !!(state.data && typeof state.data === 'object');
    var source = hasData ? (state.data.source || {}) : {};
    var linked = !!source.linked;
    var forgejo = text(source.forgejoRepo || '');
    var url = text(source.url || '');
    var status = !hasData ? pill('muted', 'Indisponível') : (linked ? pill('ok', 'Vinculado') : pill('warn', 'Não vinculado'));
    var body = hasData ? ('<dl class="pi-meta">' +
      '<div class="pi-meta-row"><dt>Repositório (Forgejo)</dt><dd>' +
      (forgejo ? '<code>' + esc(forgejo) + '</code>' : '<span class="pi-help">Nenhum repositório vinculado ao projeto.</span>') +
      '</dd></div>' +
      '<div class="pi-meta-row"><dt>Stack (Komodo)</dt><dd>' +
      (linked ? 'vinculada na aba Git + Komodo' : 'sem vínculo neste momento') + '</dd></div>' +
      '<div class="pi-meta-row"><dt>Uso nos outros passos</dt><dd>o repositório Forgejo é a fonte do espelho de saída e dos webhooks</dd></div>' +
      '</dl>') :
      '<p class="pi-help">Não foi possível consultar o vínculo do repositório agora. Abra a aba Git + Komodo para ver o estado atual.</p>';
    body += '<div class="pi-actions">' +
      '<a class="pi-btn pi-btn--primary" href="/cloudiff/portal/?tab=git&project=' + encodeURIComponent(state.slug) + '">Abrir Git + Komodo</a>' +
      (url ? '<a class="pi-btn pi-btn--quiet" href="' + esc(url) + '" target="_blank" rel="noopener">Abrir repositório no Forgejo</a>' : '') +
      '</div>' +
      '<p class="pi-help">O vínculo entre repositório e stack é feito na aba <strong>Git + Komodo</strong>. ' +
      'Este passo só mostra o estado atual e reaproveita o vínculo nos passos seguintes.</p>';
    return stepHTML('gitkomodo', 1, 'Git + Komodo',
      'Vínculo do repositório Forgejo e da stack no Komodo usados por este projeto.', status, body);
  }

  function githubOriginStep() {
    var body = '<div id="cloudiff-github-integration-host" class="pi-ext-host" data-pi-ext="github"></div>';
    return stepHTML('github-origin', 2, 'Origem GitHub (opcional)',
      'Use o GitHub como origem do código (opcional): credencial guardada no OpenBao, repositório, branch padrão e segredo do webhook. Sem GitHub, o projeto continua no Forgejo; pausar ou desvincular preserva o repositório e o histórico.',
      pill('muted', 'Opcional'), body);
  }

  function googleStep() {
    var body = '<div id="cloudiff-google-oauth-host" class="pi-ext-host" data-pi-ext="google"></div>';
    return stepHTML('google', 5, 'Login com Google (OAuth)',
      'Login dos usuários nos previews do projeto via Google. Cole o Client ID e o Client Secret do cliente OAuth; o segredo vai para o cofre e nunca volta para a tela.',
      pill('muted', 'Por projeto'), body);
  }

  function noticeHTML() {
    if (state.notice && state.notice.text) {
      return '<div class="pi-live is-' + esc(state.notice.kind) + '" id="pi-live" role="status" aria-live="polite">' +
        esc(state.notice.text) + '</div>';
    }
    return '<div class="pi-live" id="pi-live" role="status" aria-live="polite"></div>';
  }

  function setNotice(kind, message) {
    state.notice = { kind: kind, text: text(redact(message)).slice(0, 400) };
    if (!state.host) return;
    var live = state.host.querySelector('#pi-live');
    if (live) {
      live.textContent = state.notice.text;
      live.className = 'pi-live is-' + kind;
    }
  }

  function loadingHTML() {
    var skeleton = function (title) {
      return '<section class="pi-step pi-step--loading" aria-busy="true">' +
        '<div class="pi-step-head"><span class="pi-step-n" aria-hidden="true">·</span><div class="pi-step-heading">' +
        '<h2 class="pi-step-title">' + esc(title) + '</h2></div>' + pill('muted', 'Carregando', true) + '</div>' +
        '<div class="pi-step-body"><p class="pi-help">Carregando integrações… Consultando Forgejo e GitHub.</p>' +
        '<div class="pi-skel"><span class="pi-skel-line"></span><span class="pi-skel-line"></span>' +
        '<span class="pi-skel-line"></span></div></div></section>';
    };
    return '<div class="pi-root" data-state="loading" aria-busy="true">' +
      piHeadHTML() + scopeHTML() + stepperHTML() + '<div class="pi-steps">' + skeleton('Integrações do projeto') + '</div>' +
      noticeHTML() + '</div>';
  }

  function featureDisabledHTML() {
    return '<div class="pi-sec"><div class="pi-diag pi-diag--warn">' +
      '<p class="pi-diag-title"><span class="pi-diag-mark" aria-hidden="true">!</span>' +
      'Integrações desativadas neste ambiente</p>' +
      '<p class="pi-diag-cause">A funcionalidade está protegida por <code>CLOUDIF_INTEGRATIONS_ENABLED=0</code>. ' +
      'Nenhum espelho ou webhook é criado enquanto a flag estiver desligada.</p>' +
      '<div class="pi-diag-actions"><button type="button" class="pi-btn" data-pi-action="retry">Verificar de novo</button></div>' +
      '</div></div>';
  }

  function forbiddenHTML() {
    var summary = '';
    if (state.github && (state.github.destination.repo || state.github.state === 'active')) {
      summary = '<dl class="pi-meta" style="margin-top:var(--s4,16px)">' +
        '<div class="pi-meta-row"><dt>Situação</dt><dd>' + githubPill() + '</dd></div>' +
        '<div class="pi-meta-row"><dt>Destino</dt><dd><code>' +
        esc((state.github.destination.owner || '—') + '/' + (state.github.destination.repo || '—')) + '</code></dd></div>' +
        '<div class="pi-meta-row"><dt>Branches</dt><dd><code>' +
        esc(state.github.branches || '—') + '</code></dd></div></dl>';
    }
    return '<div class="pi-sec"><div class="pi-forbid" role="note">' +
      '<p class="pi-forbid-mark" aria-hidden="true">!</p>' +
      '<h2 class="pi-forbid-title">Você pode ver o projeto, mas não configurar integrações</h2>' +
      '<p>Somente o dono, um administrador do projeto ou um administrador CloudIF podem habilitar o ' +
      'espelho no GitHub, cadastrar webhooks e rotacionar secrets. Peça a um responsável para ajustar ' +
      'seu papel em <strong>Permissões</strong>.</p>' +
      summary +
      '</div><div class="pi-actions">' +
      '<button type="button" class="pi-btn" data-pi-action="request-access">Solicitar acesso</button>' +
      '<button type="button" class="pi-btn pi-btn--quiet" data-pi-action="retry">Atualizar</button>' +
      '</div></div>';
  }

  function githubPill() {
    var github = state.github || {};
    if (github.blocked) return pill('warn', 'Bloqueado');
    if (github.unavailable) return pill('warn', 'Sem repositório');
    if (github.state === 'active') {
      if (github.lastSync && github.lastSync.result === 'error') return pill('bad', 'Erro de sincronização');
      return pill('ok', 'Espelho ativo');
    }
    if (github.state === 'pending') return pill('warn', 'Sincronizando', true);
    if (github.state === 'error') return pill('bad', 'Erro de sincronização');
    return pill('muted', 'Só Forgejo');
  }

  function checkItem(ok, label) {
    return '<li><span class="pi-check" data-ok="' + (ok ? 'true' : 'false') + '" aria-hidden="true">' +
      (ok ? '✓' : '×') + '</span><span>' + label + '</span></li>';
  }

  function gitConfigPanel() {
    var form = state.form || {};
    return '<label class="pi-field" for="pi-branches"><span class="pi-field-label">Branches espelhadas</span>' +
      '<input class="pi-input pi-mono" id="pi-branches" name="branches" type="text" spellcheck="false" autocomplete="off" value="' + esc(form.branches) + '"><span class="pi-help">Alterar o filtro remove do GitHub as branches que saírem da lista.</span></label>' +
      '<label class="pi-field" for="pi-interval"><span class="pi-field-label">Intervalo (minutos)</span>' +
      '<input class="pi-input" id="pi-interval" name="interval" type="number" inputmode="numeric" min="10" max="1440" step="1" value="' + esc(form.interval) + '"></label>' +
      '<div class="pi-switch"><input type="checkbox" id="pi-sync-commit" name="sync_on_commit"' + (form.syncOnCommit ? ' checked' : '') + '>' +
      '<label for="pi-sync-commit">Sincronizar a cada commit<small>Além do intervalo configurado.</small></label></div>' +
      '<label class="pi-field" for="pi-credential"><span class="pi-field-label">Substituir o token do GitHub</span>' +
      '<input class="pi-input pi-secret" id="pi-credential" name="credential" type="password" autocomplete="new-password" spellcheck="false" placeholder="deixe em branco para manter o atual"><span class="pi-help">A credencial atual não é retornada pelo servidor. Salvar sem digitar mantém a que está gravada; digitar substitui e o valor não é reexibido.</span></label>' +
      '<div class="pi-actions">' +
      '<button type="button" class="pi-btn pi-btn--primary" id="pi-save" disabled aria-describedby="pi-save-reason">' + (state.busy ? esc(state.busyLabel || 'Salvando…') : 'Salvar alterações') + '</button>' +
      '<span class="pi-spacer"></span>' +
      '<button type="button" class="pi-btn pi-btn--danger" id="pi-disable" data-pi-action="ask-disable"' + (state.busy ? ' disabled' : '') + '>Desabilitar</button></div>' +
      '<p class="pi-help" id="pi-save-reason" role="status"></p>';
  }

  function gitEnablePanel() {
    var form = state.form || {};
    var github = state.github || {};
    var source = (github.source && (github.source.forgejoRepo || github.source.repo)) || '';
    return '<div class="pi-split">' +
      '<label class="pi-field" for="pi-owner"><span class="pi-field-label">Owner no GitHub ' + requireMark() + '</span>' +
      '<input class="pi-input pi-mono" id="pi-owner" name="owner" type="text" spellcheck="false" autocomplete="off" placeholder="fine-composite" value="' + esc(form.owner) + '" aria-describedby="pi-owner-help" required>' +
      '<span class="pi-help" id="pi-owner-help">Conta ou organização que recebe o espelho.</span></label>' +
      '<label class="pi-field" for="pi-repo"><span class="pi-field-label">Repositório de destino ' + requireMark() + '</span>' +
      '<input class="pi-input pi-mono" id="pi-repo" name="repo" type="text" spellcheck="false" autocomplete="off" placeholder="sgrep-v2-cloudiff-mirror" value="' + esc(form.repo) + '" aria-describedby="pi-repo-help" required>' +
      '<span class="pi-help" id="pi-repo-help">Precisa existir no GitHub: o Forgejo não cria repositório por push.</span></label></div>' +
      '<label class="pi-field" for="pi-branches"><span class="pi-field-label">Branches espelhadas ' + requireMark() + '</span>' +
      '<input class="pi-input pi-mono" id="pi-branches" name="branches" type="text" spellcheck="false" autocomplete="off" value="' + esc(form.branches) + '" aria-describedby="pi-branches-help" required>' +
      '<span class="pi-help pi-help--warn" id="pi-branches-help">Sem filtro o Forgejo usa <code>git push --mirror</code> e apaga no GitHub as branches que não existem aqui. Liste explicitamente, separadas por vírgula; aceita glob (<code>main, release/*</code>).</span></label>' +
      '<label class="pi-field" for="pi-interval"><span class="pi-field-label">Intervalo de sincronização (minutos) ' + requireMark() + '</span>' +
      '<input class="pi-input" id="pi-interval" name="interval" type="number" inputmode="numeric" min="10" max="1440" step="1" value="' + esc(form.interval) + '" aria-describedby="pi-interval-help" required>' +
      '<span class="pi-help" id="pi-interval-help">Entre 10 e 1440. O Forgejo recusa intervalo abaixo de 10 min. O envio por commit não substitui o intervalo.</span></label>' +
      '<div class="pi-switch"><input type="checkbox" id="pi-sync-commit" name="sync_on_commit"' + (form.syncOnCommit ? ' checked' : '') + '>' +
      '<label for="pi-sync-commit">Sincronizar a cada commit<small>Envia assim que um commit chega ao Forgejo, além do intervalo.</small></label></div>' +
      '<label class="pi-field" for="pi-credential"><span class="pi-field-label">Token do GitHub ' + requireMark() + '</span>' +
      '<input class="pi-input pi-secret" id="pi-credential" name="credential" type="password" autocomplete="new-password" spellcheck="false" placeholder="cole o token fine-grained" aria-describedby="pi-credential-help" required>' +
      '<span class="pi-help" id="pi-credential-help">Fine-grained, restrito a este repositório, com <strong>Contents: read/write</strong> e <strong>Workflows: read/write</strong> quando houver <code>.github/workflows</code>. O valor é gravado cifrado e nunca volta para o navegador.</span></label>' +
      '<div class="pi-switch"><input type="checkbox" id="pi-ack" name="ack"' + (form.ack ? ' checked' : '') + '>' +
      '<label for="pi-ack">Entendo que o espelho força o envio<small>O Forgejo faz <code>git push --mirror</code> no destino e pode sobrescrever o histórico do repositório no GitHub.</small></label></div>' +
      '<div class="pi-actions">' +
      '<button type="button" class="pi-btn pi-btn--primary" id="pi-enable" disabled aria-describedby="pi-enable-reason">' + (state.busy ? esc(state.busyLabel || 'Habilitando…') : 'Habilitar espelho') + '</button>' +
      '<span class="pi-spacer"></span><span class="pi-help">Fonte: <code>' + esc(source || '—') + '</code></span></div>' +
      '<p class="pi-help" id="pi-enable-reason" role="status"></p>';
  }

  function gitRepoPanel() {
    var active = state.status === 'active';
    var github = state.github || {};
    if (active) {
      return gitRepoSummary() +
        '<div class="pi-diag pi-diag--ok" style="margin-top:var(--s4,16px)"><p class="pi-diag-title"><span class="pi-diag-mark" aria-hidden="true">✓</span>Espelho de saída ativo</p>' +
        '<p class="pi-diag-cause">O Forgejo envia para o GitHub no intervalo e/ou a cada commit. O botão de sincronização fica na aba Testar.</p></div>';
    }
    return '<div class="pi-diag pi-diag--warn"><p class="pi-diag-title"><span class="pi-diag-mark" aria-hidden="true">!</span>Antes de habilitar</p><ul class="pi-checks">' +
      checkItem(true, 'O repositório de destino existe no GitHub e está vazio ou tem o mesmo histórico do Forgejo.') +
      checkItem(true, 'O destino <strong>não é</strong> o mesmo repositório de onde este projeto sincroniza a origem.') +
      checkItem(true, 'O token é fine-grained, de um usuário de serviço, e cabe em rotação.') +
      '</ul></div>' +
      '<dl class="pi-meta" style="margin-top:var(--s4,16px)">' +
      '<div class="pi-meta-row"><dt>Fonte</dt><dd><code>' + esc((github.source && (github.source.forgejoRepo || github.source.repo)) || '—') + '</code></dd></div>' +
      '<div class="pi-meta-row"><dt>Direção</dt><dd>Forgejo → GitHub (mão única)</dd></div>' +
      '<div class="pi-meta-row"><dt>Credencial</dt><dd>write-only · nunca reexibida</dd></div></dl>';
  }

  function githubSection() {
    var ghEdge = state.github || {};
    var title = 'Espelho Forgejo → GitHub';
    var sub = 'Cópia de saída (push) em mão única: o Forgejo continua sendo a fonte e envia as branches selecionadas para um repositório no GitHub. O GitHub nunca escreve de volta no Forgejo.';
    if (ghEdge.blocked || ghEdge.unavailable || (state.status === 'error' && !ghEdge.lastSync)) {
      return stepHTML('github-mirror', 3, title, sub, githubPill(), githubBody(), 'pi-sec-github');
    }
    var panels = state.status === 'active'
      ? [gitConfigPanel(), gitRepoPanel(), gitTestSummary()]
      : [gitEnablePanel(), gitRepoPanel(), gitTestSummary()];
    return stepHTML('github-mirror', 3, title, sub, githubPill(),
      tabShell('github', ['Configurar', 'Repositório', 'Testar'], panels, state.uiTabs.github), 'pi-sec-github');
  }

  function gitRepoSummary() {
    var github = state.github || {};
    var lastSync = github.lastSync || {};
    var form = state.form || {};
    var destination = github.destination ? ((github.destination.owner || '—') + '/' + (github.destination.repo || '—')) : '—';
    var source = (github.source && (github.source.forgejoRepo || github.source.repo)) || '—';
    var credential = github.credential && github.credential.present
      ? '<span class="pi-secret-tag">definida' + (github.credential.updatedAt ? ' em ' + esc(fmtDate(github.credential.updatedAt)) : '') + '</span>'
      : '<span class="pi-help">não definida</span>';
    var syncOk = !lastSync.result || lastSync.result === 'ok';
    return '<dl class="pi-meta">' +
      '<div class="pi-meta-row"><dt>Destino</dt><dd><code>' + esc(destination) + '</code></dd></div>' +
      '<div class="pi-meta-row"><dt>Fonte</dt><dd><code>' + esc(source) + '</code></dd></div>' +
      '<div class="pi-meta-row"><dt>Branches</dt><dd><code>' + esc(form.branches || '—') + '</code></dd></div>' +
      '<div class="pi-meta-row"><dt>Intervalo</dt><dd>' + esc(form.interval || '—') + ' min' + (form.syncOnCommit ? ' · a cada commit' : '') + '</dd></div>' +
      '<div class="pi-meta-row"><dt>Credencial</dt><dd>' + credential + '</dd></div>' +
      '<div class="pi-meta-row"><dt>Última sincronização</dt><dd>' + (lastSync.at ? esc(fmtDate(lastSync.at)) : '—') + (lastSync.branchesPushed ? ' · ' + esc(lastSync.branchesPushed) + ' branches' : '') + '</dd></div>' +
      '<div class="pi-meta-row"><dt>Resultado</dt><dd>' + (syncOk ? pill('ok', 'Enviado') : pill('bad', 'Falhou' + (fmtCode(lastSync.httpCode) ? ' (' + fmtCode(lastSync.httpCode) + ')' : ''))) + '</dd></div>' +
      '</dl><p class="pi-help">Somente leitura. Para alterar, use a aba Configurar.</p>';
  }

  function gitTestSummary() {
    if (state.status !== 'active') {
      return '<div class="pi-diag pi-diag--warn"><p class="pi-diag-title"><span class="pi-diag-mark" aria-hidden="true">!</span>Espelho ainda não habilitado</p>' +
        '<p class="pi-diag-cause">Preencha a aba Configurar. Antes de habilitar, use o botão para conferir se o destino existe e está acessível.</p></div>' +
        '<div class="pi-actions"><button type="button" class="pi-btn" data-pi-action="retry">Verificar destino</button></div>';
    }
    var github = state.github || {};
    var lastSync = github.lastSync || {};
    var syncOk = !lastSync.result || lastSync.result === 'ok';
    return '<div class="pi-diag ' + (syncOk ? 'pi-diag--ok' : 'pi-diag--warn') + '">' +
      '<p class="pi-diag-title"><span class="pi-diag-mark" aria-hidden="true">' + (syncOk ? '✓' : '!') + '</span>' +
      (syncOk ? 'Espelho operando' : 'Última sincronização falhou') + '</p>' +
      '<p class="pi-diag-cause">' + (lastSync.at ? 'Último envio: ' + esc(fmtDate(lastSync.at)) + '. ' : 'Sem envio registrado. ') +
      'O resultado é lido do Forgejo; o botão apenas enfileira a sincronização.</p></div>' +
      '<div class="pi-actions"><button type="button" class="pi-btn" data-pi-action="retry-sync">Sincronizar agora</button>' +
      '<button type="button" class="pi-btn pi-btn--quiet" data-pi-action="retry">Verificar destino</button></div>' +
      '<p class="pi-help">Se falhar, confira o destino e a credencial na aba Repositório e o token em Configurar.</p>';
  }

  function githubBody() {
    var github = state.github || {};
    if (github.blocked) return blockedBody();
    if (github.unavailable) return unavailableBody();
    if (state.status === 'error') {
      if (state.errorMessage && !github.lastSync) return errorLoadBody();
      return errorBody();
    }
    if (state.status === 'active') return activeForm();
    return enableForm();
  }

  function blockedBody() {
    var source = (state.github.source && (state.github.source.forgejoRepo || state.github.source.repo)) || 'repositório do projeto';
    return '<div class="pi-diag pi-diag--warn">' +
      '<p class="pi-diag-title"><span class="pi-diag-mark" aria-hidden="true">!</span>' +
      'Este repositório é espelho de entrada — o envio para o GitHub está bloqueado</p>' +
      '<p class="pi-diag-cause">O repositório <code>' + esc(source) + '</code> no Forgejo é um ' +
      '<strong>pull mirror</strong> que copia do GitHub. Criar um push mirror nele fecharia um laço ' +
      '(pull e push no mesmo repositório) e um force push poderia apagar branches na origem.</p>' +
      '<ul class="pi-checks">' +
      checkItem(false, 'Origem declarada como pull mirror (<code>mirror=true</code>).') +
      checkItem(true, 'Projeto com repositório nativo do Forgejo habilita o espelho normalmente.') +
      checkItem(true, 'Webhooks continuam disponíveis: eles não copiam código e não criam laço.') +
      '</ul>' +
      '<div class="pi-diag-actions">' +
      '<button type="button" class="pi-btn" data-pi-action="open-forgejo">Abrir repositório no Forgejo</button>' +
      '<button type="button" class="pi-btn pi-btn--quiet" data-pi-action="retry">Verificar de novo</button>' +
      '</div></div>' +
      '<div class="pi-actions"><button type="button" class="pi-btn pi-btn--primary" id="pi-enable" disabled ' +
      'aria-describedby="pi-enable-reason">Habilitar espelho</button>' +
      '<span class="pi-spacer"></span><span class="pi-help">Bloqueado por segurança — não é falta de permissão.</span></div>' +
      '<p class="pi-help" id="pi-enable-reason" role="status">Bloqueado: a origem é um pull mirror.</p>';
  }

  function unavailableBody() {
    return '<div class="pi-diag pi-diag--warn">' +
      '<p class="pi-diag-title"><span class="pi-diag-mark" aria-hidden="true">!</span>' +
      'Projeto sem repositório Forgejo vinculado</p>' +
      '<p class="pi-diag-cause">A aba usa o repositório Forgejo do projeto como fonte do espelho. ' +
      'Vincule o repositório em <strong>Git + Komodo</strong> antes de habilitar o envio ao GitHub.</p>' +
      '<div class="pi-diag-actions">' +
      '<button type="button" class="pi-btn" data-pi-action="retry">Verificar de novo</button>' +
      '</div></div>' +
      '<div class="pi-actions"><button type="button" class="pi-btn pi-btn--primary" id="pi-enable" disabled ' +
      'aria-describedby="pi-enable-reason">Habilitar espelho</button></div>' +
      '<p class="pi-help" id="pi-enable-reason" role="status">Vincule um repositório Forgejo ao projeto.</p>';
  }

  function errorLoadBody() {
    return '<div class="pi-diag">' +
      '<p class="pi-diag-title"><span class="pi-diag-mark" aria-hidden="true">!</span>' +
      'Não foi possível carregar as integrações</p>' +
      '<p class="pi-diag-cause">' + esc(state.errorMessage || 'Falha de comunicação com o servidor.') + '</p>' +
      '<div class="pi-diag-actions"><button type="button" class="pi-btn pi-btn--primary" data-pi-action="retry">Tentar novamente</button></div>' +
      '</div>';
  }

  function requireMark() {
    return '<span class="pi-req" aria-hidden="true">*</span>';
  }

  function enableForm() {
    var form = state.form || {};
    var github = state.github || {};
    var source = (github.source && (github.source.forgejoRepo || github.source.repo)) || '';
    return '<div class="pi-grid2"><div>' +
      '<div class="pi-split">' +
      '<label class="pi-field" for="pi-owner"><span class="pi-field-label">Owner no GitHub ' + requireMark() + '</span>' +
      '<input class="pi-input pi-mono" id="pi-owner" name="owner" type="text" spellcheck="false" autocomplete="off" ' +
      'placeholder="fine-composite" value="' + esc(form.owner) + '" aria-describedby="pi-owner-help" required>' +
      '<span class="pi-help" id="pi-owner-help">Conta ou organização que recebe o espelho.</span></label>' +
      '<label class="pi-field" for="pi-repo"><span class="pi-field-label">Repositório de destino ' + requireMark() + '</span>' +
      '<input class="pi-input pi-mono" id="pi-repo" name="repo" type="text" spellcheck="false" autocomplete="off" ' +
      'placeholder="sgrep-v2-cloudiff-mirror" value="' + esc(form.repo) + '" aria-describedby="pi-repo-help" required>' +
      '<span class="pi-help" id="pi-repo-help">Precisa existir no GitHub: o Forgejo não cria repositório por push.</span></label>' +
      '</div>' +
      '<label class="pi-field" for="pi-branches"><span class="pi-field-label">Branches espelhadas ' + requireMark() + '</span>' +
      '<input class="pi-input pi-mono" id="pi-branches" name="branches" type="text" spellcheck="false" autocomplete="off" ' +
      'value="' + esc(form.branches) + '" aria-describedby="pi-branches-help" required>' +
      '<span class="pi-help pi-help--warn" id="pi-branches-help">Sem filtro o Forgejo usa <code>git push --mirror</code> ' +
      'e apaga no GitHub as branches que não existem aqui. Liste explicitamente, separadas por vírgula; aceita glob ' +
      '(<code>main, release/*</code>).</span></label>' +
      '<label class="pi-field" for="pi-interval"><span class="pi-field-label">Intervalo de sincronização (minutos) ' + requireMark() + '</span>' +
      '<input class="pi-input" id="pi-interval" name="interval" type="number" inputmode="numeric" min="10" max="1440" step="1" ' +
      'value="' + esc(form.interval) + '" aria-describedby="pi-interval-help" required>' +
      '<span class="pi-help" id="pi-interval-help">Entre 10 e 1440. O Forgejo recusa intervalo abaixo de 10 min. ' +
      'O envio por commit não substitui o intervalo.</span></label>' +
      '<div class="pi-switch"><input type="checkbox" id="pi-sync-commit" name="sync_on_commit"' + (form.syncOnCommit ? ' checked' : '') + '>' +
      '<label for="pi-sync-commit">Sincronizar a cada commit<small>Envia assim que um commit chega ao Forgejo, além do intervalo.</small></label></div>' +
      '<label class="pi-field" for="pi-credential"><span class="pi-field-label">Token do GitHub ' + requireMark() + '</span>' +
      '<input class="pi-input pi-secret" id="pi-credential" name="credential" type="password" autocomplete="new-password" ' +
      'spellcheck="false" placeholder="cole o token fine-grained" aria-describedby="pi-credential-help" required>' +
      '<span class="pi-help" id="pi-credential-help">Fine-grained, restrito a este repositório, com ' +
      '<strong>Contents: read/write</strong> e <strong>Workflows: read/write</strong> quando houver ' +
      '<code>.github/workflows</code>. O valor é gravado cifrado e nunca volta para o navegador.</span></label>' +
      '<div class="pi-switch"><input type="checkbox" id="pi-ack" name="ack"' + (form.ack ? ' checked' : '') + '>' +
      '<label for="pi-ack">Entendo que o espelho força o envio<small>O Forgejo faz <code>git push --mirror</code> no destino ' +
      'e pode sobrescrever o histórico do repositório no GitHub.</small></label></div>' +
      '</div><aside>' +
      '<div class="pi-diag pi-diag--warn"><p class="pi-diag-title"><span class="pi-diag-mark" aria-hidden="true">!</span>' +
      'Antes de habilitar</p><ul class="pi-checks">' +
      checkItem(true, 'O repositório de destino existe no GitHub e está vazio ou tem o mesmo histórico do Forgejo.') +
      checkItem(true, 'O destino <strong>não é</strong> o mesmo repositório de onde este projeto sincroniza a origem.') +
      checkItem(true, 'O token é fine-grained, de um usuário de serviço, e cabe em rotação.') +
      '</ul></div>' +
      '<dl class="pi-meta">' +
      '<div class="pi-meta-row"><dt>Fonte</dt><dd><code>' + esc(source || '—') + '</code></dd></div>' +
      '<div class="pi-meta-row"><dt>Direção</dt><dd>Forgejo → GitHub (mão única)</dd></div>' +
      '<div class="pi-meta-row"><dt>Credencial</dt><dd>write-only · nunca reexibida</dd></div>' +
      '</dl></aside></div>' +
      '<div class="pi-actions">' +
      '<button type="button" class="pi-btn pi-btn--primary" id="pi-enable" disabled aria-describedby="pi-enable-reason">' +
      (state.busy ? esc(state.busyLabel || 'Habilitando…') : 'Habilitar espelho') + '</button>' +
      '<span class="pi-spacer"></span>' +
      '<button type="button" class="pi-btn pi-btn--quiet" data-pi-action="retry">Verificar destino</button>' +
      '</div>' +
      '<p class="pi-help" id="pi-enable-reason" role="status"></p>';
  }

  function activeForm() {
    var form = state.form || {};
    var github = state.github || {};
    var lastSync = github.lastSync || {};
    var syncOk = !lastSync.result || lastSync.result === 'ok';
    var destination = (github.destination.owner || '—') + '/' + (github.destination.repo || '—');
    return '<div class="pi-grid2"><div>' +
      '<dl class="pi-meta" style="margin-bottom:var(--s4,16px)">' +
      '<div class="pi-meta-row"><dt>Destino</dt><dd><code>' + esc(destination) + '</code></dd></div>' +
      '<div class="pi-meta-row"><dt>Fonte</dt><dd><code>' +
      esc((github.source && (github.source.forgejoRepo || github.source.repo)) || '—') + '</code></dd></div>' +
      '<div class="pi-meta-row"><dt>Credencial</dt><dd>' +
      (github.credential && github.credential.present
        ? '<span class="pi-secret-tag">definida' + (github.credential.updatedAt ? ' em ' + esc(fmtDate(github.credential.updatedAt)) : '') + '</span>'
        : '<span class="pi-help">não definida</span>') + '</dd></div>' +
      '<div class="pi-meta-row"><dt>Última sincronização</dt><dd>' +
      (lastSync.at ? esc(fmtDate(lastSync.at)) : '—') +
      (lastSync.branchesPushed ? ' · ' + esc(lastSync.branchesPushed) + ' branches' : '') + '</dd></div>' +
      '<div class="pi-meta-row"><dt>Resultado</dt><dd>' +
      (syncOk ? pill('ok', 'Enviado') : pill('bad', 'Falhou' + (fmtCode(lastSync.httpCode) ? ' (' + fmtCode(lastSync.httpCode) + ')' : ''))) +
      '</dd></div></dl>' +
      '<label class="pi-field" for="pi-branches"><span class="pi-field-label">Branches espelhadas</span>' +
      '<input class="pi-input pi-mono" id="pi-branches" name="branches" type="text" spellcheck="false" autocomplete="off" ' +
      'value="' + esc(form.branches) + '"><span class="pi-help">Alterar o filtro remove do GitHub as branches que saírem da lista.</span></label>' +
      '<label class="pi-field" for="pi-interval"><span class="pi-field-label">Intervalo (minutos)</span>' +
      '<input class="pi-input" id="pi-interval" name="interval" type="number" inputmode="numeric" min="10" max="1440" step="1" ' +
      'value="' + esc(form.interval) + '"></label>' +
      '<div class="pi-switch"><input type="checkbox" id="pi-sync-commit" name="sync_on_commit"' + (form.syncOnCommit ? ' checked' : '') + '>' +
      '<label for="pi-sync-commit">Sincronizar a cada commit<small>Além do intervalo configurado.</small></label></div>' +
      '<label class="pi-field" for="pi-credential"><span class="pi-field-label">Substituir o token do GitHub</span>' +
      '<input class="pi-input pi-secret" id="pi-credential" name="credential" type="password" autocomplete="new-password" ' +
      'spellcheck="false" placeholder="deixe em branco para manter o atual"><span class="pi-help">A credencial atual não é ' +
      'retornada pelo servidor. Salvar sem digitar mantém a que está gravada; digitar substitui e o valor não é reexibido.</span></label>' +
      '</div><aside><div class="pi-diag pi-diag--ok"><p class="pi-diag-title">' +
      '<span class="pi-diag-mark" aria-hidden="true">✓</span>Espelho de saída ativo</p>' +
      '<p class="pi-diag-cause">O Forgejo envia para o GitHub no intervalo e/ou a cada commit. ' +
      'Este botão apenas enfileira a sincronização; o resultado é lido do Forgejo.</p></div>' +
      (state.hooks.some(function (hook) { return !hook.managed; })
        ? '<div class="pi-notice pi-notice--warn"><strong>Hooks externos.</strong> Existem hooks no repositório que ' +
          'não foram criados pelo Portal; eles aparecem como somente leitura e continuam ativos.</div>'
        : '') +
      '</aside></div>' +
      '<div class="pi-actions">' +
      '<button type="button" class="pi-btn pi-btn--primary" id="pi-save" disabled aria-describedby="pi-save-reason">' +
      (state.busy ? esc(state.busyLabel || 'Salvando…') : 'Salvar alterações') + '</button>' +
      '<button type="button" class="pi-btn" id="pi-sync"' + (state.busy ? ' disabled' : '') + '>Sincronizar agora</button>' +
      '<span class="pi-spacer"></span>' +
      '<button type="button" class="pi-btn pi-btn--danger" id="pi-disable" data-pi-action="ask-disable"' +
      (state.busy ? ' disabled' : '') + '>Desabilitar</button>' +
      '</div>' +
      '<p class="pi-help" id="pi-save-reason" role="status"></p>';
  }

  function errorBody() {
    var github = state.github || {};
    var lastSync = github.lastSync || {};
    var code = fmtCode(lastSync.httpCode);
    var message = redact(text(lastSync.message || state.errorMessage || 'A sincronização falhou.'));
    var lastOk = text(lastSync.lastSuccessAt || lastSync.previousAt || '');
    return '<div class="pi-diag">' +
      '<p class="pi-diag-title"><span class="pi-diag-mark" aria-hidden="true">!</span>' +
      'A sincronização falhou' + (lastSync.at ? ' — ' + esc(fmtDate(lastSync.at)) : '') + '</p>' +
      '<p class="pi-diag-cause"><strong>Causa:</strong> ' + esc(message) +
      (code ? ' (HTTP ' + esc(code) + ')' : '') + '. O token pode estar revogado ou sem permissão de escrita no destino.</p>' +
      '<ul class="pi-checks">' +
      checkItem(true, 'Forgejo acessível e repositório de origem íntegro.') +
      checkItem(!!(github.destination && github.destination.exists), 'Destino <code>' +
        esc((github.destination.owner || '—') + '/' + (github.destination.repo || '—')) + '</code> existe no GitHub.') +
      checkItem(!code || Number(code) < 400, 'Credencial do GitHub com permissão de escrita' + (code ? ' (HTTP ' + esc(code) + ')' : '') + '.') +
      checkItem(!!lastOk, lastOk ? 'Último envio bem-sucedido: ' + esc(fmtDate(lastOk)) + '.' : 'Nenhum envio bem-sucedido registrado.') +
      '</ul>' +
      '<div class="pi-diag-actions">' +
      '<button type="button" class="pi-btn pi-btn--primary" data-pi-action="focus-credential">Substituir token</button>' +
      '<button type="button" class="pi-btn" data-pi-action="retry-sync">Tentar novamente</button>' +
      '</div></div>' +
      '<div class="pi-grid2"><div>' +
      '<label class="pi-field" for="pi-credential"><span class="pi-field-label">Novo token do GitHub</span>' +
      '<input class="pi-input pi-secret" id="pi-credential" name="credential" type="password" autocomplete="new-password" ' +
      'spellcheck="false" placeholder="cole o token fine-grained corrigido" aria-describedby="pi-credential-help">' +
      '<span class="pi-help" id="pi-credential-help">Depois de salvar, o valor não é exibido novamente. ' +
      'A sincronização de teste é pedida em “Sincronizar agora”.</span></label>' +
      '</div><aside><dl class="pi-meta">' +
      '<div class="pi-meta-row"><dt>Situação</dt><dd>' + pill('bad', 'Erro de sincronização') + '</dd></div>' +
      '<div class="pi-meta-row"><dt>Destino</dt><dd><code>' +
      esc((github.destination.owner || '—') + '/' + (github.destination.repo || '—')) + '</code></dd></div>' +
      '<div class="pi-meta-row"><dt>Intervalo</dt><dd>' + esc(state.form.interval) + ' min</dd></div>' +
      '<div class="pi-meta-row"><dt>Última falha</dt><dd>' + esc(lastSync.at ? fmtDate(lastSync.at) : '—') + '</dd></div>' +
      '</dl></aside></div>' +
      '<div class="pi-actions">' +
      '<button type="button" class="pi-btn pi-btn--primary" id="pi-save" disabled aria-describedby="pi-save-reason">' +
      (state.busy ? esc(state.busyLabel || 'Salvando…') : 'Salvar credencial') + '</button>' +
      '<span class="pi-spacer"></span>' +
      '<button type="button" class="pi-btn pi-btn--danger" data-pi-action="ask-disable">Desabilitar</button>' +
      '</div><p class="pi-help" id="pi-save-reason" role="status"></p>';
  }

  /* --------------------------------------------------------------- webhooks */

  function hooksSection() {
    var hooks = state.hooks || [];
    var failing = hooks.filter(function (hook) {
      var code = Number(hook.lastDelivery && hook.lastDelivery.httpCode);
      return hook.status === 'failing' || (isFinite(code) && code >= 400);
    }).length;
    var badge = hooks.length === 0
      ? pill('muted', 'Nenhum webhook')
      : (failing ? pill('bad', failing + ' de ' + hooks.length + ' com falha') : pill('ok', hooks.length + ' webhook(s)'));
    var external = hooks.filter(function (hook) { return !hook.managed; });
    var banner = '';
    if (external.length) {
      banner += '<div class="pi-notice pi-notice--warn"><strong>Hooks gerenciados por outro sistema.</strong> ' +
        external.length + ' webhook(s) deste repositório não foram criados pelo Portal (ex.: Forja Agent) e ' +
        'aparecem como somente leitura. Não crie um segundo hook para o mesmo destino.</div>';
    }
    if (state.hooksWarning) {
      banner += '<div class="pi-notice pi-notice--warn"><strong>Atenção.</strong> ' + esc(state.hooksWarning) + '</div>';
    }
    return stepHTML('hooks', 4, 'Webhooks Forgejo',
      'Notificações de eventos do repositório e do pipeline no Forgejo para um endpoint seu. Funcionam com ou sem o espelho para o GitHub; o secret de assinatura é write-only.',
      badge,
      tabShell('hooks', ['Configurar', 'Webhooks', 'Testar'], [hookConfigPanel(), hookListPanel(banner), hookTestPanel()], state.uiTabs.hooks),
      'pi-sec-hooks');
  }

  function hooksEmpty() {
    return '<div class="pi-diag pi-diag--ok"><p class="pi-diag-title">' +
      '<span class="pi-diag-mark" aria-hidden="true">✓</span>Nenhum webhook configurado</p>' +
      '<p class="pi-diag-cause">O projeto vive só no Forgejo. Configure o primeiro endpoint para receber ' +
      'eventos de repositório e de pipeline. O Preview continua sendo atualizado pelo verificador periódico.</p></div>';
  }

  function hookConfigPanel() {
    return '<p class="pi-help">O Forgejo entrega com timeout curto e registra a falha. Crie o endpoint no receptor antes de salvar; o secret é write-only.</p>' +
      '<div class="pi-actions"><button type="button" class="pi-btn pi-btn--primary" data-pi-action="open-hook"' + (state.canManage && !state.busy ? '' : ' disabled') + '>Adicionar webhook</button></div>' +
      (state.hookForm.open ? hookForm() : '');
  }

  function hookListPanel(banner) {
    var hooks = state.hooks || [];
    return banner + (hooks.length ? hooksTable(hooks) : hooksEmpty());
  }

  function hookTestPanel() {
    var hooks = state.hooks || [];
    if (!hooks.length) {
      return hooksEmpty() + '<div class="pi-actions"><button type="button" class="pi-btn pi-btn--quiet" data-pi-action="retry">Atualizar entregas</button></div>';
    }
    var items = hooks.map(function (hook) {
      var last = hook.lastDelivery || {};
      var delivery = (last.at || last.httpCode)
        ? (fmtCode(last.httpCode) ? 'HTTP ' + fmtCode(last.httpCode) : 'sem código') + (last.at ? ' em ' + fmtDate(last.at) : '')
        : 'sem entrega registrada';
      return '<li class="pi-slot"><span class="pi-hook-url">' + esc(hook.url || '—') + '</span>' +
        hookStatusPill(hook) + '<span class="pi-help">' + esc(delivery) + '</span>' +
        (hook.managed ? '<button type="button" class="pi-btn pi-btn--sm" data-pi-action="test-hook" data-pi-hook="' + esc(hook.key) + '"' + (state.canManage && !state.busy ? '' : ' disabled') + '>Testar</button>' : '<span class="pi-tag pi-tag--out">fora do Portal</span>') +
        '</li>';
    }).join('');
    return '<p class="pi-help">O teste entrega um evento real ao endpoint e mostra o código HTTP devolvido.</p>' +
      '<ul class="pi-slots">' + items + '</ul>' +
      '<div class="pi-actions"><button type="button" class="pi-btn pi-btn--quiet" data-pi-action="retry">Atualizar entregas</button></div>';
  }

  function hookStatusPill(hook) {
    var code = Number(hook.lastDelivery && hook.lastDelivery.httpCode);
    if (hook.status === 'active' && isFinite(code) && code >= 200 && code < 300) {
      return pill('ok', 'Recebendo eventos');
    }
    if (hook.status === 'failing' || (isFinite(code) && code >= 400)) {
      return pill('bad', 'Entregas falhando' + (isFinite(code) ? ' (' + code + ')' : ''));
    }
    if (hook.status === 'disabled') return pill('muted', 'Desativado');
    return pill('warn', 'Sem entrega confirmada');
  }

  function hooksTable(hooks) {
    var rows = hooks.map(function (hook) {
      var events = hook.events.map(function (name) {
        return tag(name, /^action_run_/.test(name) ? 'pipe' : 'repo');
      }).join('');
      var delivery = hook.lastDelivery && (hook.lastDelivery.at || hook.lastDelivery.httpCode)
        ? '<span class="pi-hook-delivery"><code>' +
          (fmtCode(hook.lastDelivery.httpCode) ? 'HTTP ' + fmtCode(hook.lastDelivery.httpCode) : 'sem código') +
          '</code><span>' + esc(hook.lastDelivery.at ? fmtDate(hook.lastDelivery.at) : '') + '</span></span>'
        : '<span class="pi-help">—</span>';
      var actions = hook.managed
        ? '<span class="pi-hook-actions">' +
          '<button type="button" class="pi-btn pi-btn--sm" data-pi-action="test-hook" data-pi-hook="' + esc(hook.key) + '"' +
          (state.canManage && !state.busy ? '' : ' disabled') + '>Testar</button>' +
          '<button type="button" class="pi-btn pi-btn--sm pi-btn--quiet" data-pi-action="rotate-hook" data-pi-hook="' + esc(hook.key) + '"' +
          (state.canManage && !state.busy ? '' : ' disabled') + '>Rotacionar secret</button>' +
          '<button type="button" class="pi-btn pi-btn--sm pi-btn--danger" data-pi-action="remove-hook" data-pi-hook="' + esc(hook.key) + '"' +
          (state.canManage && !state.busy ? '' : ' disabled') + '>Remover</button></span>'
        : '<span class="pi-tag pi-tag--out">fora do Portal</span> <span class="pi-help">somente leitura</span>';
      return '<tr>' +
        '<td data-th="Endpoint"><span class="pi-hook-url">' + esc(hook.url || '—') + '</span>' +
        (hook.managed ? ' <span class="pi-tag pi-tag--repo">gerido pelo Portal</span>' : '') +
        (hook.system ? ' <span class="pi-tag">sistema</span>' : '') + '</td>' +
        '<td data-th="Eventos"><span class="pi-hook-events">' + (events || '<span class="pi-help">—</span>') + '</span></td>' +
        '<td data-th="Secret">' + (hook.secretPresent
          ? '<span class="pi-secret-tag">definido' + (hook.secretUpdatedAt ? ' em ' + esc(fmtDate(hook.secretUpdatedAt)) : '') + '</span>'
          : '<span class="pi-help">—</span>') + '</td>' +
        '<td data-th="Situação">' + hookStatusPill(hook) + '</td>' +
        '<td data-th="Última entrega">' + delivery + '</td>' +
        '<td data-th="Ações">' + actions + '</td></tr>';
    }).join('');
    return '<div class="pi-table-wrap"><table class="pi-table">' +
      '<caption>Webhooks do repositório no Forgejo, inclusive os criados fora do Portal. O Forgejo não expõe ' +
      'histórico de entregas por API: o resultado vem do teste confirmado no receptor. O corpo da entrega não é ' +
      'guardado no Portal.</caption>' +
      '<thead><tr><th scope="col">Endpoint</th><th scope="col">Eventos</th><th scope="col">Secret</th>' +
      '<th scope="col">Situação</th><th scope="col">Última entrega</th><th scope="col">Ações</th></tr></thead>' +
      '<tbody>' + rows + '</tbody></table></div>';
  }

  function hookForm() {
    var form = state.hookForm;
    var events = EVENT_CATALOG.map(function (event) {
      var checked = !!form.events[event.id];
      return '<li><label for="pi-ev-' + esc(event.id) + '">' +
        '<input type="checkbox" id="pi-ev-' + esc(event.id) + '" data-pi-event="' + esc(event.id) + '"' +
        (checked ? ' checked' : '') + '>' +
        '<span>' + esc(event.label) + '<small>' + esc(event.hint) + '</small></span>' +
        tag(event.cat === 'pipe' ? 'pipeline' : 'repositório', event.cat) + '</label></li>';
    }).join('');
    return '<div class="pi-grid2" style="margin-top:var(--s4,16px)"><div>' +
      '<label class="pi-field" for="pi-hook-url"><span class="pi-field-label">URL de destino ' + requireMark() + '</span>' +
      '<input class="pi-input pi-mono" id="pi-hook-url" type="url" inputmode="url" spellcheck="false" autocomplete="off" ' +
      'placeholder="https://servico.exemplo.br/hooks/forgejo" value="' + esc(form.url) + '" aria-describedby="pi-hook-url-help" required>' +
      '<span class="pi-help" id="pi-hook-url-help">Somente https e host público. O Forgejo entrega com timeout curto ' +
      'e registra a falha; não use para trabalho longo.</span></label>' +
      '<label class="pi-field" for="pi-hook-secret"><span class="pi-field-label">Secret de assinatura ' + requireMark() + '</span>' +
      '<input class="pi-input pi-secret" id="pi-hook-secret" type="password" autocomplete="new-password" spellcheck="false" ' +
      'placeholder="cole o secret combinado com o receptor" aria-describedby="pi-hook-secret-help" required>' +
      '<span class="pi-help" id="pi-hook-secret-help">Write-only: depois de salvo não é exibido nem copiado pelo Portal. ' +
      'Guarde no cofre do receptor antes de salvar. O Forgejo envia <code>X-Forgejo-Signature</code> (HMAC-SHA256 hex ' +
      'do corpo bruto); <code>X-Hub-Signature-256</code> existe como alias com prefixo <code>sha256=</code>.</span></label>' +
      '<div class="pi-actions" style="margin-top:var(--s2,8px)">' +
      '<button type="button" class="pi-btn pi-btn--primary" id="pi-hook-save" disabled aria-describedby="pi-hook-reason">Salvar webhook</button>' +
      '<button type="button" class="pi-btn pi-btn--quiet" data-pi-action="cancel-hook">Cancelar</button></div>' +
      '<p class="pi-help" id="pi-hook-reason" role="status"></p></div>' +
      '<aside><fieldset class="pi-events"><legend>Eventos ' + requireMark() + '</legend><ul>' + events + '</ul></fieldset></aside></div>';
  }

  /* ---------------------------------------------------------------- dialogs */

  function dialogHTML() {
    var dialog = state.dialog;
    if (!dialog) return '';
    if (dialog.type === 'disable') {
      return '<div class="pi-dialog-overlay" data-pi-overlay>' +
        '<div class="pi-dialog" role="alertdialog" aria-modal="true" aria-labelledby="pi-dialog-title" aria-describedby="pi-dialog-body">' +
        '<p class="pi-dialog-eyebrow">Ação irreversível para o espelho</p>' +
        '<h2 class="pi-dialog-title" id="pi-dialog-title">Desabilitar a integração GitHub?</h2>' +
        '<p class="pi-dialog-body" id="pi-dialog-body">O Forgejo deixa de enviar commits para ' +
        '<code>' + esc(dialog.expected) + '</code>. O repositório no GitHub <strong>não</strong> é apagado e a ' +
        'credencial é descartada imediatamente. Para confirmar, digite o nome do repositório de destino.</p>' +
        '<label class="pi-field" for="pi-confirm-input"><span class="pi-field-label">Repositório de destino</span>' +
        '<input class="pi-input pi-mono" id="pi-confirm-input" type="text" autocomplete="off" spellcheck="false" ' +
        'placeholder="' + esc(dialog.expected) + '"></label>' +
        '<label class="pi-field" for="pi-confirm-reason"><span class="pi-field-label">Motivo (opcional)</span>' +
        '<input class="pi-input" id="pi-confirm-reason" type="text" maxlength="200" autocomplete="off" ' +
        'placeholder="migração para outro destino"></label>' +
        '<div class="pi-dialog-actions">' +
        '<button type="button" class="pi-btn" id="pi-dialog-cancel" data-pi-action="cancel-dialog">Cancelar</button>' +
        '<button type="button" class="pi-btn pi-btn--danger" id="pi-dialog-confirm" data-pi-action="confirm-dialog" disabled>Desabilitar integração</button>' +
        '</div><p class="pi-help" id="pi-dialog-reason" role="status">Digite o nome do repositório para liberar.</p></div></div>';
    }
    if (dialog.type === 'rotate') {
      return '<div class="pi-dialog-overlay" data-pi-overlay>' +
        '<div class="pi-dialog" role="alertdialog" aria-modal="true" aria-labelledby="pi-dialog-title">' +
        '<p class="pi-dialog-eyebrow">Webhook</p>' +
        '<h2 class="pi-dialog-title" id="pi-dialog-title">Rotacionar o secret do webhook?</h2>' +
        '<p class="pi-dialog-body">O secret anterior deixa de valer imediatamente. Informe o novo secret combinado ' +
        'com o receptor. Ele é write-only e não será exibido de novo.</p>' +
        '<label class="pi-field" for="pi-rotate-secret"><span class="pi-field-label">Novo secret</span>' +
        '<input class="pi-input pi-secret" id="pi-rotate-secret" type="password" autocomplete="new-password" spellcheck="false" ' +
        'placeholder="novo secret combinado com o receptor"></label>' +
        '<div class="pi-dialog-actions">' +
        '<button type="button" class="pi-btn" data-pi-action="cancel-dialog">Cancelar</button>' +
        '<button type="button" class="pi-btn pi-btn--danger" id="pi-dialog-confirm" data-pi-action="confirm-dialog" disabled>Rotacionar secret</button>' +
        '</div><p class="pi-help" id="pi-dialog-reason" role="status">Informe ao menos 8 caracteres.</p></div></div>';
    }
    return '<div class="pi-dialog-overlay" data-pi-overlay>' +
      '<div class="pi-dialog" role="alertdialog" aria-modal="true" aria-labelledby="pi-dialog-title">' +
      '<p class="pi-dialog-eyebrow">Webhook</p>' +
      '<h2 class="pi-dialog-title" id="pi-dialog-title">Remover este webhook?</h2>' +
      '<p class="pi-dialog-body">O endpoint deixa de receber eventos deste repositório. O secret é descartado e ' +
      'o receptor não é avisado.</p>' +
      '<p class="pi-help"><code>' + esc(dialog.url || '') + '</code></p>' +
      '<div class="pi-dialog-actions">' +
      '<button type="button" class="pi-btn" data-pi-action="cancel-dialog">Cancelar</button>' +
      '<button type="button" class="pi-btn pi-btn--danger" id="pi-dialog-confirm" data-pi-action="confirm-dialog">Remover webhook</button>' +
      '</div><p class="pi-help" id="pi-dialog-reason" role="status"></p></div></div>';
  }

  /* ----------------------------------------------------------------- render */

  function preserveExtensions() {
    var kept = {};
    if (!state.host) return kept;
    try {
      var gh = state.host.querySelector('#cloudiff-github-integration-host');
      var google = state.host.querySelector('#cloudiff-google-oauth-host');
      if (gh) kept.github = gh;
      if (google) kept.google = google;
    } catch (_) { /* ignora */ }
    return kept;
  }

  function commitRoot(html, kept) {
    state.host.innerHTML = html;
    if (kept && kept.github) {
      var ghSlot = state.host.querySelector('#cloudiff-github-integration-host');
      if (ghSlot && ghSlot.parentNode) ghSlot.parentNode.replaceChild(kept.github, ghSlot);
    }
    if (kept && kept.google) {
      var googleSlot = state.host.querySelector('#cloudiff-google-oauth-host');
      if (googleSlot && googleSlot.parentNode) googleSlot.parentNode.replaceChild(kept.google, googleSlot);
    }
    invokeAfterRender();
  }

  function render() {
    if (!state.mounted || !state.host) return;
    ensureStyle();
    if (state.status === 'loading') {
      state.host.innerHTML = loadingHTML();
      return;
    }
    if (!state.featureEnabled) {
      state.host.innerHTML = '<div class="pi-root" data-state="error">' + piHeadHTML() + scopeHTML() +
        featureDisabledHTML() + noticeHTML() + '</div>';
      return;
    }
    if (state.status === 'forbidden') {
      state.host.innerHTML = '<div class="pi-root" data-state="forbidden">' + piHeadHTML() + scopeHTML() +
        forbiddenHTML() + dialogHTML() + noticeHTML() + '</div>';
      return;
    }
    var kept = preserveExtensions();
    var steps;
    if (state.errorMessage && !state.github) {
      steps = gitKomodoStep() + githubOriginStep() +
        stepHTML('github-mirror', 3, 'Espelho Forgejo → GitHub', '', '',
          '<section class="pi-sec">' + errorLoadBody() + '</section>', 'pi-sec-github') +
        hooksSection() + googleStep();
    } else {
      steps = gitKomodoStep() + githubOriginStep() + githubSection() + hooksSection() + googleStep();
    }
    commitRoot('<div class="pi-root" data-state="' + esc(state.status) + '">' +
      piHeadHTML() + scopeHTML() + stepperHTML() + '<div class="pi-steps">' + steps + '</div>' +
      dialogHTML() + noticeHTML() + '</div>', kept);
    markCurrentStep(state.currentStep);
    syncValidity();
    if (state.dialog) focusFirst('#pi-dialog-cancel');
  }

  function focusFirst(selector) {
    if (!state.host) return;
    var element = null;
    try { element = state.host.querySelector(selector); } catch (_) { element = null; }
    if (element && typeof element.focus === 'function') {
      try { element.focus(); } catch (_) { /* ignora */ }
    }
  }

  /* --------------------------------------------------------------- validity */

  function branchList() {
    return text(state.form && state.form.branches)
      .split(',')
      .map(function (item) { return item.trim(); })
      .filter(Boolean);
  }

  function branchesValid() {
    var list = branchList();
    return list.length > 0 && list.length <= 8 && list.every(function (item) { return RE_REF.test(item); });
  }

  function intervalValue() {
    return Number(state.form && state.form.interval);
  }

  function intervalValid() {
    var value = intervalValue();
    return Number.isInteger(value) && value >= 10 && value <= 1440;
  }

  function identityValid() {
    return RE_OWNER.test(text(state.form && state.form.owner)) && RE_REPO.test(text(state.form && state.form.repo));
  }

  function enableProblem() {
    if (!state.canManage) return 'Somente leitura: peça a um responsável do projeto.';
    if (state.github && state.github.blocked) return 'Bloqueado: o repositório de origem é um pull mirror.';
    if (state.github && state.github.unavailable) return 'Vincule um repositório Forgejo ao projeto.';
    if (!identityValid()) return 'Informe owner e repositório de destino válidos do GitHub.';
    if (!branchesValid()) return 'Informe ao menos uma branch (até 8, sem espaços nas pontas).';
    if (!intervalValid()) return 'O intervalo precisa ser um inteiro entre 10 e 1440 minutos.';
    if (!text(state.form.credential)) return 'Informe o token do GitHub para habilitar o espelho.';
    if (!state.form.ack) return 'Confirme o aviso de sobrescrita do destino.';
    return '';
  }

  function saveProblem() {
    if (!state.canManage) return 'Somente leitura: peça a um responsável do projeto.';
    if (!branchesValid()) return 'Informe ao menos uma branch válida.';
    if (!intervalValid()) return 'Intervalo entre 10 e 1440 minutos (mínimo do Forgejo).';
    return '';
  }

  function isDirty() {
    var saved = state.saved || {};
    var form = state.form || {};
    return !!text(form.credential) ||
      text(form.branches) !== text(saved.branches) ||
      String(form.interval) !== String(saved.interval) ||
      !!form.syncOnCommit !== !!saved.syncOnCommit;
  }

  function hookProblem() {
    if (!state.canManage) return 'Somente leitura: peça a um responsável do projeto.';
    var url = text(state.hookForm.url);
    if (!/^https:\/\/[^\s]+$/i.test(url)) return 'A URL do webhook precisa ser https.';
    if (url.length > 300) return 'A URL do webhook é longa demais.';
    var picked = Object.keys(state.hookForm.events).filter(function (key) { return state.hookForm.events[key]; });
    if (!picked.length) return 'Escolha ao menos um evento.';
    if (!text(state.hookForm.secret) || text(state.hookForm.secret).length < 8) return 'Informe o secret do webhook (mínimo 8 caracteres).';
    return '';
  }

  function syncValidity() {
    if (!state.host) return;
    var enable = state.host.querySelector('#pi-enable');
    if (enable) {
      var problem = enableProblem();
      enable.disabled = !!problem || state.busy || !state.canManage;
      var enableReason = state.host.querySelector('#pi-enable-reason');
      if (enableReason) enableReason.textContent = problem;
    }
    var save = state.host.querySelector('#pi-save');
    if (save) {
      var saveIssue = saveProblem();
      save.disabled = !!saveIssue || state.busy || !state.canManage || !isDirty();
      var saveReason = state.host.querySelector('#pi-save-reason');
      if (saveReason) {
        if (saveIssue) saveReason.textContent = saveIssue;
        else if (!isDirty()) saveReason.textContent = 'Sem alterações pendentes.';
        else saveReason.textContent = 'Alterações não salvas.';
      }
    }
    var sync = state.host.querySelector('#pi-sync');
    if (sync) {
      var syncing = !!(state.github && state.github.state === 'pending');
      sync.disabled = state.busy || !state.canManage || syncing;
      sync.textContent = syncing ? 'Sincronizando…' : 'Sincronizar agora';
    }
    var disable = state.host.querySelector('#pi-disable');
    if (disable) disable.disabled = state.busy || !state.canManage;
    var hookSave = state.host.querySelector('#pi-hook-save');
    if (hookSave) {
      var hookIssue = hookProblem();
      hookSave.disabled = !!hookIssue || state.busy || !state.canManage;
      var hookReason = state.host.querySelector('#pi-hook-reason');
      if (hookReason) hookReason.textContent = hookIssue;
    }
    syncDialog();
  }

  function syncDialog() {
    if (!state.host || !state.dialog) return;
    var confirm = state.host.querySelector('#pi-dialog-confirm');
    var reason = state.host.querySelector('#pi-dialog-reason');
    if (!confirm) return;
    if (state.dialog.type === 'disable') {
      confirm.disabled = text(state.dialog.value) !== state.dialog.expected;
      if (reason) reason.textContent = confirm.disabled
        ? 'Digite o nome do repositório para liberar.'
        : 'Nome confere. A credencial será descartada.';
    } else if (state.dialog.type === 'rotate') {
      confirm.disabled = text(state.dialog.secret).length < 8;
      if (reason) reason.textContent = confirm.disabled ? 'Informe ao menos 8 caracteres.' : 'Secret pronto para ser gravado.';
    } else {
      confirm.disabled = false;
    }
  }

  /* ---------------------------------------------------------------- actions */

  function onClick(event) {
    var target = event.target;
    if (!target) return;
    var tabButton = null;
    try { tabButton = target.closest ? target.closest('[data-pi-tab-index]') : null; } catch (_) { tabButton = null; }
    if (tabButton) { activateTab(tabButton); return; }
    var action = null;
    try { action = target.closest ? target.closest('[data-pi-action]') : null; } catch (_) { action = null; }
    if (action) {
      handleAction(action.getAttribute('data-pi-action') || (action.dataset && action.dataset.piAction), action);
      return;
    }
    var id = target.id || '';
    if (id === 'pi-enable') submitGithub('create');
    else if (id === 'pi-save') submitGithub('update');
    else if (id === 'pi-sync') requestSync();
    else if (id === 'pi-hook-save') submitHook();
  }

  function onInput(event) {
    var target = event.target;
    if (!target) return;
    var id = target.id || '';
    var form = state.form;
    if (!form) return;
    if (id === 'pi-owner') { form.owner = target.value; state.dirty = true; }
    else if (id === 'pi-repo') { form.repo = target.value; state.dirty = true; }
    else if (id === 'pi-branches') { form.branches = target.value; state.dirty = true; }
    else if (id === 'pi-interval') { form.interval = target.value; state.dirty = true; }
    else if (id === 'pi-sync-commit') { form.syncOnCommit = !!target.checked; state.dirty = true; }
    else if (id === 'pi-credential') { form.credential = target.value; state.dirty = true; }
    else if (id === 'pi-ack') { form.ack = !!target.checked; state.dirty = true; }
    else if (id === 'pi-hook-url') state.hookForm.url = target.value;
    else if (id === 'pi-hook-secret') state.hookForm.secret = target.value;
    else if (target.dataset && target.dataset.piEvent) state.hookForm.events[target.dataset.piEvent] = !!target.checked;
    else if (id === 'pi-confirm-input' && state.dialog) state.dialog.value = target.value;
    else if (id === 'pi-confirm-reason' && state.dialog) state.dialog.reason = target.value;
    else if (id === 'pi-rotate-secret' && state.dialog) state.dialog.secret = target.value;
    syncValidity();
  }

  function onKeydown(event) {
    if (!event || event.key !== 'Escape' || !state.dialog) return;
    try { event.preventDefault(); } catch (_) { /* ignora */ }
    try { event.stopPropagation(); } catch (_) { /* ignora */ }
    closeDialog();
  }

  function jumpToStep(key) {
    if (!state.host || !key) return;
    var safe = String(key).replace(/[^a-z0-9-]/gi, '');
    var section = null;
    try { section = state.host.querySelector('[data-pi-step="' + safe + '"]'); } catch (_) { section = null; }
    if (!section) return;
    state.currentStep = safe;
    markCurrentStep(safe);
    try { section.scrollIntoView({ behavior: 'smooth', block: 'start' }); } catch (_) { /* ignora */ }
    section.classList.add('pi-step--target');
    setTimeout(function () {
      try { section.classList.remove('pi-step--target'); } catch (_) { /* ignora */ }
    }, 1800);
  }

  function handleAction(action, button) {
    switch (action) {
      case 'jump-step':
        jumpToStep(button && (button.getAttribute('data-pi-jump') || (button.dataset && button.dataset.piJump)));
        break;
      case 'retry':
        stopPolling();
        load();
        break;
      case 'request-access':
        setNotice('warn', 'Pedido de acesso registrado para o dono do projeto.');
        break;
      case 'open-forgejo':
        openForgejo();
        break;
      case 'focus-credential':
        focusFirst('#pi-credential');
        break;
      case 'retry-sync':
        requestSync();
        break;
      case 'ask-disable':
        openDialog({ type: 'disable', expected: (state.github && state.github.destination.repo) || '', value: '', reason: '' }, 'ask-disable');
        break;
      case 'open-hook':
        if (!state.canManage) return;
        state.hookForm.open = true;
        render();
        focusFirst('#pi-hook-url');
        break;
      case 'cancel-hook':
        state.hookForm = { open: false, url: '', secret: '', events: defaultEvents() };
        render();
        break;
      case 'test-hook':
        if (button) testHook(button.getAttribute('data-pi-hook') || (button.dataset && button.dataset.piHook));
        break;
      case 'rotate-hook':
        openDialog({ type: 'rotate', hookId: button.getAttribute('data-pi-hook') || (button.dataset && button.dataset.piHook), secret: '' }, 'rotate-hook');
        break;
      case 'remove-hook':
        openDialog({
          type: 'remove',
          hookId: button.getAttribute('data-pi-hook') || (button.dataset && button.dataset.piHook),
          url: hookById(button.getAttribute('data-pi-hook') || (button.dataset && button.dataset.piHook)).url
        }, 'remove-hook');
        break;
      case 'cancel-dialog':
        closeDialog();
        break;
      case 'confirm-dialog':
        confirmDialog();
        break;
      default:
        break;
    }
  }

  function hookById(key) {
    var list = state.hooks || [];
    for (var index = 0; index < list.length; index += 1) {
      if (String(list[index].key) === String(key)) return list[index];
    }
    return {};
  }

  function openForgejo() {
    var source = state.github && state.github.source ? state.github.source : {};
    var url = text(source.webUrl || source.htmlUrl || source.url || '');
    if (!/^https:\/\//i.test(url)) {
      setNotice('warn', 'URL do repositório não informada pelo servidor.');
      return;
    }
    try { global.open(url, '_blank', 'noopener'); } catch (_) { /* ignora */ }
  }

  function setBusy(flag, label) {
    state.busy = !!flag;
    state.busyLabel = label || '';
    render();
  }

  /* --------------------------------------------------------------- submits */

  function submitGithub(mode) {
    if (state.busy) return;
    var problem = mode === 'create' ? enableProblem() : saveProblem();
    if (problem) {
      setNotice('bad', problem);
      syncValidity();
      return;
    }
    if (mode === 'update' && !isDirty()) return;
    var credential = text(state.form.credential);
    var body = {
      destination: { owner: text(state.form.owner), repo: text(state.form.repo) },
      branches: branchList().join(','),
      interval: durationFromMinutes(intervalValue()),
      sync_on_commit: !!state.form.syncOnCommit
    };
    if (credential) body.credential = credential;
    if (mode === 'create') body.acknowledge_overwrite = true;
    state.form.credential = '';
    var path = '/github';
    setBusy(true, mode === 'create' ? 'Habilitando…' : 'Salvando…');
    postJSON(path, body).then(function () {
      setBusy(false);
      setNotice('ok', mode === 'create'
        ? 'Espelho habilitado. A credencial foi gravada e não será exibida novamente.'
        : 'Integração salva. A próxima sincronização usa estes valores. A credencial não é exibida novamente.');
      state.dirty = false;
      return load();
    }).catch(function (error) {
      setBusy(false);
      setNotice('bad', (error && error.message) || 'Não foi possível salvar a integração.');
      render();
    });
  }

  function requestSync() {
    if (state.busy || !state.canManage) return;
    if (state.github && state.github.state === 'pending') {
      setNotice('warn', 'Já existe uma sincronização em andamento.');
      return;
    }
    setBusy(true, 'Enviando…');
    postJSON('/github/sync', {}).then(function () {
      setBusy(false);
      setNotice('warn', 'Pedido de sincronização aceito. O resultado é lido do Forgejo em alguns segundos.');
      startPolling();
      render();
    }).catch(function (error) {
      setBusy(false);
      setNotice('bad', (error && error.message) || 'Não foi possível enfileirar a sincronização.');
      render();
    });
  }

  function startPolling() {
    stopPolling();
    state.poll.active = true;
    state.poll.until = Date.now() + 90000;
    state.poll.attempts = 0;
    state.poll.timer = setTimeout(pollOnce, 2500);
  }

  function pollOnce() {
    state.poll.timer = null;
    if (!state.poll.active || !state.mounted) return;
    if (document.visibilityState === 'hidden') return; // retoma no visibilitychange
    state.poll.attempts += 1;
    fetchJSON(apiBase()).then(function (payload) {
      if (!state.mounted || !state.poll.active) return;
      applyData(payload, { hooks: state.hooks }, true);
      state.status = deriveStatus();
      render();
      var pending = state.github && (state.github.state === 'pending');
      if (pending && Date.now() < state.poll.until) {
        state.poll.timer = setTimeout(pollOnce, 3000);
        return;
      }
      stopPolling();
      var last = state.github && state.github.lastSync ? state.github.lastSync : null;
      if (last && last.result === 'error') setNotice('bad', 'A sincronização falhou: ' + text(last.message || 'erro no Forgejo') + '.');
      else if (last && last.result === 'ok') setNotice('ok', 'Sincronizado com o repositório.');
    }).catch(function (error) {
      if (!state.mounted || !state.poll.active) return;
      stopPolling();
      setNotice('bad', (error && error.message) || 'Não foi possível consultar o resultado da sincronização.');
      render();
    });
  }

  function submitHook() {
    if (state.busy) return;
    var problem = hookProblem();
    if (problem) {
      setNotice('bad', problem);
      syncValidity();
      return;
    }
    var picked = Object.keys(state.hookForm.events).filter(function (key) { return state.hookForm.events[key]; });
    var body = { url: text(state.hookForm.url), events: picked, secret: state.hookForm.secret, active: true };
    state.hookForm.secret = '';
    setBusy(true, 'Salvando webhook…');
    postJSON('/hooks', body).then(function () {
      setBusy(false);
      state.hookForm = { open: false, url: '', secret: '', events: defaultEvents() };
      setNotice('ok', 'Webhook criado. O secret não será exibido novamente.');
      return load();
    }).catch(function (error) {
      setBusy(false);
      setNotice('bad', (error && error.message) || 'Não foi possível criar o webhook.');
      render();
    });
  }

  function testHook(key) {
    if (!key || state.busy) return;
    setBusy(true, 'Testando…');
    postJSON('/hooks/' + encodeURIComponent(key) + '/test', {}).then(function () {
      setBusy(false);
      setNotice('warn', 'Entrega de teste enfileirada. O Forgejo não prova o aceite do receptor.');
      return load();
    }).catch(function (error) {
      setBusy(false);
      setNotice('bad', (error && error.message) || 'Não foi possível testar o webhook.');
      render();
    });
  }

  function openDialog(dialog, focusAction) {
    state.dialog = dialog;
    state.focusAction = focusAction || '';
    render();
    if (dialog.type === 'disable') focusFirst('#pi-confirm-input');
    else if (dialog.type === 'rotate') focusFirst('#pi-rotate-secret');
    else focusFirst('#pi-dialog-cancel');
  }

  function closeDialog() {
    var focusAction = state.focusAction;
    state.dialog = null;
    state.focusAction = '';
    render();
    if (focusAction) focusFirst('[data-pi-action="' + focusAction + '"]');
  }

  function confirmDialog() {
    var dialog = state.dialog;
    if (!dialog || state.busy) return;
    if (dialog.type === 'disable') {
      if (text(dialog.value) !== dialog.expected) return;
      setBusy(true, 'Desabilitando…');
      postJSON('/github/disable', { confirm: text(dialog.value), reason: text(dialog.reason).slice(0, 200) }).then(function () {
        setBusy(false);
        closeDialog();
        setNotice('ok', 'Integração desabilitada. A credencial do GitHub foi descartada.');
        return load();
      }).catch(function (error) {
        setBusy(false);
        setNotice('bad', (error && error.message) || 'Não foi possível desabilitar a integração.');
        render();
      });
      return;
    }
    if (dialog.type === 'rotate') {
      var secret = text(dialog.secret);
      if (secret.length < 8) return;
      setBusy(true, 'Rotacionando…');
      state.dialog = null;
      state.dialog = { type: 'rotate', hookId: dialog.hookId, secret: '' };
      postJSON('/hooks/' + encodeURIComponent(dialog.hookId) + '/rotate', { secret: secret }).then(function () {
        setBusy(false);
        closeDialog();
        setNotice('ok', 'Secret do webhook rotacionado. O valor não é exibido.');
        return load();
      }).catch(function (error) {
        setBusy(false);
        setNotice('bad', (error && error.message) || 'Não foi possível rotacionar o secret.');
        render();
      });
      return;
    }
    if (dialog.type === 'remove') {
      setBusy(true, 'Removendo…');
      postJSON('/hooks/' + encodeURIComponent(dialog.hookId) + '/delete', {}).then(function () {
        setBusy(false);
        closeDialog();
        setNotice('ok', 'Webhook removido.');
        return load();
      }).catch(function (error) {
        setBusy(false);
        setNotice('bad', (error && error.message) || 'Não foi possível remover o webhook.');
        render();
      });
    }
  }

  function defaultEvents() {
    return { push: true, action_run_success: true };
  }

  /* ---------------------------------------------------------------- lifecycle */

  function bind(host) {
    unbind();
    var listeners = {
      click: function (event) { onClick(event); },
      input: function (event) { onInput(event); },
      change: function (event) { onInput(event); },
      keydown: function (event) { onKeydown(event); },
      visibility: function () {
        if (document.visibilityState === 'visible' && state.poll.active && !state.poll.timer) {
          state.poll.timer = setTimeout(pollOnce, 1500);
        }
      }
    };
    host.addEventListener('click', listeners.click);
    host.addEventListener('input', listeners.input);
    host.addEventListener('change', listeners.change);
    host.addEventListener('keydown', listeners.keydown, true);
    document.addEventListener('visibilitychange', listeners.visibility);
    state.listeners = { host: host, entries: listeners };
  }

  function unbind() {
    var listeners = state.listeners;
    if (!listeners) return;
    var host = listeners.host;
    var entries = listeners.entries || {};
    try {
      if (host) {
        if (entries.click) host.removeEventListener('click', entries.click);
        if (entries.input) host.removeEventListener('input', entries.input);
        if (entries.change) host.removeEventListener('change', entries.change);
        if (entries.keydown) host.removeEventListener('keydown', entries.keydown, true);
      }
      if (entries.visibility) document.removeEventListener('visibilitychange', entries.visibility);
    } catch (_) { /* ignora */ }
    state.listeners = null;
  }

  function mount(host, options) {
    var opts = options || {};
    var slug = text(opts.slug);
    if (!host || host.nodeType !== 1 || !slug) return false;
    if (state.mounted && state.host === host && state.slug === slug) {
      if (typeof opts.afterRender === 'function') state.afterRender = opts.afterRender;
      refresh();
      return true;
    }
    if (state.mounted) unmount();
    state.host = host;
    state.slug = slug;
    state.csrf = text(opts.csrf || '') || readCsrf();
    state.afterRender = typeof opts.afterRender === 'function' ? opts.afterRender : null;
    state.currentStep = 'gitkomodo';
    state.mounted = true;
    state.data = null;
    state.github = null;
    state.hooks = [];
    state.notice = null;
    state.hookForm = { open: false, url: '', secret: '', events: defaultEvents() };
    state.dialog = null;
    state.focusAction = '';
    state.errorMessage = '';
    state.status = 'loading';
    state.form = { owner: '', repo: '', branches: 'main', interval: '10', syncOnCommit: true, credential: '', ack: false };
    ensureStyle();
    bind(host);
    if (!state.tabKeysBound) { state.tabKeysBound = true; document.addEventListener('keydown', onTabKey); }
    render();
    load();
    return true;
  }

  function unmount() {
    state.loadToken += 1;
    stopPolling();
    abortInflight();
    unbind();
    if (state.host) {
      try { state.host.innerHTML = ''; } catch (_) { /* ignora */ }
    }
    state.host = null;
    state.slug = '';
    state.csrf = '';
    state.afterRender = null;
    state.mounted = false;
    state.data = null;
    state.github = null;
    state.hooks = [];
    state.form = null;
    state.saved = null;
    state.dialog = null;
    state.notice = null;
    state.dirty = false;
    state.busy = false;
    state.status = 'idle';
    return true;
  }

  function refresh() {
    if (!state.mounted) return Promise.resolve(false);
    return load();
  }

  function isMounted() {
    return !!(state.mounted && state.host);
  }

  function onMountEvent(event) {
    var detail = event && event.detail ? event.detail : {};
    mount(detail.host, detail);
  }

  global.CloudIFIntegrations = {
    __module: MODULE_ID,
    version: VERSION,
    mount: mount,
    unmount: unmount,
    refresh: refresh,
    isMounted: isMounted
  };

  document.addEventListener(EVENT_NAME, onMountEvent);
})(typeof window !== 'undefined' ? window : this);
