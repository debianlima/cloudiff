/* publication-preview-access.js — UI da allowlist P1-E (forward-auth) na aba Integrações.
 *
 * Consome a API autenticada do Portal:
 *   GET  /cloudiff/portal/api/projects/<slug>/preview-access
 *   POST /cloudiff/portal/api/projects/<slug>/preview-access  (CSRF, ação set|delete|global)
 *
 * Não carrega segredos: apenas listas de e-mails/grupos/domínios/usuários e toggles.
 */
(function (global) {
  'use strict';
  var STYLE_ID = 'cloudif-preview-access-style';
  var VERSION = '20261222-p1e-allowlist';
  var state = { box: null, slug: '', csrf: '', data: null, loading: false,
    error: '', notice: '', editing: null, busy: false };

  function esc(value) {
    return String(value == null ? '' : value)
      .replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;')
      .replace(/"/g, '&quot;').replace(/'/g, '&#39;');
  }

  function text(value) { return String(value == null ? '' : value).trim(); }

  function ensureStyle() {
    if (document.getElementById(STYLE_ID)) return;
    var style = document.createElement('style');
    style.id = STYLE_ID;
    style.textContent = [
      '.pa-card{display:grid;gap:18px;margin-top:18px;padding:20px;border:1px solid var(--cif-border,#d7e4da);border-radius:16px;background:var(--cif-surface,#fff);color:var(--cif-text,#17211b)}',
      '.pa-head{display:flex;gap:14px;justify-content:space-between;align-items:flex-start;flex-wrap:wrap}',
      '.pa-kicker{font-size:.7rem;font-weight:800;letter-spacing:.08em;text-transform:uppercase;color:#176b35}',
      '.pa-title{margin:4px 0 6px;font-size:1.08rem}',
      '.pa-sub{margin:0;color:var(--cif-muted,#5e6b63);font-size:.86rem;line-height:1.5;max-width:760px}',
      '.pa-pill{display:inline-flex;align-items:center;gap:6px;padding:5px 10px;border-radius:999px;font-size:.72rem;font-weight:800;border:1px solid #c8d5cc;background:#f2f7f3;color:#176b35;white-space:nowrap}',
      '.pa-pill.off{border-color:#e7c9c9;background:#fdf1f1;color:#991b1b}',
      '.pa-pill.warn{border-color:#e8d9a8;background:#fdf8e8;color:#8a5a00}',
      '.pa-grid{display:grid;gap:12px;grid-template-columns:repeat(auto-fit,minmax(210px,1fr))}',
      '.pa-field{display:grid;gap:4px;font-size:.78rem;font-weight:700;color:#33443a}',
      '.pa-field input,.pa-field select,.pa-field textarea{width:100%;box-sizing:border-box;padding:9px 10px;border:1px solid #c8d5cc;border-radius:9px;background:#fff;color:#17211b;font:inherit;font-size:.84rem;font-weight:500}',
      '.pa-field textarea{min-height:74px;resize:vertical}',
      '.pa-field small{font-weight:500;color:#66746b}',
      '.pa-row{display:flex;gap:8px;flex-wrap:wrap;align-items:center}',
      '.pa-btn{appearance:none;border:1px solid #c8d5cc;background:#fff;color:#17211b;border-radius:9px;padding:8px 12px;font:inherit;font-size:.82rem;font-weight:750;cursor:pointer}',
      '.pa-btn.primary{background:#14733f;border-color:#14733f;color:#fff}',
      '.pa-btn.danger{color:#991b1b;border-color:#e3c4c4}',
      '.pa-btn[disabled]{opacity:.55;cursor:default}',
      '.pa-table-wrap{overflow-x:auto;border:1px solid #e0e9e2;border-radius:12px}',
      'table.pa-table{border-collapse:collapse;width:100%;font-size:.8rem}',
      '.pa-table th,.pa-table td{padding:9px 10px;text-align:left;vertical-align:top;border-bottom:1px solid #edf2ee}',
      '.pa-table th{font-size:.7rem;text-transform:uppercase;letter-spacing:.05em;color:#66746b;background:#f7faf8}',
      '.pa-table tr:last-child td{border-bottom:0}',
      '.pa-tag{display:inline-block;padding:2px 7px;margin:1px 3px 1px 0;border-radius:999px;background:#eef5f0;border:1px solid #d5e4da;font-size:.7rem;font-weight:650;color:#294436}',
      '.pa-tag.warn{background:#fdf8e8;border-color:#e8d9a8;color:#8a5a00}',
      '.pa-tag.off{background:#fdf1f1;border-color:#e7c9c9;color:#991b1b}',
      '.pa-empty{padding:16px;text-align:center;color:#66746b;font-size:.82rem}',
      '.pa-note{padding:10px 12px;border-radius:10px;font-size:.82rem;line-height:1.45;background:#f2f7f3;border:1px solid #d5e4da;color:#294436}',
      '.pa-note.bad{background:#fdf1f1;border-color:#e7c9c9;color:#991b1b}',
      '.pa-note.warn{background:#fdf8e8;border-color:#e8d9a8;color:#8a5a00}',
      '.pa-global{display:flex;gap:16px;flex-wrap:wrap;align-items:center;padding:12px;border:1px dashed #c8d5cc;border-radius:12px;font-size:.82rem}',
      '.pa-global label{display:flex;gap:8px;align-items:center;font-weight:700}',
      '.pa-form{border:1px solid #e0e9e2;border-radius:12px;padding:14px;display:grid;gap:12px;background:#fbfdfb}',
      '.pa-form h4{margin:0;font-size:.9rem}',
      '@media (prefers-color-scheme:dark){.pa-card{background:#0d1b12;color:#e8f1eb;border-color:#274331}.pa-sub,.pa-field small{color:#a9b8ae}.pa-field input,.pa-field select,.pa-field textarea{background:#102016;color:#e8f1eb;border-color:#345545}.pa-btn{background:#102016;color:#e8f1eb;border-color:#345545}.pa-btn.primary{background:#16883f;border-color:#16883f;color:#fff}.pa-table th{background:#102016;color:#a9b8ae}.pa-table th,.pa-table td{border-color:#1e3527}.pa-table-wrap,.pa-form{border-color:#274331}.pa-form{background:#0b1710}.pa-note{background:#10261a;border-color:#274331;color:#bfe3cb}.pa-tag{background:#10261a;border-color:#274331;color:#bfe3cb}.pa-global{border-color:#345545}}'
    ].join('\n');
    document.head.appendChild(style);
  }

  function apiBase(slug) {
    return '/cloudiff/portal/api/projects/' + encodeURIComponent(slug) + '/preview-access';
  }

  function fetchJSON(url, options) {
    return fetch(url, options).then(function (response) {
      return response.json().catch(function () { return {}; }).then(function (body) {
        if (!response.ok || body.ok === false) {
          var err = body && body.error ? body.error : {};
          throw new Error(err.message || ('Falha HTTP ' + response.status));
        }
        return body;
      });
    });
  }

  function load() {
    if (!state.box || !state.slug) return Promise.resolve();
    state.loading = true;
    state.error = '';
    render();
    return fetchJSON(apiBase(state.slug), { credentials: 'same-origin', headers: { 'Accept': 'application/json', 'Cache-Control': 'no-store' } })
      .then(function (data) {
        state.data = data;
        state.loading = false;
        render();
      })
      .catch(function (error) {
        state.loading = false;
        state.error = error.message || 'Não foi possível carregar a allowlist.';
        render();
      });
  }

  function post(payload) {
    state.busy = true;
    state.error = '';
    state.notice = '';
    render();
    return fetchJSON(apiBase(state.slug), {
      method: 'POST', credentials: 'same-origin',
      headers: { 'Accept': 'application/json', 'Content-Type': 'application/json', 'X-CSRF-Token': state.csrf || '' },
      body: JSON.stringify(payload || {})
    }).then(function (result) {
      state.busy = false;
      state.notice = result.global ? 'Proteção global atualizada.' : (payload.action === 'delete' ? 'Regra removida.' : 'Allowlist salva.');
      state.editing = null;
      return load();
    }).catch(function (error) {
      state.busy = false;
      state.error = error.message || 'Não foi possível salvar.';
      render();
    });
  }

  function pill(label, cls) { return '<span class="pa-pill ' + (cls || '') + '">' + esc(label) + '</span>'; }

  function listTags(values, cls) {
    var list = Array.isArray(values) ? values : [];
    if (!list.length) return '<span class="pa-tag">—</span>';
    return list.map(function (item) { return '<span class="pa-tag ' + (cls || '') + '">' + esc(item) + '</span>'; }).join('');
  }

  function entryRow(entry) {
    var cfg = entry.config || {};
    var enforce = cfg.enforce === true ? '<span class="pa-tag warn">forçada</span>'
      : (cfg.enforce === false ? '<span class="pa-tag off">liberada</span>' : '<span class="pa-tag">padrão</span>');
    var lists = [];
    if (cfg.emails && cfg.emails.length) lists.push('<div><strong>E-mails:</strong> ' + listTags(cfg.emails) + '</div>');
    if (cfg.domains && cfg.domains.length) lists.push('<div><strong>Domínios:</strong> ' + listTags(cfg.domains) + '</div>');
    if (cfg.groups && cfg.groups.length) lists.push('<div><strong>Grupos:</strong> ' + listTags(cfg.groups) + '</div>');
    if (cfg.users && cfg.users.length) lists.push('<div><strong>Usuários:</strong> ' + listTags(cfg.users) + '</div>');
    var summary = lists.length ? lists.join('') : '<span class="pa-tag">sem listas (só membros/admin do projeto)</span>';
    var note = cfg.note ? '<div style="color:#66746b;margin-top:4px">' + esc(cfg.note) + '</div>' : '';
    var editable = state.data && state.data.canWrite;
    var buttons = editable
      ? '<div class="pa-row"><button type="button" class="pa-btn" data-pa-edit="' + esc(entry.target) + '">Editar</button>' +
        '<button type="button" class="pa-btn danger" data-pa-delete="' + esc(entry.target) + '">Remover</button></div>'
      : '';
    return '<tr><td><code>' + esc(entry.target) + '</code><div style="color:#66746b;margin-top:3px">' + esc(entry.updated || '') + '</div></td>' +
      '<td>' + enforce + '</td><td>' + summary + note + '</td><td>' + buttons + '</td></tr>';
  }

  function globalBlock(data) {
    var g = data.global || {};
    var isAdmin = Boolean(data.isAdmin);
    var statusLabel = g.enabled ? 'Proteção ativa' : 'Proteção desligada (kill-switch)';
    var controls = '';
    if (isAdmin && data.canWrite) {
      controls = '<label><input type="checkbox" data-pa-global-enabled' + (g.enabled ? ' checked' : '') + '> Proteção ativa</label>' +
        '<label><input type="checkbox" data-pa-global-w1' + (g.enforceW1 ? ' checked' : '') + '> Proteger também o W1 canônico</label>' +
        '<button type="button" class="pa-btn" data-pa-global-save' + (state.busy ? ' disabled' : '') + '>Salvar global</button>';
    } else {
      controls = '<span>Global: <strong>' + esc(g.enabled ? 'ativa' : 'desligada') + '</strong> · W1 ' + (g.enforceW1 ? 'protegido' : 'não protegido') + '</span>' +
        '<span style="color:#66746b">Somente administradores alteram o kill-switch global.</span>';
    }
    return '<div class="pa-global">' + pill(statusLabel, g.enabled ? '' : 'off') + controls + '</div>';
  }

  function formBlock(data) {
    if (!data.canWrite) {
      return '<div class="pa-note">Você tem acesso de leitura. A edição da allowlist exige permissão de escrita no projeto.</div>';
    }
    var editing = state.editing;
    var entry = editing ? (data.entries || []).filter(function (item) { return item.target === editing; })[0] || null : null;
    var cfg = entry ? (entry.config || {}) : {};
    var candidates = data.candidates || [];
    var options = '<option value="">— escolher host/slot do projeto —</option>' + candidates.map(function (item) {
      return '<option value="' + esc(item.hostTarget) + '" data-pa-slot="' + esc(item.slotTarget) + '">' + esc(item.label + ' · ' + item.hostTarget) + '</option>';
    }).join('');
    var targetValue = entry ? entry.target : '';
    var enforceValue = cfg.enforce === true ? 'true' : (cfg.enforce === false ? 'false' : '');
    function join(value) { return Array.isArray(value) ? value.join(', ') : ''; }
    return '<form class="pa-form" data-pa-form>' +
      '<h4>' + (entry ? 'Editar regra ' + esc(entry.target) : 'Adicionar ou atualizar regra') + '</h4>' +
      '<div style="font-size:.8rem;color:#66746b">A regra por host vale para o domínio exato; a regra por slot (ex.: <code>1026-w2</code>) vale para o slot em qualquer estágio correspondente. Host + slot somam; <code>enforce=false</code> libera o host/slot mesmo sem allowlist (continua exigindo login).</div>' +
      '<div class="pa-grid">' +
        '<label class="pa-field">Host/slot do projeto<select data-pa-target-select' + (entry ? ' disabled' : '') + '>' + options + '</select><small>Ou informe manualmente ao lado.</small></label>' +
        '<label class="pa-field">Alvo manual<code>host:&lt;fqdn&gt;</code> ou <code>slot:&lt;pub&gt;-&lt;k&gt;&lt;n&gt;</code><input data-pa-target-input value="' + esc(targetValue) + '" placeholder="slot:1026-w2" autocomplete="off"' + (entry ? ' readonly' : '') + '></label>' +
        '<label class="pa-field">Enforcement<select data-pa-enforce>' +
          '<option value=""' + (enforceValue === '' ? ' selected' : '') + '>padrão do tipo (H/P/W2+ protegidos)</option>' +
          '<option value="true"' + (enforceValue === 'true' ? ' selected' : '') + '>forçar proteção</option>' +
          '<option value="false"' + (enforceValue === 'false' ? ' selected' : '') + '>liberar (não exige allowlist)</option>' +
        '</select></label>' +
      '</div>' +
      '<div class="pa-grid">' +
        '<label class="pa-field">E-mails permitidos<textarea data-pa-emails placeholder="aluno@exemplo.edu.br, outro@exemplo.org">' + esc(join(cfg.emails)) + '</textarea><small>Lista exata de e-mails (vírgula ou linha).</small></label>' +
        '<label class="pa-field">Domínios de e-mail permitidos<textarea data-pa-domains placeholder="ifes.edu.br, exemplo.org">' + esc(join(cfg.domains)) + '</textarea><small>Domínio exato ou subdomínio.</small></label>' +
        '<label class="pa-field">Grupos Authentik permitidos<textarea data-pa-groups placeholder="CloudIF-Professor">' + esc(join(cfg.groups)) + '</textarea><small>Nomes exatos dos grupos.</small></label>' +
        '<label class="pa-field">Usuários Authentik permitidos<textarea data-pa-users placeholder="iff1742962">' + esc(join(cfg.users)) + '</textarea><small>Usernames exatos.</small></label>' +
      '</div>' +
      '<div class="pa-grid">' +
        '<label class="pa-field">Observação<input data-pa-note value="' + esc(cfg.note || '') + '" maxlength="240" placeholder="motivo/contato (opcional)"></label>' +
      '</div>' +
      '<div class="pa-row"><button type="submit" class="pa-btn primary"' + (state.busy ? ' disabled' : '') + '>' + (entry ? 'Salvar alterações' : 'Salvar allowlist') + '</button>' +
      (entry ? '<button type="button" class="pa-btn" data-pa-cancel>Cancelar edição</button>' : '') +
      '<span style="font-size:.76rem;color:#66746b">Mudanças valem em até ~10 s (cache do gate).</span></div>' +
    '</form>';
  }

  function render() {
    if (!state.box) return;
    if (state.loading && !state.data) {
      state.box.innerHTML = '<section class="pa-card"><div class="pa-kicker">Integrações</div><h3 class="pa-title">Allowlist de previews</h3><p class="pa-sub">Carregando configuração de acesso…</p></section>';
      return;
    }
    if (!state.data) {
      state.box.innerHTML = '<section class="pa-card"><div class="pa-kicker">Integrações</div><h3 class="pa-title">Allowlist de previews</h3>' +
        '<div class="pa-note bad" role="alert">' + esc(state.error || 'Não foi possível carregar a allowlist.') + '</div>' +
        '<div class="pa-row"><button type="button" class="pa-btn" data-pa-retry>Tentar novamente</button></div></section>';
      return;
    }
    var data = state.data, g = data.global || {}, entries = data.entries || [];
    var count = entries.length;
    var globalPill = g.enabled ? pill('Gate ativo') : pill('Gate desligado', 'off');
    var body = '<section class="pa-card" data-pa-card>' +
      '<div class="pa-head"><div><div class="pa-kicker">Integrações · Segurança</div>' +
      '<h3 class="pa-title">Allowlist de previews (P1-E)</h3>' +
      '<p class="pa-sub">Protege <strong>Homologação (H)</strong>, <strong>Produção (P)</strong> e <strong>previews de branch (W2+)</strong> com login Authentik + allowlist por host ou slot. Quem é membro do projeto (owner/ACL/permissões) ou admin continua autorizado; o W1 canônico, os hosts estáveis (como <code>1031</code>) e os legados <code>d*</code> não passam por este gate.</p></div>' +
      '<div class="pa-row">' + globalPill + pill(count + ' regra' + (count === 1 ? '' : 's'), count ? 'warn' : '') + '</div></div>' +
      (state.error ? '<div class="pa-note bad" role="alert">' + esc(state.error) + '</div>' : '') +
      (state.notice ? '<div class="pa-note" role="status">' + esc(state.notice) + '</div>' : '') +
      globalBlock(data) +
      '<div class="pa-table-wrap"><table class="pa-table"><thead><tr><th>Alvo</th><th>Enforcement</th><th>Allowlist</th><th>Ações</th></tr></thead><tbody>' +
      (count ? entries.map(entryRow).join('') : '<tr><td colspan="4"><div class="pa-empty">Nenhuma allowlist explícita configurada. H/P e W2+ seguem protegidos pelo padrão (apenas membros/admin do projeto).</div></td></tr>') +
      '</tbody></table></div>' +
      formBlock(data) +
      '<div style="font-size:.74rem;color:#66746b">Fonte: <code>/var/lib/cloudif/preview-access</code> (hosts/, slots/, config.json). Toda alteração é auditada em <code>audit.jsonl</code>.</div>' +
      '</section>';
    state.box.innerHTML = body;
    bind();
  }

  function bind() {
    var box = state.box;
    if (!box || box.__paBound === VERSION) return;
    box.__paBound = VERSION;
    box.addEventListener('click', function (event) {
      var retry = event.target.closest('[data-pa-retry]');
      if (retry) { load(); return; }
      var edit = event.target.closest('[data-pa-edit]');
      if (edit) { state.editing = edit.getAttribute('data-pa-edit'); state.notice = ''; state.error = ''; render(); return; }
      var cancel = event.target.closest('[data-pa-cancel]');
      if (cancel) { state.editing = null; render(); return; }
      var del = event.target.closest('[data-pa-delete]');
      if (del) {
        var target = del.getAttribute('data-pa-delete');
        if (global.confirm('Remover a allowlist de ' + target + '? O alvo volta ao padrão do gate.')) {
          post({ action: 'delete', target: target });
        }
        return;
      }
      var globalSave = event.target.closest('[data-pa-global-save]');
      if (globalSave) {
        var enabled = box.querySelector('[data-pa-global-enabled]');
        var w1 = box.querySelector('[data-pa-global-w1]');
        post({ action: 'global', enabled: enabled ? Boolean(enabled.checked) : undefined,
               enforceW1: w1 ? Boolean(w1.checked) : undefined });
      }
    });
    box.addEventListener('change', function (event) {
      var select = event.target.closest('[data-pa-target-select]');
      if (select) {
        var input = box.querySelector('[data-pa-target-input]');
        if (input && select.value) input.value = select.value;
      }
    });
    box.addEventListener('submit', function (event) {
      var form = event.target.closest('[data-pa-form]');
      if (!form) return;
      event.preventDefault();
      var targetInput = form.querySelector('[data-pa-target-input]');
      var target = targetInput ? text(targetInput.value) : '';
      if (!target) { state.error = 'Informe um host ou slot (ex.: slot:1026-w2).'; state.notice = ''; render(); return; }
      var payload = { action: 'set', target: target, emails: (form.querySelector('[data-pa-emails]') || {}).value || '',
        domains: (form.querySelector('[data-pa-domains]') || {}).value || '',
        groups: (form.querySelector('[data-pa-groups]') || {}).value || '',
        users: (form.querySelector('[data-pa-users]') || {}).value || '',
        note: (form.querySelector('[data-pa-note]') || {}).value || '' };
      var enforce = form.querySelector('[data-pa-enforce]');
      if (enforce) payload.enforce = enforce.value === '' ? 'inherit' : enforce.value === 'true';
      post(payload);
    });
  }

  function mount(box, options) {
    if (!box || box.nodeType !== 1) return false;
    var opts = options || {};
    var slug = text(opts.slug);
    if (!slug) return false;
    ensureStyle();
    if (state.box === box && state.slug === slug) return true;
    state.box = box;
    state.slug = slug;
    state.csrf = text(opts.csrf || '');
    state.data = null;
    state.editing = null;
    state.error = '';
    state.notice = '';
    state.busy = false;
    load();
    return true;
  }

  function unmount() {
    if (state.box) { try { state.box.innerHTML = ''; } catch (_) {} }
    state.box = null; state.slug = ''; state.data = null; state.editing = null;
    state.error = ''; state.notice = ''; state.busy = false;
  }

  global.CloudIFPreviewAccess = {
    __module: 'cloudif-preview-access', version: VERSION,
    mount: mount, unmount: unmount, refresh: load
  };
})(typeof window !== 'undefined' ? window : this);
