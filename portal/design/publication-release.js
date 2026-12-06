(() => {
  if (window.CloudIFReleaseFlow) return;

  const esc = value => String(value ?? '').replace(/[&<>"']/g, char => ({
    '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;'
  }[char]));
  const model = {
    slug: '', tab: 'preview', data: null, csrf: '', approval: null,
    poll: null, busy: false, opener: null, autoPreviewAttempted: false,
    branches: [], branchesLoaded: false, branchesLoading: false,
    previewPreparing: false, previewError: '', permissionsOpen: false, authRedirecting: false,
    pendingEnvironmentRefresh: false, productionIdentity: ''
  };
  let body = null;
  const environmentToTab = { preview: 'preview', homologation: 'homologation', production: 'publication' };
  const tabToEnvironment = { preview: 'preview', homologation: 'homologation', publication: 'production' };
  function syncEnvironment(tab) {
    document.dispatchEvent(new CustomEvent('cloudif:publication-environment-select', { detail: { slug: model.slug, environment: tabToEnvironment[tab] || 'preview' } }));
  }

  function apiBase() {
    return '/cloudiff/portal/api/projects/' + encodeURIComponent(model.slug) + '/release-flow';
  }

  function authenticationStartUrl() {
    return '/outpost.goauthentik.io/start?rd=' + encodeURIComponent(window.location.href);
  }

  function redirectForAuthentication() {
    if (model.authRedirecting) return;
    model.authRedirecting = true;
    window.setTimeout(() => window.location.assign(authenticationStartUrl()), 30);
  }

  async function call(url, options = {}) {
    const response = await fetch(url, {
      credentials: 'same-origin',
      redirect: 'manual',
      cache: 'no-store',
      headers: { Accept: 'application/json', 'Cache-Control': 'no-store', ...(options.headers || {}) },
      ...options
    });
    if (response.type === 'opaqueredirect' || response.status === 0 || (response.status >= 300 && response.status < 400)) {
      redirectForAuthentication();
      throw new Error('Sessão expirada. Redirecionando para autenticação…');
    }
    const data = await response.json().catch(() => ({ ok: false, error: { message: 'Resposta inválida da plataforma.' } }));
    if (!response.ok || !data.ok) {
      const error = data.error || {};
      throw new Error(String(error.message || error.code || data.message || 'Operação indisponível.'));
    }
    return data;
  }

  function post(operation, payload = {}) {
    return call(apiBase() + '/' + operation, {
      method: 'POST',
      headers: { 'Content-Type': 'application/json', 'X-CSRF-Token': model.csrf },
      body: JSON.stringify(payload)
    });
  }

  function selectTab(name, sync = true) {
    model.permissionsOpen = false;
    model.tab = ['preview', 'homologation', 'publication'].includes(name) ? name : 'preview';
    if (sync) syncEnvironment(model.tab);
    render();
  }

  function activeRelease() {
    const data = model.data || {};
    return (data.releases || []).find(item => Number(item.is_active) === 1) || data.legacyProduction || null;
  }

  function productionIdentity(data = model.data || {}) {
    const active = (data.releases || []).find(item => Number(item.is_active) === 1) || data.legacyProduction || null;
    if (!active) return '';
    const runtime = active.runtime || {};
    const publication = Number(active.publication_number || active.deploy_number || 0);
    const deployment = String(runtime.productionDeploymentId || runtime.homologationDeploymentId || '');
    return publication ? ('P' + publication + '|' + deployment) : '';
  }

  function latestCandidate(data = model.data || {}) {
    return (data.candidates || []).find(
      item => ['awaiting_homologation', 'homologated'].includes(String(item.status || ''))
    ) || null;
  }

  function activationFor(candidate) {
    return ((model.data || {}).activationRequests || []).find(
      item => Number(item.candidate_number) === Number(candidate && candidate.candidate_number)
    ) || null;
  }

  function jobProgressPercent(job) {
    if (!job) return 0;
    const common = {
      queued: 5,
      preparing: 12,
      snapshot: 20,
      validating: 30,
      building: 42,
      deploying: 58,
      production: 62,
      https: 85,
      promoting: 90,
      completed: 100
    };
    if (job.status === 'succeeded') return 100;
    if (job.status === 'failed') return 100;
    return common[String(job.step || '').toLowerCase()] || (job.status === 'running' ? 10 : 5);
  }

  function jobHtml() {
    const job = model.data && model.data.job;
    if (!job) return '';
    const labels = {
      homologation_candidate: 'Preparando Homologação',
      production_release: 'Publicando em Produção',
      history_prepare: 'Preparando versão histórica'
    };
    if (job.status === 'failed') {
      return `<div class="release-note"><strong>Falha na última operação.</strong><span>${esc(job.message || 'A operação não foi concluída.')}</span></div>`;
    }
    if (!['queued', 'running'].includes(job.status)) return '';
    const position = Math.max(0, Number(job.queuePosition || 0));
    const queueLabel = job.status === 'queued' && position > 0 ? `Posição ${position} na fila global` : '';
    if (job.operation === 'history_prepare') {
      const queueStatus = queueLabel || 'Preparando versão histórica';
      return `<div class="release-job" role="status" aria-live="polite"><div class="release-job-head"><strong>${esc(labels[job.operation])}</strong><span>${esc(queueStatus)}</span></div><span>${esc(job.message || 'Aguardando preparo…')}</span><progress aria-label="${esc(queueStatus)}"></progress></div>`;
    }
    const percent = jobProgressPercent(job);
    const headRight = queueLabel
      ? `<span class="release-job-queue">${esc(queueLabel)}</span>`
      : `<span class="release-job-percent">${percent}%</span>`;
    const progressBar = queueLabel
      ? `<progress aria-label="${esc(queueLabel)}"></progress>`
      : `<progress max="100" value="${percent}" aria-label="Progresso ${percent}%"></progress>`;
    return `<div class="release-job" role="status" aria-live="polite"><div class="release-job-head"><strong>${esc(labels[job.operation] || 'Operação em andamento')}</strong>${headRight}</div><span>${esc(job.message || 'Processando…')}</span>${progressBar}</div>`;
  }

  function stageIntro(code, title, text, badge, badgeClass = '') {
    return `<div class="release-stage-head"><div><span class="release-kicker">${esc(code)}</span><h3>${esc(title)}</h3><p>${esc(text)}</p></div><span class="release-badge ${badgeClass}">${esc(badge)}</span></div>`;
  }

  function renderPreview() {
    const data = model.data || {};
    const preview = data.preview || {};
    const ready = Boolean(preview.configured && preview.healthy);
    const code = preview.stageCode || 'W1';
    const git = preview.git || {};
    let action = '';
    if (model.previewPreparing) {
      action = '<button class="btn" type="button" disabled>Preparando Preview automaticamente…</button>';
    } else if (data.canSubmitHomologation) {
      const refresh = '<button class="btn light" type="button" data-release-action="preview-refresh">Atualizar Preview</button>';
      const submit = ready
        ? '<button class="btn" type="button" data-release-action="homologation-create">Enviar Preview para homologação</button>'
        : '';
      action = refresh + submit;
    }
    const currentBranch = String([preview.branch, git.branch].find(value => String(value || '').trim()) || '');
    const branchList = Array.isArray(model.branches) ? model.branches.slice() : [];
    if (currentBranch && !branchList.some(item => item.name === currentBranch)) branchList.unshift({ name: currentBranch, commit: git.head || '' });
    const branchOptions = branchList.map(item => `<option value="${esc(item.name)}"${item.name === currentBranch ? ' selected' : ''}>${esc(item.name)}</option>`).join('');
    const branchPanel = data.canSubmitHomologation
      ? `<div class="release-branch"><label>Branch exibida<select data-preview-branch-select>${branchOptions || `<option value="${esc(currentBranch)}">${esc(currentBranch || 'main')}</option>`}</select></label><button class="btn light" type="button" data-release-action="preview-branch-apply">Aplicar branch</button><span class="small">Atual: <code>${esc(currentBranch || '—')}</code></span></div>`
      : '';
    if (data.canSubmitHomologation && !model.branchesLoaded && !model.branchesLoading) window.setTimeout(() => { void loadBranches(); }, 0);
    const note = model.previewError
      ? `<div class="release-note"><strong>Preview ainda não ficou pronto.</strong><span>${esc(model.previewError)}</span></div>`
      : '';
    return jobHtml() + `<section class="release-stage">${stageIntro(
      code + ' · Preview',
      ready ? 'Preview pronto' : (model.previewPreparing ? 'Preparando Preview' : 'Preview em preparação'),
      'O Preview acompanha automaticamente o que está em desenvolvimento. Quando estiver pronto, envie o mesmo estado para Homologação.',
      ready ? 'Pronto' : (model.previewPreparing ? 'Preparando' : 'Pendente'),
      ready ? 'ok' : ''
    )}${note}${branchPanel}<div class="release-grid"><div class="release-box"><span>Estado</span><strong>${ready ? 'Online' : 'Preparação automática'}</strong></div><div class="release-box"><span>Git atual</span><strong>${esc(git.status || 'Aguardando')}</strong><small>${esc((git.head || '').slice(0, 12))}</small></div></div><div class="release-primary-action">${action}</div></section>`;
  }

  function renderHomologation() {
    const data = model.data || {};
    const candidate = latestCandidate();
    const preview = data.preview || {};
    const previewReady = Boolean(preview.configured && preview.healthy);
    const job = data.job || {};
    const creatingCandidate = job.operation === 'homologation_candidate'
      && ['queued', 'running'].includes(job.status);
    if (!candidate) {
      const action = creatingCandidate
        ? '<button class="btn" type="button" disabled>Criando candidato…</button>'
        : previewReady && data.canSubmitHomologation
          ? '<button class="btn" type="button" data-release-action="homologation-create">Enviar Preview para homologação</button>'
          : '<button class="btn" type="button" disabled>Aguardando Preview</button>';
      const title = creatingCandidate ? 'Criando candidato congelado' : 'Aguardando candidato';
      const description = creatingCandidate
        ? (job.message || 'Criando candidato congelado…')
        : 'Homologação recebe uma cópia congelada do Preview atual. Código e origem Forgejo não mudam automaticamente; variáveis do estágio podem ser ajustadas explicitamente.';
      const badge = creatingCandidate ? 'Candidato em preparação' : 'Sem candidato';
      return jobHtml() + `<section class="release-stage">${stageIntro(
        'H · Homologação', title, description, badge
      )}<div class="release-primary-action">${action}</div></section>`;
    }

    const labels = {
      awaiting_homologation: 'Aguardando homologação',
      homologated: 'Homologado', rejected: 'Rejeitado', published: 'Publicado'
    };
    let actions = '';
    let compatibilityNote = '';
    if (candidate.status === 'awaiting_homologation' && data.canHomologate) {
      actions = `<button class="btn" type="button" data-release-action="homologation-approve" data-candidate="${Number(candidate.candidate_number)}">Homologar</button><button class="btn light" type="button" data-release-action="homologation-reject" data-candidate="${Number(candidate.candidate_number)}">Rejeitar</button>`;
    } else if (candidate.status === 'homologated') {
      const sameInstanceCompatible = Boolean((candidate.runtimeDiff || {}).sameInstancePromotionRequired === true);
      if (sameInstanceCompatible && data.canPublish) {
        actions = `<button class="btn" type="button" data-release-action="production-publish" data-candidate="${Number(candidate.candidate_number)}">Enviar para Produção</button>`;
      } else if (sameInstanceCompatible) {
        actions = '<button class="btn" type="button" disabled>Enviar para Produção</button>';
        compatibilityNote = '<div class="release-note"><strong>Publicação restrita.</strong><span>Peça a um dono, Professor, Administrador ou usuário autorizado deste projeto.</span></div>';
      } else {
        actions = '<button class="btn" type="button" disabled title="Esta Homologação foi criada antes do contrato de promoção da mesma instância.">Enviar para Produção</button>' + (data.canWrite ? '<button class="btn light" type="button" data-release-action="homologation-create">Enviar Preview atual para nova Homologação</button>' : '');
        compatibilityNote = '<div class="release-note"><strong>Homologação legada.</strong><span>Este candidato foi criado antes do fluxo atual. Para garantir que Produção receba exatamente a mesma instância testada, gere uma nova Homologação a partir do Preview atual.</span></div>';
      }
    } else if (['rejected', 'published'].includes(candidate.status) && data.canWrite) {
      actions = '<button class="btn" type="button" data-release-action="homologation-create">Enviar novo Preview para homologação</button>';
    }
    const active = activeRelease();
    const promoted = candidate.status === 'published' && active && Number(active.candidate_number) === Number(candidate.candidate_number);
    const promotedCode = promoted ? (active.stage_code || ('P' + Number(candidate.published_publication_number || 0))) : '';
    const stageCode = promoted ? `${candidate.stage_code || 'H'} → ${promotedCode}` : (candidate.stage_code || 'H');
    const stageTitle = promoted ? 'Promovida para Produção' : (labels[candidate.status] || candidate.status);
    const stageDescription = promoted
      ? `Esta Homologação foi concluída e promovida como ${promotedCode}. O registro H é mantido somente como histórico de auditoria.`
      : 'O código e o clone de origem estão congelados em relação ao Forgejo. Variáveis da Homologação podem ser ajustadas explicitamente antes do aceite; o Preview continua evoluindo em paralelo.';
    const stageBadge = promoted ? `${promotedCode} ativa` : (labels[candidate.status] || candidate.status);
    const frozenBranch = String(((candidate.runtimeDiff || {}).sourceBranch) || ((candidate.diff || {}).sourceBranch) || '');
    return jobHtml() + `<section class="release-stage">${stageIntro(
      stageCode + (promoted ? ' · Ciclo concluído' : ' · Homologação'),
      stageTitle,
      stageDescription,
      stageBadge,
      ['homologated', 'published'].includes(candidate.status) ? 'ok' : ''
    )}<div class="release-grid"><div class="release-box"><span>Commit congelado</span><code>${esc((candidate.commit_sha || '').slice(0, 12))}</code></div><div class="release-box"><span>Branch congelada</span><strong>${esc(frozenBranch || '—')}</strong></div><div class="release-box"><span>Origem</span><strong>W${Number(candidate.preview_generation || 0)}</strong></div></div>${compatibilityNote}<div class="release-primary-action">${actions}</div></section>`;
  }

  function renderProduction() {
    const data = model.data || {};
    const candidate = (data.candidates || []).find(item => item.status === 'homologated') || latestCandidate();
    const active = activeRelease();
    let action = '';
    let permissionNote = '';

    if (candidate && candidate.status === 'homologated') {
      if (data.canPublish) {
        action = `<button class="btn" type="button" data-release-action="production-publish" data-candidate="${Number(candidate.candidate_number)}">Enviar para Produção</button>`;
      } else {
        permissionNote = '<div class="release-note"><strong>Publicação restrita.</strong><span>Peça a um dono, Professor, Administrador ou usuário autorizado deste projeto.</span></div>';
      }
    }

    const activeBranch = String(((active || {}).runtime || {}).sourceBranch || '');
    const current = active
      ? `<div class="release-grid"><div class="release-box"><span>Produção atual</span><strong>${esc(active.stage_code || 'P ativa')}</strong></div><div class="release-box"><span>Branch em Produção</span><strong>${esc(activeBranch || '—')}</strong></div><div class="release-box"><span>Endereço principal</span><strong>${esc(data.primaryUrl || active.stableUrl || active.stable_hostname || active.url || 'Ativo')}</strong></div></div>`
      : '<div class="release-note"><strong>Ainda não há Produção ativa.</strong><span>Homologue um candidato para habilitar a publicação.</span></div>';
    const historical = (data.releases || []).filter(item => Number(item.is_active) !== 1);
    const canRollback = Boolean(data.isOwner || data.isAdmin);
    const history = historical.length ? `<div class="release-history"><strong>Histórico de Produção</strong><span class="small">Versões anteriores permanecem Offline. <strong>Subir</strong> liga somente a versão Pn para teste; <strong>Ativar no endereço principal</strong> é a única ação que troca a Produção estável.</span>${historical.map(item => {
      const code = item.stage_code || ('P' + Number(item.publication_number || 0));
      const publication = Number(item.publication_number || 0);
      const runtimeState = item.runtimeState || {};
      const online = Boolean(runtimeState.online);
      const healthy = Boolean(runtimeState.healthy);
      const deleted = String(runtimeState.state||'')==='deleted';
      const attention = String(runtimeState.state||'')==='attention';
      const badge = online
        ? (healthy ? '<span class="release-badge ok">Online</span>' : '<span class="release-badge warn">Online · atenção</span>')
        : deleted ? '<span class="release-badge">Containers excluídos</span>'
        : attention ? '<span class="release-badge warn">Estado indisponível</span>'
        : '<span class="release-badge">Offline</span>';
      let actions = '<span class="pill muted">Somente responsável/admin</span>';
      if (canRollback) {
        const activateLabel = data.primaryHostname ? `Ativar em ${esc(data.primaryHostname)}` : 'Ativar no endereço principal';
        const deleteAllowed = Boolean(runtimeState.canDelete);
        actions = online
          ? `<div class="release-actions"><button class="btn light" type="button" data-release-action="production-history-stop" data-publication="${publication}">Desligar</button><button class="btn" type="button" data-release-action="production-rollback" data-publication="${publication}">${activateLabel}</button><button class="btn light" type="button" disabled title="Desligue a publicação antes de excluir os containers.">Excluir container</button></div>`
          : `<div class="release-actions"><button class="btn light" type="button" data-release-action="production-history-prepare" data-publication="${publication}">Subir</button><button class="btn" type="button" data-release-action="production-rollback" data-publication="${publication}">${activateLabel}</button>${deleteAllowed?`<button class="btn light" type="button" data-release-action="production-history-delete" data-publication="${publication}" data-delete-mode="${runtimeState.legacy?'legacy-final':'snapshot'}">Excluir container</button>`:''}</div>`;
      }
      return `<div class="release-history-row"><span><strong>${esc(code)}</strong><small>${esc((item.runtime || {}).sourceCommit || item.created_at || '')}</small>${item.environment_digest ? `<small title="Digest imutável do ambiente">digest ${esc(String(item.environment_digest).slice(0, 12))}</small>` : ''}${badge}</span>${actions}</div>`;
    }).join('')}</div>` : '';

    return jobHtml() + `<section class="release-stage">${stageIntro(
      'P · Produção',
      active && active.legacy ? 'Produção legada ativa' : active ? 'Produção ativa' : 'Pronto para publicar',
      'Produção recebe exatamente o artefato homologado, sem reconstrução entre H e P.',
      active ? (active.stage_code || 'Ativa') : 'Sem P ativa',
      active ? 'ok' : ''
    )}${current}${permissionNote}<div class="release-primary-action">${action}</div>${history}</section>`;
  }


  function renderPermissions() {
    const data = model.data || {};
    const users = data.permissionUsers || [];
    const rows = users.map(item => {
      const disabled = item.locked || !data.canManagePermissions ? ' disabled' : '';
      const locked = item.locked ? '<span class="release-permission-lock">Padrão do perfil</span>' : '';
      return `<div class="release-permission-row" data-release-permission-user="${esc(item.username)}" data-locked="${item.locked ? '1' : '0'}">
        <div><strong>${esc(item.username)}</strong><small>${esc(item.source || 'Membro do projeto')}</small>${locked}</div>
        <label><input type="checkbox" data-permission-homologate${item.homologate ? ' checked' : ''}${disabled}> Homologar</label>
        <label><input type="checkbox" data-permission-publish${item.publish ? ' checked' : ''}${disabled}> Publicar</label>
      </div>`;
    }).join('') || '<div class="release-note"><strong>Nenhum membro individual listado.</strong><span>Vincule usuários ao projeto para delegar Homologação ou Produção.</span></div>';
    const save = data.canManagePermissions
      ? '<button class="btn" type="button" data-release-action="permissions-save">Salvar permissões</button>'
      : '';
    return `<section class="release-permissions">
      <div class="release-stage-head"><div><span class="release-kicker">Autorização do projeto</span><h3>Autorizar homologação e publicação</h3><p>Quem pode homologar e publicar é definido aqui. Administrador CloudIFF, Professor e dono do projeto têm acesso por padrão; os demais membros só recebem o que for marcado aqui.</p></div></div>
      <div class="release-permission-list">${rows}</div>
      <div class="release-primary-action">${save}<button class="btn light" type="button" data-release-action="permissions-close">Voltar ao fluxo</button></div>
    </section>`;
  }

  async function savePermissions() {
    if (!model.data || !model.data.canManagePermissions) return;
    const entries = [...body.querySelectorAll('[data-release-permission-user]')]
      .filter(row => row.dataset.locked !== '1')
      .map(row => ({
        username: row.dataset.releasePermissionUser,
        homologate: Boolean(row.querySelector('[data-permission-homologate]')?.checked),
        publish: Boolean(row.querySelector('[data-permission-publish]')?.checked)
      }));
    await post('permissions', { entries });
    model.permissionsOpen = true;
    await load();
  }


  function render() {
    if (!body) return;
    if (!model.data) {
      body.innerHTML = '<p>Carregando fluxo…</p>';
      return;
    }
    if (model.permissionsOpen) {
      body.innerHTML = renderPermissions();
      bindActions();
      return;
    }
    const content = model.tab === 'preview'
      ? renderPreview()
      : model.tab === 'homologation'
        ? renderHomologation()
        : renderProduction();
    const permissionAction = model.data.canManagePermissions
      ? '<div class="release-embedded-tools"><button class="btn light" type="button" data-release-permissions>Autorizar homologação e publicação</button></div>'
      : '';
    body.innerHTML = content + permissionAction;
    bindActions();
  }

  function updateSummary(slug, data) {
    document.querySelectorAll('[data-release-flow-summary="' + CSS.escape(slug) + '"]').forEach(root => {
      const w = root.querySelector('[data-release-summary-w]');
      const h = root.querySelector('[data-release-summary-h]');
      const p = root.querySelector('[data-release-summary-p]');
      const preview = data.preview || {};
      const candidate = latestCandidate(data);
      const releases = data.releases || [];
      const release = releases.find(item => Number(item.is_active) === 1) || data.legacyProduction;
      const manager = root.closest('.publication-manager-resource');
      if (manager) {
        const byNumber = new Map(releases.map(item => [Number(item.publication_number || item.deploy_number || 0), item]));
        manager.querySelectorAll('[data-publication-runtime-row]').forEach(row => {
          const publication = Number(row.dataset.publicationNumber || 0);
          const item = byNumber.get(publication);
          if (!item) return;
          const runtimeState = item.runtimeState || {};
          const online = Boolean(runtimeState.online);
          const healthy = Boolean(runtimeState.healthy);
          const deleted = String(runtimeState.state || '') === 'deleted';
          const attention = String(runtimeState.state || '') === 'attention';
          const active = Number(item.is_active || 0) === 1;
          const stateCell = row.querySelector('[data-publication-runtime-state]');
          const openCell = row.querySelector('[data-publication-runtime-open]');
          if (stateCell) {
            stateCell.textContent = active
              ? (online ? (healthy ? 'Ativa · Online' : 'Ativa · Online com atenção') : 'Ativa · atenção')
              : online ? (healthy ? 'Online' : 'Online · atenção')
              : deleted ? 'Containers excluídos'
              : attention ? 'Estado indisponível'
              : 'Offline';
          }
          if (openCell) {
            const url = String(item.url || row.dataset.publicationUrl || '');
            openCell.innerHTML = (online && url)
              ? `<a href="${esc(url)}" target="_blank" rel="noopener">Abrir</a>`
              : deleted ? '<span class="cm-muted">Containers excluídos</span>'
              : attention ? '<span class="cm-muted">Verifique no Ambiente de publicação</span>'
              : '<span class="cm-muted">Offline · suba para abrir</span>';
          }
        });
      }
      w.textContent = preview.configured ? (preview.stageCode + ' · ' + (preview.healthy ? 'online' : 'atenção')) : 'Preparação automática';
      const candidateJob = data.job || {};
      const creatingCandidate = !candidate && candidateJob.operation === 'homologation_candidate' && ['queued', 'running'].includes(candidateJob.status);
      h.textContent = candidate ? (candidate.stage_code + ' · ' + ({ awaiting_homologation: 'aguardando', homologated: 'homologado', rejected: 'rejeitado', published: 'publicado' }[candidate.status] || candidate.status)) : (creatingCandidate ? 'Criando candidato…' : 'Sem candidato');
      p.textContent = release ? (release.legacy ? release.stage_code + ' · legado' : (release.stage_code || 'P ativa')) : 'Sem publicação';
    });
  }

  async function recoverHealthyPreviewAfterEnsureFailure(error, fallbackMessage) {
    try {
      await load();
      const preview = (model.data || {}).preview || {};
      if (preview.configured && preview.healthy) {
        model.previewError = '';
        render();
        updateSummary(model.slug, model.data);
        return true;
      }
    } catch (_) {}
    model.previewError = String((error && error.message) || fallbackMessage || 'Não foi possível atualizar o Preview.');
    render();
    return false;
  }

  async function ensurePreviewAutomatically() {
    if (model.autoPreviewAttempted || model.previewPreparing || !model.data || !model.data.canSubmitHomologation) return;
    const preview = model.data.preview || {};
    if (preview.configured && preview.healthy) return;
    model.autoPreviewAttempted = true;
    model.previewPreparing = true;
    model.previewError = '';
    model.permissionsOpen = false;
    render();
    try {
      await post('preview/ensure', {});
      model.previewPreparing = false;
      await load();
    } catch (error) {
      model.previewPreparing = false;
      await recoverHealthyPreviewAfterEnsureFailure(error, 'Não foi possível preparar o Preview automaticamente.');
    }
  }

  async function load() {
    clearTimeout(model.poll);
    try {
      const data = await call(apiBase());
      const previousProductionIdentity = model.productionIdentity;
      const nextProductionIdentity = productionIdentity(data);
      model.data = data;
      model.productionIdentity = nextProductionIdentity;
      model.csrf = data.csrfToken || model.csrf;
      model.approval = null;
      const activation = (data.activationRequests || [])[0];
      if (activation && activation.approval_id) {
        try {
          model.approval = await call(apiBase() + '/approval/status?approvalId=' + encodeURIComponent(activation.approval_id));
        } catch (_) {}
      }
      render();
      updateSummary(model.slug, data);
      if (previousProductionIdentity && nextProductionIdentity && previousProductionIdentity !== nextProductionIdentity) {
        document.dispatchEvent(new CustomEvent('cloudif:publication-state-changed', {
          detail: { slug: model.slug, status: 'succeeded', operation: 'production/identity-changed', productionIdentity: nextProductionIdentity }
        }));
      }
      const terminalJob = data.job && ['succeeded', 'failed'].includes(String(data.job.status || ''));
      if (model.pendingEnvironmentRefresh && terminalJob) {
        model.pendingEnvironmentRefresh = false;
        document.dispatchEvent(new CustomEvent('cloudif:publication-state-changed', {
          detail: { slug: model.slug, status: String(data.job.status || ''), operation: String(data.job.operation || '') }
        }));
      }
      if (model.tab === 'preview' && !(data.preview || {}).configured && !model.autoPreviewAttempted) {
        void ensurePreviewAutomatically();
      }
      if (data.job && ['queued', 'running'].includes(data.job.status)) model.poll = setTimeout(load, 2200);
    } catch (error) {
      body.innerHTML = `<div class="release-note"><strong>Não foi possível carregar o fluxo.</strong><span>${esc(error.message)}</span></div>`;
    }
  }

  async function act(operation, payload = {}, message = 'Processando…', nextTab = '') {
    if (model.busy) return;
    model.busy = true;
    body.insertAdjacentHTML('afterbegin', `<div class="release-job"><strong>${esc(message)}</strong><progress></progress></div>`);
    try {
      await post(operation, payload);
      if (['homologation/enqueue', 'rollback'].includes(operation)) model.pendingEnvironmentRefresh = true;
      if (nextTab) { model.tab = nextTab; syncEnvironment(nextTab); }
      await load();
    } catch (error) {
      await load();
      body.insertAdjacentHTML('afterbegin', `<div class="release-note"><strong>Não foi possível concluir.</strong><span>${esc(error.message)}</span></div>`);
    } finally {
      model.busy = false;
    }
  }

  async function requestProduction(candidate) {
    if (model.busy) return;
    model.busy = true;
    try {
      await post('production/publish', { candidateNumber: Number(candidate) });
      model.pendingEnvironmentRefresh = true;
      model.tab = 'publication';
      syncEnvironment('publication');
      await load();
    } catch (error) {
      await load();
      body.insertAdjacentHTML('afterbegin', `<div class="release-note"><strong>Publicação não iniciada.</strong><span>${esc(error.message)}</span></div>`);
    } finally {
      model.busy = false;
    }
  }


  async function refreshPreview() {
    if (model.busy) return;
    model.busy = true;
    model.previewError = '';
    body.insertAdjacentHTML('afterbegin', '<div class="release-job"><strong>Atualizando Preview…</strong><progress></progress></div>');
    try {
      await post('preview/ensure', {});
      await load();
    } catch (error) {
      await recoverHealthyPreviewAfterEnsureFailure(error, 'Não foi possível atualizar o Preview.');
    } finally {
      model.busy = false;
    }
  }


  async function loadBranches() {
    if (model.branchesLoading) return;
    model.branchesLoading = true;
    try {
      const data = await post('preview/branches', {});
      model.branches = Array.isArray(data.branches) ? data.branches : [];
    } catch (_) {
      model.branches = [];
    } finally {
      model.branchesLoading = false;
      model.branchesLoaded = true;
      render();
    }
  }

  async function applyBranch() {
    if (model.busy) return;
    const select = body.querySelector('[data-preview-branch-select]');
    const branch = select ? String(select.value || '') : '';
    if (!branch) return;
    const preview = (model.data || {}).preview || {};
    const current = String(preview.branch || (preview.git || {}).branch || '');
    if (branch === current) return;
    if (!confirm('Exibir a branch ' + branch + ' no Preview? O container W1 será reiniciado com o código dessa branch.')) return;
    model.busy = true;
    model.previewError = '';
    body.insertAdjacentHTML('afterbegin', '<div class="release-job"><strong>Trocando a branch do Preview…</strong><progress></progress></div>');
    try {
      await post('preview/branch', { branch });
      model.branchesLoaded = false;
      await load();
    } catch (error) {
      model.previewError = error.message;
      render();
    } finally {
      model.busy = false;
    }
  }

  function bindActions() {
    body.querySelectorAll('[data-release-permissions]').forEach(button => button.onclick = () => { model.permissionsOpen = true; render(); });
    body.querySelectorAll('[data-release-action]').forEach(button => {
      button.onclick = async () => {
        const action = button.dataset.releaseAction;
        const candidate = Number(button.dataset.candidate || 0);
        if (action === 'preview-refresh') {
          return refreshPreview();
        }
        if (action === 'preview-branch-apply') {
          return applyBranch();
        }
        if (action === 'homologation-create') {
          return act('homologation/enqueue', {}, 'Enviando Preview para Homologação…', 'homologation');
        }
        if (action === 'homologation-approve') {
          return act('homologation/approve', { candidateNumber: candidate }, 'Homologando candidato…');
        }
        if (action === 'homologation-reject') {
          const note = prompt('Motivo da rejeição:') || '';
          if (note.trim()) return act('homologation/reject', { candidateNumber: candidate, note }, 'Registrando rejeição…');
          return;
        }
        if (action === 'production-publish') return requestProduction(candidate);
        if (action === 'production-history-prepare') {
          const publication = Number(button.dataset.publication || 0);
          if (!publication) return;
          return act('production/history/prepare', { publicationNumber: publication }, 'Subindo P' + publication + ' para teste…', 'publication');
        }
        if (action === 'production-history-stop') {
          const publication = Number(button.dataset.publication || 0);
          if (!publication) return;
          return act('production/history/stop', { publicationNumber: publication }, 'Desligando P' + publication + '…', 'publication');
        }
        if (action === 'production-history-delete') {
          const publication = Number(button.dataset.publication || 0);
          if (!publication) return;
          const legacyFinal = button.dataset.deleteMode === 'legacy-final';
          const warning = legacyFinal
            ? ('Excluir P' + publication + ' definitivamente do histórico operacional? O container será removido e a linha deixará de aparecer. Esta versão legada não possui snapshot automático para reidratação; a auditoria técnica permanece interna.')
            : ('Excluir P' + publication + ' do histórico operacional? Os containers/volumes runtime serão removidos e a linha deixará de aparecer nas listas. A auditoria técnica e o snapshot permanecem preservados internamente.');
          if (!confirm(warning)) return;
          return act('production/history/delete', { publicationNumber: publication }, 'Excluindo containers de P' + publication + '…', 'publication');
        }
        if (action === 'production-rollback') {
          const publication = Number(button.dataset.publication || 0);
          if (!publication) return;
          if (!confirm('Ativar P' + publication + ' em ' + (((model.data||{}).primaryHostname)||'o endereço principal') + '? A versão será subida e validada antes do cutover; a Produção atual só será desligada depois.')) return;
          return act('rollback', { publicationNumber: publication }, 'Ativando P' + publication + ' no endereço principal…', 'publication');
        }
        if (action === 'permissions-save') return savePermissions();
        if (action === 'permissions-close') { model.permissionsOpen = false; return render(); }
      };
    });
  }

  function mountEmbedded(detail = {}) {
    const host = detail.host;
    const slug = String(detail.slug || '').trim();
    if (!(host instanceof Element) || !slug) return;
    const environment = ['preview', 'homologation', 'production'].includes(detail.environment) ? detail.environment : 'preview';
    const changedProject = model.slug !== slug;
    body = host;
    model.slug = slug;
    model.tab = environmentToTab[environment] || 'preview';
    model.permissionsOpen = false;
    if (changedProject) {
      clearTimeout(model.poll);
      model.poll = null;
      model.data = null;
      model.csrf = '';
      model.approval = null;
      model.autoPreviewAttempted = false;
      model.previewPreparing = false;
      model.previewError = '';
      model.branches = [];
      model.branchesLoaded = false;
      model.branchesLoading = false;
      model.productionIdentity = '';
    }
    render();
    void load();
  }

  window.CloudIFReleaseFlow = { mount: mountEmbedded };
  document.addEventListener('cloudif:publication-release-mount', event => mountEmbedded(event.detail || {}));

  const roots = [...document.querySelectorAll('[data-release-flow-summary]')];
  async function loadSummary(root) {
    const slug = root.dataset.releaseFlowSummary;
    if (!slug) return;
    try {
      updateSummary(slug, await call('/cloudiff/portal/api/projects/' + encodeURIComponent(slug) + '/release-flow'));
    } catch (_) {}
  }
  if ('IntersectionObserver' in window) {
    const observer = new IntersectionObserver(entries => entries.forEach(entry => {
      if (entry.isIntersecting) {
        void loadSummary(entry.target);
        observer.unobserve(entry.target);
      }
    }), { rootMargin: '150px' });
    roots.forEach(root => observer.observe(root));
  } else {
    roots.forEach(root => void loadSummary(root));
  }
})();
