"""cloudif_branch_previews_panel — API do painel "Previews de branch".

O painel NÃO se monta sozinho: este módulo apenas define o objeto global

    window.CloudIFBranchPreviews

com o contrato abaixo (quem monta é a aba "Previews" do Portal):

    CloudIFBranchPreviews.mount(hostElement, { slug: 'sgrep-v2' })  -> painel montado dentro do host
    CloudIFBranchPreviews.mount(hostSelector, { slug: 'sgrep-v2' })
    CloudIFBranchPreviews.unmount()                                 -> desanexa, limpa timers/polling/cache
    CloudIFBranchPreviews.mountFromDom(root?)                       -> monta o 1º [data-cloudiff-branch-previews]
    CloudIFBranchPreviews.isMounted()                               -> boolean
    CloudIFBranchPreviews.current()                                 -> {slug, host, panel} | null
    CloudIFBranchPreviews.supported                                -> ['sgrep-v2']
    CloudIFBranchPreviews.version                                  -> '2.3.0'

Regras:
  * o slug vem de `opts.slug` e, como fallback, de `?project=` na URL — NUNCA de uma
    lista de projetos embutida no HTML (a lista do servidor chega vazia para alguns usuários);
  * sem slug, ou com slug fora de `SUPPORTED_SLUGS`, não monta nada e mostra uma mensagem
    clara no host (sem fetch, sem erro no console);
  * `mount` de novo para OUTRO slug reinicializa: derruba o painel anterior e zera
    CSRF/cache/branches do state;
  * chamadas de dados (slots/branches) só acontecem no `mount`;
  * polling: 5 s quando há slot `provisioning`, 20 s caso contrário; nada com aba oculta;
  * W1 (canônico) aparece como "Preview padrão (homologação) — artefato de deploy", com a
    proveniência do artefato (`sgrep_v2-deploy@cloudiff/preview`) e o commit carregado; NÃO é
    um checkout automático da `main` e não tem excluir/recriar;
  * todo card mostra branch, origem (`kind`/`sourceMode`) e o commit carregado (12 chars + copiar);
  * "Excluir" existe para TODO slot de branch, inclusive `provisioning`/`failed`/`degraded`/
    `expired` (em `provisioning` o texto é "Cancelar e excluir");
  * criar preview de branch que já tem slot ativo/provisioning REUTILIZA o slot existente
    (`reuseSlot=true` + `slot`), sem alocar número novo — a API também garante isso;
  * slot `provisioning` cujo último job de create falhou aparece como "preparação falhou"
    (com job/rc visíveis), nunca como "Carregando…" eterno; o backend reconcilia para `failed`;
  * "Excluir" NÃO usa `window.confirm`: abre uma **tela de acompanhamento** (diálogo embutido no
    painel) com confirmação no mesmo padrão e, depois do aceite, as etapas REAIS do runner
    (validar → containers → banco → imagem/arquivos → NPM → liberação → concluir), o job, a
    mensagem, o tempo decorrido e as saídas sucesso/erro/retry;
  * enquanto a exclusão roda, o card mostra "excluindo…" + job/etapa e um botão "Acompanhar";
    recarregar a página não perde o acompanhamento (o job vem de `preview/slots/list`);
  * o job da exclusão é seguido a cada 2,5 s; `Fechar` só fica habilitado em estado FINAL
    (concluído, falhou ou sem retorno do runner) e há timeouts explícitos — nunca "Carregando…";
  * criar/excluir/recriar dependem do backend (quota, kill switch `CLOUDIF_PREVIEW_SLOTS`);
  * visual 100% em variáveis de `lib/portal/design/tokens.css` (tema claro e escuro).

Detalhes de integração com o pós-processador do Portal (`_prod_ui_label_forms`): ele injeta
`aria-label="..."` dentro de `<select>/<input>/<textarea>` em QUALQUER lugar do documento,
inclusive dentro de `<script>`, o que quebra strings JS. Por isso o markup usa
`<x-select>`/`<x-input>` (nunca `<select`/`<input` no fonte) e o JS reconstrói as tags reais
antes do `innerHTML`. Não troque isso por tags reais.

Nada de segredo aqui: o painel nunca lê nem exibe senha de Basic Auth.
"""
from __future__ import annotations

import json

#: nome do objeto global exposto à página
API_GLOBAL = "CloudIFBranchPreviews"

#: projetos com preview de branch habilitado hoje (W2+). Novo projeto = incluir aqui e no backend.
SUPPORTED_SLUGS: tuple[str, ...] = ("sgrep-v2",)

SECTION = """
<div class='bpp-panel' id='cloudiff-branch-previews' data-bpp='branch-previews-v1'>
  <header class='bpp-head'>
    <div class='bpp-head-text'>
      <h3 class='bpp-h'>Previews de branch</h3>
      <p class='bpp-sub'>Previews <strong>W2+</strong> em URL e banco isolados, <strong>dev-only</strong>.
         O <strong>W1</strong> é o preview padrão de homologação e roda um <strong>artefato de
         deploy fixo</strong> (não acompanha a <code>main</code> automaticamente).</p>
    </div>
    <button type='button' class='bpp-btn' data-bpp-refresh>Atualizar</button>
  </header>
  <div class='bpp-msg' data-bpp-msg role='status' hidden></div>
  <div class='bpp-create'>
    <label class='bpp-field'>
      <span class='bpp-label'>Branch</span>
      <x-select data-bpp-branch-pick>
        <option value=''>Selecionar branch…</option>
      </x-select>
    </label>
    <label class='bpp-field bpp-grow'>
      <span class='bpp-label'>Ou digite a branch</span>
      <x-input type='text' data-bpp-branch list='bpp-branches' placeholder='ex.: 74-tutoriais'
               autocomplete='off' spellcheck='false'>
    </label>
    <label class='bpp-field'>
      <span class='bpp-label'>Labels (opcional)</span>
      <x-input type='text' data-bpp-labels placeholder='ex.: qa, hotfix' maxlength='120'
               autocomplete='off' spellcheck='false'>
    </label>
    <datalist id='bpp-branches'></datalist>
    <button type='button' class='bpp-btn bpp-btn-primary' data-bpp-create>Criar preview</button>
    <button type='button' class='bpp-btn' data-bpp-sync title='Sincroniza o espelho GitHub para o Forgejo e recarrega as branches'>Sincronizar GitHub</button>
  </div>
  <div class='bpp-quota' data-bpp-quota></div>
  <div class='bpp-list' data-bpp-list><p class='bpp-empty'>Carregando…</p></div>
  <p class='bpp-status' data-bpp-status aria-live='polite'></p>
</div>
"""

#: todo o CSS usa apenas variáveis de tokens.css (claro/escuro automáticos).
#: O painel é "conteúdo": sem moldura/fundo próprios, para encaixar no host da aba
#: (ex.: .publication-previews-host já fornece papel, borda e padding).
STYLE = """
.bpp-note{margin:var(--s3) 0 0;padding:var(--s3) var(--s4);border:1px dashed var(--rule);border-radius:var(--r-md);background:var(--surface);color:var(--ink-3);font-family:var(--body);font-size:.86rem;line-height:1.45}
.bpp-note.is-bad{color:var(--halt);border-color:var(--halt)}
#cloudiff-branch-previews{display:flex;flex-direction:column;gap:var(--s3);padding:0;border:0;background:transparent;color:var(--ink);font-family:var(--body);font-size:.9rem;line-height:1.45;text-align:left}
#cloudiff-branch-previews *{box-sizing:border-box}
/* o markup do diálogo é criado em JS e usa a propriedade `hidden`; sem !important as regras
   .bpp-scrim{display:flex}/.bpp-btn{display:inline-flex} (mesma especificidade, depois) venceriam */
#cloudiff-branch-previews [hidden]{display:none!important}
#cloudiff-branch-previews .bpp-head{display:flex;gap:var(--s3);align-items:flex-start;justify-content:space-between;flex-wrap:wrap}
#cloudiff-branch-previews .bpp-head-text{flex:1 1 320px;min-width:0}
#cloudiff-branch-previews .bpp-h{margin:0 0 var(--s1);font-family:var(--display);font-size:1rem;font-weight:700;color:var(--ink);letter-spacing:0}
#cloudiff-branch-previews .bpp-sub{margin:0;max-width:78ch;color:var(--ink-3);font-size:.8rem}
#cloudiff-branch-previews .bpp-msg{padding:var(--s2) var(--s3);border:1px solid var(--rule);border-radius:var(--r-sm);background:var(--iff-wash);color:var(--iff-dark);font-size:.84rem}
#cloudiff-branch-previews .bpp-msg.is-bad{border-color:var(--halt);background:var(--halt-wash);color:var(--halt)}
#cloudiff-branch-previews .bpp-create{display:flex;gap:var(--s3);align-items:flex-end;flex-wrap:wrap;padding:var(--s3);border:1px dashed var(--rule);border-radius:var(--r-md);background:var(--paper)}
#cloudiff-branch-previews .bpp-field{display:flex;flex-direction:column;gap:var(--s1);min-width:0}
#cloudiff-branch-previews .bpp-field.bpp-grow{flex:1 1 180px}
#cloudiff-branch-previews .bpp-label{font-size:.7rem;font-weight:700;letter-spacing:.05em;text-transform:uppercase;color:var(--ink-3)}
#cloudiff-branch-previews select,#cloudiff-branch-previews input{min-width:170px;max-width:100%;padding:6px 9px;border:1px solid var(--rule);border-radius:var(--r-sm);background:var(--surface);color:var(--ink);font-family:var(--body);font-size:.86rem}
#cloudiff-branch-previews select:focus-visible,#cloudiff-branch-previews input:focus-visible{outline:2px solid var(--focus);outline-offset:1px}
#cloudiff-branch-previews .bpp-quota{color:var(--ink-3);font-size:.78rem}
#cloudiff-branch-previews .bpp-labels{margin:.35rem 0 0;display:flex;flex-wrap:wrap;gap:6px}
#cloudiff-branch-previews .bpp-tag{font-family:var(--data);font-size:.72rem;padding:2px 8px;border-radius:999px;border:1px solid var(--rule);background:var(--paper);color:var(--ink-2)}
#cloudiff-branch-previews .bpp-list{display:flex;flex-direction:column;gap:var(--s2)}
#cloudiff-branch-previews .bpp-slot{display:grid;gap:var(--s1);padding:var(--s3);border:1px solid var(--rule-soft);border-radius:var(--r-md);background:var(--surface)}
#cloudiff-branch-previews .bpp-slot.is-canonical{border-color:var(--iff);background:var(--iff-wash)}
#cloudiff-branch-previews .bpp-slot.is-released{opacity:.7}
#cloudiff-branch-previews .bpp-released{font-size:.7rem;font-weight:700;letter-spacing:.05em;text-transform:uppercase;color:var(--ink-3);padding:2px 6px;border:1px solid var(--rule);border-radius:999px}
#cloudiff-branch-previews .bpp-slot-head{display:flex;gap:var(--s2);align-items:center;flex-wrap:wrap}
#cloudiff-branch-previews .bpp-slot-title{display:flex;flex-direction:column;min-width:0;flex:1 1 auto}
#cloudiff-branch-previews .bpp-slot-title strong{font-size:.92rem;color:var(--ink)}
#cloudiff-branch-previews .bpp-slot-title small{color:var(--ink-3);font-size:.74rem;font-family:var(--data)}
#cloudiff-branch-previews .bpp-code{font-family:var(--data);font-weight:700;font-size:.76rem;padding:2px 7px;border-radius:999px;background:var(--paper);color:var(--iff-dark);border:1px solid var(--rule)}
#cloudiff-branch-previews .bpp-pill{font-size:.68rem;font-weight:700;letter-spacing:.05em;text-transform:uppercase;padding:2px 8px;border-radius:999px}
#cloudiff-branch-previews .bpp-pill.is-online{background:var(--iff-wash);color:var(--iff-dark)}
#cloudiff-branch-previews .bpp-pill.is-provisioning{background:var(--drift-wash);color:var(--drift)}
#cloudiff-branch-previews .bpp-pill.is-degraded{background:var(--halt-wash);color:var(--halt)}
#cloudiff-branch-previews .bpp-pill.is-expired{background:var(--rule-soft);color:var(--ink-3)}
#cloudiff-branch-previews .bpp-url{margin:0;font-size:.8rem;word-break:break-all}
#cloudiff-branch-previews .bpp-url a{color:var(--iff-dark);text-decoration:underline;text-underline-offset:2px}
#cloudiff-branch-previews .bpp-prov{display:flex;flex-wrap:wrap;gap:var(--s2) var(--s3);align-items:center;margin:0;padding:var(--s2) var(--s3);border:1px solid var(--rule-soft);border-radius:var(--r-sm);background:var(--paper);color:var(--ink-3);font-size:.76rem;line-height:1.4}
#cloudiff-branch-previews .bpp-prov b{color:var(--ink);font-weight:700;font-family:var(--data)}
#cloudiff-branch-previews .bpp-prov .bpp-sha{font-family:var(--data);font-weight:700;font-size:.76rem;color:var(--iff-dark);background:var(--surface);border:1px solid var(--rule);border-radius:var(--r-sm);padding:1px 6px;letter-spacing:.02em}
#cloudiff-branch-previews .bpp-btn-mini{padding:2px 8px;font-size:.72rem;font-weight:600}
#cloudiff-branch-previews .bpp-warn{margin:0;padding:var(--s2) var(--s3);border:1px solid var(--drift);border-radius:var(--r-sm);background:var(--drift-wash);color:var(--ink-2);font-size:.78rem;line-height:1.45}
#cloudiff-branch-previews .bpp-warn strong{color:var(--drift);font-weight:700}
#cloudiff-branch-previews .bpp-warn code{font-family:var(--data);font-size:.74rem}
#cloudiff-branch-previews .bpp-meta{margin:0;color:var(--ink-3);font-size:.76rem}
#cloudiff-branch-previews .bpp-muted{color:var(--ink-3);font-style:italic}
#cloudiff-branch-previews .bpp-slot-actions{display:flex;gap:var(--s2);flex-wrap:wrap;margin-top:var(--s1)}
#cloudiff-branch-previews .bpp-btn{display:inline-flex;align-items:center;justify-content:center;gap:var(--s1);padding:5px 11px;border:1px solid var(--rule);border-radius:var(--r-sm);background:var(--surface);color:var(--ink-2);font-family:var(--body);font-size:.8rem;font-weight:600;line-height:1.2;cursor:pointer;text-decoration:none}
#cloudiff-branch-previews .bpp-btn:hover{border-color:var(--iff);background:var(--paper);color:var(--ink)}
#cloudiff-branch-previews .bpp-btn:focus-visible{outline:2px solid var(--focus);outline-offset:2px}
#cloudiff-branch-previews .bpp-btn:disabled{opacity:.55;cursor:not-allowed;background:var(--rule-soft);color:var(--ink-3);border-color:var(--rule)}
#cloudiff-branch-previews .bpp-btn-primary{border-color:var(--iff);background:var(--iff);color:var(--on-iff)}
#cloudiff-branch-previews .bpp-btn-primary:hover{border-color:var(--iff-dark);background:var(--iff-dark);color:var(--on-iff)}
#cloudiff-branch-previews .bpp-btn-danger{color:var(--halt);border-color:var(--halt)}
#cloudiff-branch-previews .bpp-btn-danger:hover{background:var(--halt-wash);color:var(--halt)}
#cloudiff-branch-previews .bpp-empty{margin:0;padding:var(--s3);color:var(--ink-3);font-size:.84rem}
#cloudiff-branch-previews .bpp-status{min-height:1.1em;margin:0;color:var(--ink-3);font-size:.76rem}
#cloudiff-branch-previews .bpp-pill.is-releasing{background:var(--drift-wash);color:var(--drift)}
#cloudiff-branch-previews .bpp-rel{display:flex;gap:var(--s2);align-items:center;flex-wrap:wrap;margin:0;padding:var(--s2) var(--s3);border:1px solid var(--drift);border-radius:var(--r-sm);background:var(--drift-wash);color:var(--ink-2);font-size:.78rem;line-height:1.45}
#cloudiff-branch-previews .bpp-rel.is-bad{border-color:var(--halt);background:var(--halt-wash);color:var(--ink-2)}
#cloudiff-branch-previews .bpp-rel.is-ok{border-color:var(--iff);background:var(--iff-wash);color:var(--ink-2)}
#cloudiff-branch-previews .bpp-rel b{font-family:var(--data);color:var(--ink)}
#cloudiff-branch-previews .bpp-rel-text{flex:1 1 220px;min-width:0;overflow-wrap:anywhere}
/* A tela de exclusão vive em <body> (#bpp-release-overlay): dentro do wizard de publicação do
   Portal (position:fixed + backdrop-filter) um filho fixed usa o wizard como containing block e
   o diálogo sairia do lugar quando a lista rolasse. z-index 1700 fica acima dos overlays do
   Portal (1300 tecnologia, 1400 cloudif-wizard, 1600 wizard de ambiente). */
#bpp-release-overlay{position:fixed;inset:0;z-index:1700;display:flex;align-items:center;justify-content:center;padding:var(--s4);background:var(--overlay);color:var(--ink);font-family:var(--body);font-size:.9rem;line-height:1.45;text-align:left}
#bpp-release-overlay *{box-sizing:border-box}
#bpp-release-overlay[hidden],#bpp-release-overlay [hidden]{display:none!important}
#bpp-release-overlay .bpp-code{font-family:var(--data);font-weight:700;font-size:.76rem;padding:2px 7px;border-radius:999px;background:var(--paper);color:var(--iff-dark);border:1px solid var(--rule)}
#bpp-release-overlay .bpp-btn{display:inline-flex;align-items:center;justify-content:center;gap:var(--s1);padding:5px 11px;border:1px solid var(--rule);border-radius:var(--r-sm);background:var(--surface);color:var(--ink-2);font-family:var(--body);font-size:.8rem;font-weight:600;line-height:1.2;cursor:pointer;text-decoration:none}
#bpp-release-overlay .bpp-btn:hover{border-color:var(--iff);background:var(--paper);color:var(--ink)}
#bpp-release-overlay .bpp-btn:focus-visible{outline:2px solid var(--focus);outline-offset:2px}
#bpp-release-overlay .bpp-btn:disabled{opacity:.55;cursor:not-allowed;background:var(--rule-soft);color:var(--ink-3);border-color:var(--rule)}
#bpp-release-overlay .bpp-btn-primary{border-color:var(--iff);background:var(--iff);color:var(--on-iff)}
#bpp-release-overlay .bpp-btn-primary:hover{border-color:var(--iff-dark);background:var(--iff-dark);color:var(--on-iff)}
#bpp-release-overlay .bpp-btn-danger{color:var(--halt);border-color:var(--halt)}
#bpp-release-overlay .bpp-btn-danger:hover{background:var(--halt-wash);color:var(--halt)}
#bpp-release-overlay .bpp-dlg{display:flex;flex-direction:column;gap:var(--s3);width:min(560px,100%);max-height:min(86vh,760px);padding:var(--s4);border:1px solid var(--rule);border-radius:var(--r-lg);background:var(--surface);color:var(--ink);box-shadow:var(--shadow);overflow:auto}
#bpp-release-overlay .bpp-dlg:focus{outline:none}
#bpp-release-overlay .bpp-dlg:focus-visible{outline:2px solid var(--focus);outline-offset:2px}
#bpp-release-overlay .bpp-dlg-head{display:flex;gap:var(--s2);align-items:flex-start}
#bpp-release-overlay .bpp-dlg-titles{flex:1 1 auto;min-width:0}
#bpp-release-overlay .bpp-dlg-title{margin:0;font-family:var(--display);font-size:1rem;font-weight:700;color:var(--ink)}
#bpp-release-overlay .bpp-dlg-sub{margin:2px 0 0;color:var(--ink-3);font-size:.78rem;line-height:1.45;overflow-wrap:anywhere}
#bpp-release-overlay .bpp-dlg-clock{font-family:var(--data);font-size:.92rem;font-weight:700;color:var(--iff-dark);white-space:nowrap}
#bpp-release-overlay .bpp-bar{height:6px;border-radius:999px;background:var(--rule-soft);overflow:hidden}
#bpp-release-overlay .bpp-bar-fill{display:block;height:100%;width:0;background:var(--iff);border-radius:999px;transition:width .25s ease}
#bpp-release-overlay .bpp-steps{list-style:none;margin:0;padding:0;display:flex;flex-direction:column;gap:2px}
#bpp-release-overlay .bpp-step{display:flex;gap:var(--s2);align-items:flex-start;padding:var(--s1) var(--s2);border-radius:var(--r-sm);color:var(--ink-3);font-size:.8rem;line-height:1.35}
#bpp-release-overlay .bpp-step[data-state='active']{background:var(--drift-wash);color:var(--ink)}
#bpp-release-overlay .bpp-step[data-state='done']{color:var(--ink-2)}
#bpp-release-overlay .bpp-step[data-state='failed']{background:var(--halt-wash);color:var(--halt)}
#bpp-release-overlay .bpp-step-mark{flex:0 0 18px;width:18px;height:18px;border:1px solid var(--rule);border-radius:999px;display:inline-flex;align-items:center;justify-content:center;background:var(--paper);color:var(--ink-3);font-family:var(--data);font-size:.66rem;font-weight:700}
#bpp-release-overlay .bpp-step[data-state='active'] .bpp-step-mark{border-color:var(--drift);background:var(--surface);color:var(--drift)}
#bpp-release-overlay .bpp-step[data-state='done'] .bpp-step-mark{border-color:var(--iff);background:var(--iff-wash);color:var(--iff-dark)}
#bpp-release-overlay .bpp-step[data-state='failed'] .bpp-step-mark{border-color:var(--halt);background:var(--surface);color:var(--halt)}
#bpp-release-overlay .bpp-step-text{flex:1 1 auto;min-width:0}
#bpp-release-overlay .bpp-step-text b{display:block;font-weight:600;color:inherit}
#bpp-release-overlay .bpp-step-text small{display:block;color:var(--ink-3);font-size:.72rem}
#bpp-release-overlay .bpp-step-time{font-family:var(--data);font-size:.7rem;color:var(--ink-3);white-space:nowrap}
#bpp-release-overlay .bpp-dlg-job{margin:0;padding:var(--s2) var(--s3);border:1px dashed var(--rule);border-radius:var(--r-sm);background:var(--paper);color:var(--ink-2);font-size:.78rem;line-height:1.45;overflow-wrap:anywhere}
#bpp-release-overlay .bpp-dlg-result{margin:0;padding:var(--s2) var(--s3);border:1px solid var(--iff);border-radius:var(--r-sm);background:var(--iff-wash);color:var(--iff-dark);font-size:.8rem;line-height:1.45}
#bpp-release-overlay .bpp-dlg-result.is-bad{border-color:var(--halt);background:var(--halt-wash);color:var(--halt)}
#bpp-release-overlay .bpp-dlg-result.is-warn{border-color:var(--drift);background:var(--drift-wash);color:var(--drift)}
#bpp-release-overlay .bpp-dlg-foot{display:flex;gap:var(--s2);justify-content:flex-end;flex-wrap:wrap}
@media (max-width:720px){
  #cloudiff-branch-previews .bpp-create{flex-direction:column;align-items:stretch}
  #cloudiff-branch-previews .bpp-field,#cloudiff-branch-previews select,#cloudiff-branch-previews input{width:100%;min-width:0}
  #cloudiff-branch-previews .bpp-slot-actions .bpp-btn{flex:1 1 auto}
  #bpp-release-overlay{padding:var(--s2)}
  #bpp-release-overlay .bpp-dlg{padding:var(--s3);max-height:92vh}
  #bpp-release-overlay .bpp-dlg-foot .bpp-btn{flex:1 1 auto}
}
"""

SCRIPT = """
<script>
(function () {
  'use strict';
  var NAME = 'CloudIFBranchPreviews';
  var REGISTRY = window[NAME] || (window[NAME] = {});
  if (REGISTRY.__bpp_loaded) { return; }
  REGISTRY.__bpp_loaded = true;

  var SUPPORTED = __SUPPORTED__;
  var TEMPLATE = __TEMPLATE__;
  var CSS = __CSS__;
  var PANEL_ID = 'cloudiff-branch-previews';
  var STYLE_ID = 'cloudiff-branch-previews-style';
  var POLL_PENDING_MS = 5000;
  var POLL_IDLE_MS = 20000;
  var POLL_JOB_MS = 2500;
  var JOB_APPEAR_MS = 20000;
  var QUEUE_STALL_MS = 120000;
  var RUN_STALL_MS = 240000;
  var RELEASE_HARD_MS = 900000;
  var PROBE_TIMEOUT_MS = 6000;
  var state = null;

  // Etapas REAIS do runner de exclusão (delete-preview.sh + forja-delete-runtime.sh) na ordem em
  // que acontecem. `slugs` são os `step` publicados em `publication_jobs`; o card e o diálogo
  // traduzem o job atual para esta lista, sem inventar etapa que o backend não executa.
  var RELEASE_STEPS = [
    { key: 'request', label: 'Solicitar exclusão', hint: 'pedido aceito pelo portal', slugs: [] },
    { key: 'runner', label: 'Runner assume o job', hint: 'fila, validação e backup da configuração',
      slugs: ['runtime', 'validando', 'backup'] },
    { key: 'containers', label: 'Parar containers (app e gateway)', hint: 'runtime do slot na Forja',
      slugs: ['containers'] },
    { key: 'banco', label: 'Backup e DROP do banco do slot', hint: 'pg_dump antes do drop; base do W1 intacta',
      slugs: ['banco'] },
    { key: 'arquivos', label: 'Remover imagem e arquivos', hint: 'imagem do slot (alias preservado) e diretórios',
      slugs: ['imagem', 'arquivos', 'concluido'] },
    { key: 'npm', label: 'Remover host do NPM', hint: 'proxy/gateway do host do slot', slugs: ['npm'] },
    { key: 'liberacao', label: 'Liberar o slot no Portal', hint: 'status expired + released_at',
      slugs: ['liberacao'] },
    { key: 'fim', label: 'Concluir', hint: 'slot liberado e URL desativada', slugs: ['released'] }
  ];

  // Rótulos que o runner usa em "falhou na etapa '<rótulo>'" -> índice da etapa acima.
  var RELEASE_FAIL_LABELS = {
    validando: 1, validacao: 1, validação: 1, backup: 1,
    containers: 2,
    banco: 3, 'banco do slot': 3,
    imagem: 4, arquivos: 4, concluido: 4, concluído: 4,
    npm: 5,
    liberacao: 6, liberação: 6
  };

  function esc(value) {
    return String(value === null || value === undefined ? '' : value).replace(/[&<>"']/g, function (c) {
      return { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;' }[c];
    });
  }

  function supported(slug) {
    return Boolean(String(slug || '').trim());
  }

  function parseLabels(raw) {
    var text = String(raw || '').trim().toLowerCase();
    if (!text) { return []; }
    var parts = text.split(/[,\\s]+/);
    var out = [];
    for (var i = 0; i < parts.length; i++) {
      var item = parts[i];
      if (!item) { continue; }
      if (!/^[a-z0-9][a-z0-9._-]{0,31}$/.test(item)) { return null; }
      if (out.indexOf(item) < 0) { out.push(item); }
    }
    if (out.length > 8) { return null; }
    return out;
  }

  function labelsHtml(slot) {
    var labels = (slot && slot.labels) || [];
    if (!labels.length) { return ''; }
    return '<p class="bpp-labels">' + labels.map(function (label) {
      return '<span class="bpp-tag">' + esc(label) + '</span>';
    }).join(' ') + '</p>';
  }

  function slugFrom(opts) {
    var raw = opts && (opts.slug || opts.project);
    if (raw) { return String(raw).trim().toLowerCase(); }
    try {
      return String(new URLSearchParams(window.location.search).get('project') || '').trim().toLowerCase();
    } catch (error) { return ''; }
  }

  function resolveHost(target) {
    if (!target) { return null; }
    if (typeof target === 'string') {
      try { return document.querySelector(target); } catch (error) { return null; }
    }
    if (target.nodeType === 1) { return target; }
    return null;
  }

  function errText(error) {
    if (!error) { return 'erro desconhecido'; }
    var text = error.message || String(error);
    if (error.status && !/HTTP/.test(text)) { text += ' (HTTP ' + error.status + ')'; }
    return text;
  }

  function ensureStyle() {
    if (document.getElementById(STYLE_ID)) { return; }
    var style = document.createElement('style');
    style.id = STYLE_ID;
    style.textContent = CSS;
    (document.head || document.documentElement).appendChild(style);
  }

  function say(s, text, bad) {
    var box = s.els && s.els.msg;
    if (!box) { return; }
    box.hidden = !text;
    box.textContent = text || '';
    box.className = 'bpp-msg' + (bad ? ' is-bad' : '');
  }

  function note(host, text, bad) {
    if (!host) { return; }
    ensureStyle();
    var box = host.querySelector('[data-bpp-note]');
    if (!box) {
      box = document.createElement('p');
      box.setAttribute('data-bpp-note', '1');
      host.appendChild(box);
    }
    box.className = 'bpp-note' + (bad ? ' is-bad' : '');
    box.textContent = text;
  }

  function clearNote(host) {
    var box = host && host.querySelector('[data-bpp-note]');
    if (box && box.parentNode) { box.parentNode.removeChild(box); }
  }

  function apiBase(s) {
    return '/cloudiff/portal/api/projects/' + encodeURIComponent(s.slug);
  }

  function ensureTokenFromReleaseFlow(s, signal) {
    return fetch(apiBase(s) + '/release-flow', {
      credentials: 'same-origin',
      headers: { 'Accept': 'application/json', 'Cache-Control': 'no-store' },
      signal: signal
    }).then(function (response) {
      return response && response.ok ? response.json() : {};
    }).then(function (data) {
      s.csrf = String((data && data.csrfToken) || '');
      return s.csrf;
    }).catch(function (error) {
      if (error && error.name === 'AbortError') { throw error; }
      return '';
    });
  }

  function ensureToken(s, signal) {
    if (s.csrf) { return Promise.resolve(s.csrf); }
    try {
      var fields = document.querySelectorAll('input[name="csrf_token"]');
      for (var i = 0; i < fields.length; i++) {
        if (fields[i] && fields[i].value) { s.csrf = String(fields[i].value); return Promise.resolve(s.csrf); }
      }
    } catch (_) { /* sem DOM acessível */ }
    // endpoint leve: funciona também no SPA, onde não há hidden de csrf na página
    return fetch('/cloudiff/portal/api/csrf', {
      credentials: 'same-origin',
      cache: 'no-store',
      headers: { 'Accept': 'application/json' },
      signal: signal
    }).then(function (response) {
      return response && response.ok ? response.json() : {};
    }).then(function (data) {
      var token = String((data && data.csrfToken) || '');
      if (token) { s.csrf = token; return token; }
      return ensureTokenFromReleaseFlow(s, signal);
    }).catch(function (error) {
      if (error && error.name === 'AbortError') { throw error; }
      return ensureTokenFromReleaseFlow(s, signal);
    });
  }

  function post(s, path, body, signal) {
    return ensureToken(s, signal).then(function (token) {
      return fetch(apiBase(s) + '/release-flow/' + path, {
        method: 'POST',
        credentials: 'same-origin',
        cache: 'no-store',
        headers: {
          'Accept': 'application/json',
          'Content-Type': 'application/json',
          'Cache-Control': 'no-store',
          'X-CSRF-Token': token
        },
        body: JSON.stringify(body || {}),
        signal: signal
      });
    }).then(function (response) {
      return response.json().catch(function () { return {}; }).then(function (data) {
        if (!response.ok || !data || data.ok !== true) {
          var raw = data && data.error;
          var message = (raw && (raw.message || raw.code)) || (typeof raw === 'string' ? raw : '') ||
            ('HTTP ' + response.status);
          var failure = new Error(message);
          failure.code = (raw && raw.code) || '';
          failure.status = response.status;
          throw failure;
        }
        return data;
      });
    });
  }

  function mutate(s, path, body) {
    return post(s, path, body, null).catch(function (error) {
      if (error && error.code === 'invalid_csrf') {
        s.csrf = '';
        return post(s, path, body, null);
      }
      throw error;
    });
  }

  function postList(s, signal) {
    return post(s, 'preview/slots/list', {}, signal).catch(function (error) {
      if (error && error.code === 'invalid_csrf') {
        s.csrf = '';
        return post(s, 'preview/slots/list', {}, null);
      }
      throw error;
    });
  }

  function jobFor(s, slot) {
    var jobs = (s.last && s.last.jobs) || [];
    for (var i = 0; i < jobs.length; i++) {
      if (Number(jobs[i].slot) === Number(slot)) { return jobs[i]; }
    }
    return null;
  }

  function createJobFor(s, slot) {
    var jobs = (s.last && s.last.jobs) || [];
    for (var i = 0; i < jobs.length; i++) {
      var job = jobs[i];
      if (Number(job.slot) !== Number(slot)) { continue; }
      var operation = String(job.operation || '');
      if (!operation || operation === 'preview_slot_create' || operation === 'preview_slot_materialize') {
        return job;
      }
    }
    return null;
  }

  function jobFailed(job) {
    return !!job && String(job.status || '') === 'failed';
  }

  function createJobFailed(s, slot) {
    var job = createJobFor(s, slot.slot);
    return jobFailed(job) ? job : null;
  }

  function describeJob(job) {
    if (!job) { return ''; }
    var label = job.status;
    if (job.status === 'queued') { label = 'na fila'; }
    else if (job.status === 'running') { label = 'materializando'; }
    else if (job.status === 'succeeded') { label = 'concluído'; }
    else if (job.status === 'failed') { label = 'falhou'; }
    var extra = job.message ? ' — ' + String(job.message).slice(0, 160) : '';
    return 'job #' + job.jobId + ': ' + label + extra;
  }

  // ---------------------------------------------------------------------
  // Exclusão: estado do slot e acompanhamento do job de release
  // ---------------------------------------------------------------------
  function slotRow(s, slot) {
    var slots = (s.last && s.last.slots) || [];
    for (var i = 0; i < slots.length; i++) {
      if (Number(slots[i].slot) === Number(slot)) { return slots[i]; }
    }
    return null;
  }

  function jobById(s, jobId) {
    if (!jobId) { return null; }
    var jobs = (s.last && s.last.jobs) || [];
    for (var i = 0; i < jobs.length; i++) {
      if (Number(jobs[i].jobId) === Number(jobId)) { return jobs[i]; }
    }
    return null;
  }

  //: job de EXCLUSÃO mais recente do slot (a API devolve os jobs em ordem decrescente de id).
  function releaseJobFor(s, slot) {
    var jobs = (s.last && s.last.jobs) || [];
    for (var i = 0; i < jobs.length; i++) {
      var job = jobs[i];
      if (Number(job.slot) !== Number(slot)) { continue; }
      if (String(job.operation || '') !== 'preview_slot_release') { continue; }
      return job;
    }
    return null;
  }

  function releaseStateFor(s, slot) {
    var row = slotRow(s, slot) || {};
    var status = String(row.status || '');
    var job = releaseJobFor(s, slot);
    var result = { job: job, state: 'idle', status: status, row: row };
    if (!job) { return result; }
    if (job.status === 'queued' || job.status === 'running') { result.state = 'releasing'; }
    else if (job.status === 'failed' || job.status === 'orphaned') { result.state = 'failed'; }
    else if (job.status === 'succeeded' &&
             (status === 'expired' || status === 'disabled' || status === 'failed')) {
      result.state = 'done';
    }
    return result;
  }

  function indexForStep(step) {
    var slug = String(step || '');
    if (!slug) { return -1; }
    for (var i = RELEASE_STEPS.length - 1; i >= 0; i--) {
      var slugs = RELEASE_STEPS[i].slugs || [];
      for (var j = 0; j < slugs.length; j++) {
        if (slugs[j] === slug) { return i; }
      }
    }
    return -1;
  }

  function releaseStepLabel(job) {
    if (!job) { return ''; }
    var index = indexForStep(job.step);
    return index >= 0 ? RELEASE_STEPS[index].label : String(job.step || '');
  }

  function isoMs(value) {
    var ms = Date.parse(String(value || ''));
    return isFinite(ms) ? ms : 0;
  }

  function secsText(ms) {
    var total = Math.max(0, Math.round(Number(ms || 0) / 1000));
    if (total < 60) { return total + 's'; }
    if (total < 3600) { return Math.floor(total / 60) + 'min' + String(total % 60).padStart(2, '0') + 's'; }
    return Math.floor(total / 3600) + 'h' + String(Math.floor((total % 3600) / 60)).padStart(2, '0') + 'min';
  }

  function clockText(ms) {
    var total = Math.max(0, Math.round(Number(ms || 0) / 1000));
    var sec = total % 60;
    var min = Math.floor(total / 60) % 60;
    var hour = Math.floor(total / 3600);
    var text = String(min).padStart(2, '0') + ':' + String(sec).padStart(2, '0');
    return hour > 0 ? String(hour).padStart(2, '0') + ':' + text : text;
  }

  function stepStart(sess, index) {
    if (!sess || !sess.stepTimes) { return sess ? sess.startedAt : 0; }
    var key = RELEASE_STEPS[index] && RELEASE_STEPS[index].key;
    var value = key ? sess.stepTimes[key] : 0;
    return value || sess.startedAt;
  }

  function markStepTimes(sess) {
    if (!sess || !sess.stepTimes) { return; }
    var key = RELEASE_STEPS[sess.stepIndex] && RELEASE_STEPS[sess.stepIndex].key;
    if (key && !sess.stepTimes[key]) { sess.stepTimes[key] = Date.now(); }
  }

  function pill(status) {
    var cls = 'is-expired';
    var label = status || 'desconhecido';
    if (status === 'online') { cls = 'is-online'; label = 'no ar'; }
    else if (status === 'provisioning') { cls = 'is-provisioning'; label = 'preparando'; }
    else if (status === 'degraded') { cls = 'is-degraded'; label = 'degradado'; }
    else if (status === 'failed') { cls = 'is-degraded'; label = 'falhou'; }
    else if (status === 'expired') { label = 'liberado'; }
    else if (status === 'disabled') { label = 'desativado'; }
    return '<span class="bpp-pill ' + cls + '">' + esc(label) + '</span>';
  }

  function shortCommit(slot) {
    return String(slot.commit || String(slot.fullCommit || '').slice(0, 12) || '');
  }

  function fullCommit(slot) {
    return String(slot.fullCommit || slot.commit || '');
  }

  function repoShort(repo) {
    var text = String(repo || '').replace(/\\/+$/, '');
    var parts = text.split('/');
    return parts.length ? parts[parts.length - 1] : text;
  }

  function originOf(slot) {
    var repo = repoShort(slot.sourceRepo || (slot.canonical ? 'cloudif-sgrep-v2/sgrep_v2-deploy' : ''));
    var ref = String(slot.branch || (slot.canonical ? 'cloudiff/preview' : ''));
    if (!repo && !ref) { return '—'; }
    return repo ? repo + (ref ? '@' + ref : '') : ref;
  }

  function provenanceHtml(slot, canonical) {
    var full = fullCommit(slot);
    var short = shortCommit(slot) || '—';
    var repoFull = String(slot.sourceRepo || (canonical ? 'cloudif-sgrep-v2/sgrep_v2-deploy' : ''));
    var branch = String(slot.branch || (canonical ? 'cloudiff/preview' : ''));
    return '<p class="bpp-prov">' +
      '<span>origem <b title="' + esc(repoFull || originOf(slot)) + '">' + esc(originOf(slot)) + '</b></span>' +
      '<span>branch <b>' + esc(branch || '—') + '</b></span>' +
      '<span>commit carregado <code class="bpp-sha" title="' + esc(full || short) + '">' +
        esc(short) + '</code>' +
        (full ? '<button type="button" class="bpp-btn bpp-btn-mini" data-bpp-copy-commit="' +
          esc(full) + '">Copiar commit</button>' : '') +
      '</span>' +
      '<span>kind <b>' + esc(slot.kind || (canonical ? 'canonical' : 'branch')) + '</b></span>' +
      '<span>sourceMode <b>' + esc(slot.sourceMode || (canonical ? 'artifact-linked' : 'source-linked')) + '</b></span>' +
      '</p>';
  }

  function slotCard(s, slot) {
    var canonical = !!slot.canonical;
    var terminal = slot.status === 'expired' || slot.status === 'failed' || slot.status === 'disabled';
    var provisioning = slot.status === 'provisioning';
    var failedJob = canonical ? null : createJobFailed(s, slot);
    var rel = canonical ? { state: 'idle', job: null, status: slot.status }
      : releaseStateFor(s, slot.slot);
    var cls = 'bpp-slot' + (canonical ? ' is-canonical' : '') +
      (slot.status === 'expired' || slot.status === 'disabled' ? ' is-released' : '') +
      (rel.state === 'releasing' ? ' is-releasing' : '');
    var title = canonical ? 'Preview padrão (homologação) — artefato de deploy' : esc(slot.branch || '—');
    var meta = [];
    if (canonical) {
      meta.push('W1 · H e P leem apenas este preview · não é criado nem excluído por aqui');
    } else {
      if (slot.expiresInHours !== null && slot.expiresInHours !== undefined) {
        meta.push('expira em ' + esc(slot.expiresInHours) + ' h');
      } else if (slot.expiresInDays !== null && slot.expiresInDays !== undefined) {
        meta.push('expira em ' + esc(slot.expiresInDays) + ' d');
      }
      if (slot.hardExpiresInHours !== null && slot.hardExpiresInHours !== undefined) {
        meta.push('limite ' + esc(slot.hardExpiresInHours) + ' h');
      } else if (slot.hardExpiresInDays !== null && slot.hardExpiresInDays !== undefined) {
        meta.push('limite ' + esc(slot.hardExpiresInDays) + ' d');
      }
      if (slot.owner) { meta.push('dono ' + esc(slot.owner)); }
    }
    var jobLine = '';
    if (!canonical && !failedJob &&
        (slot.status === 'provisioning' || slot.status === 'degraded')) {
      jobLine = describeJob(jobFor(s, slot.slot));
    }
    var warn = '';
    if (canonical) {
      warn = '<p class="bpp-warn">Este preview é o <strong>artefato publicado</strong> (deploy fixo), ' +
        'não um checkout automático da <code>main</code>. Para validar código novo da main, use o ' +
        'fluxo de publicação (Homologação/Produção).</p>';
    } else if (failedJob && (provisioning || slot.status === 'failed')) {
      warn = '<p class="bpp-warn"><strong>' + (provisioning ? 'Preparação falhou.' : 'Última preparação falhou.') +
        '</strong> ' + esc(describeJob(failedJob)) +
        (provisioning
          ? '. O slot segue reservado; use <strong>Cancelar e excluir</strong> para liberar a quota.'
          : '. Use <strong>Recriar (mesma URL)</strong> para tentar de novo.') + '</p>';
    }
    var actions = '';
    if (!canonical) {
      if (slot.status === 'expired' || slot.status === 'disabled') {
        actions += '<span class="bpp-released">liberado</span>';
      } else if (rel.state !== 'releasing') {
        actions += '<button type="button" class="bpp-btn bpp-btn-danger" data-bpp-release="' +
          esc(slot.slot) + '">' + (provisioning ? 'Cancelar e excluir' : 'Excluir') + '</button>';
      }
      if (rel.state === 'releasing' || rel.state === 'failed' || rel.state === 'done') {
        actions += '<button type="button" class="bpp-btn" data-bpp-rel-track="' + esc(slot.slot) +
          '">' + (rel.state === 'releasing' ? 'Acompanhar' : 'Ver exclusão') + '</button>';
      }
      if (terminal) {
        var recreateLabel = slot.status === 'expired' ? 'Reativar (novo ciclo 4 h)' : 'Recriar (mesma URL)';
        actions += '<button type="button" class="bpp-btn" data-bpp-recreate="' + esc(slot.slot) +
          '" data-branch="' + esc(slot.branch) + '">' + recreateLabel + '</button>';
      }
      actions += '<button type="button" class="bpp-btn" data-bpp-reuse="' + esc(slot.branch) +
        '">Usar esta branch</button>';
    }
    if (slot.url) {
      actions += '<a class="bpp-btn bpp-open" href="' + esc(slot.url) +
        '" target="_blank" rel="noopener">Abrir</a>';
      actions += '<button type="button" class="bpp-btn" data-bpp-copy="' + esc(slot.url) +
        '">Copiar URL</button>';
    }
    var url = slot.url
      ? '<a href="' + esc(slot.url) + '" target="_blank" rel="noopener">' + esc(slot.url) + '</a>'
      : '<span class="bpp-muted">sem URL</span>';
    var relNote = '';
    if (rel.state === 'releasing') {
      relNote = '<p class="bpp-rel" data-bpp-rel-note role="status"><span class="bpp-rel-text">' +
        '<b>Excluindo…</b> job #' + esc(rel.job.jobId) +
        ' · etapa ' + esc(releaseStepLabel(rel.job) || 'aguardando') +
        (rel.job.message ? ' · ' + esc(String(rel.job.message).slice(0, 150)) : '') +
        '</span></p>';
    } else if (rel.state === 'failed') {
      relNote = '<p class="bpp-rel is-bad" data-bpp-rel-note><span class="bpp-rel-text">' +
        '<b>A exclusão falhou</b> (job #' + esc(rel.job.jobId) + '): ' +
        esc(String(rel.job.message || 'sem motivo informado').slice(0, 200)) +
        '. Use <b>Excluir</b> para tentar de novo.</span></p>';
    } else if (rel.state === 'done') {
      relNote = '<p class="bpp-rel is-ok" data-bpp-rel-note><span class="bpp-rel-text">' +
        '<b>Excluído pelo runner</b> (job #' + esc(rel.job.jobId) + ' · ' +
        esc(String(rel.job.message || 'concluído')) + '). O slot está liberado e a URL foi desativada' +
        '; use <b>Recriar (mesma URL)</b> se precisar dela de novo.</span></p>';
    }
    return '<article class="' + cls + '" data-slot="' + esc(slot.slot) + '">' +
      '<div class="bpp-slot-head">' +
        '<span class="bpp-code">' + esc(slot.stageCode || ('W' + slot.slot)) + '</span>' +
        '<div class="bpp-slot-title"><strong>' + title + '</strong></div>' +
        (rel.state === 'releasing'
          ? '<span class="bpp-pill is-releasing">excluindo…</span>'
          : pill(slot.status)) +
      '</div>' +
      provenanceHtml(slot, canonical) +
      warn +
      relNote +
      '<p class="bpp-url">' + url + '</p>' +
      labelsHtml(slot) +
      '<p class="bpp-meta">' + meta.join(' · ') + (jobLine ? ' · ' + esc(jobLine) : '') + '</p>' +
      (actions ? '<div class="bpp-slot-actions">' + actions + '</div>' : '') +
      '</article>';
  }

  function render(s) {
    var last = s.last;
    if (!last || !s.els || !s.els.list) { return; }
    var slots = (last.slots || []).slice();
    var hiddenReleased = 0;
    slots = slots.filter(function (slot) {
      var keep = slot.canonical || (slot.status !== 'expired' && slot.status !== 'disabled');
      if (!keep) { hiddenReleased++; }
      return keep;
    });
    if (!slots.length) {
      s.els.list.innerHTML = '<p class="bpp-empty">Nenhum preview de branch registrado.' +
        ' O W1 segue como preview de homologação (artefato de deploy).</p>';
    } else {
      slots.sort(function (a, b) { return (Number(a.slot) || 0) - (Number(b.slot) || 0); });
      s.els.list.innerHTML = slots.map(function (slot) { return slotCard(s, slot); }).join('') +
        (hiddenReleased ? '<p class="bpp-muted">' + hiddenReleased + ' slot(s) liberado(s) oculto(s).</p>' : '');
    }
    var usage = last.usage || {};
    var limits = last.limits || {};
    var access = last.access || {};
    var readOnly = access.canWrite === false;
    function used(value) {
      if (value && typeof value === 'object') { return Number(value.used || 0); }
      return Number(value || 0);
    }
    var text = 'Slots de branch em uso: projeto ' + used(usage.project) + '/' + (limits.perProject || '?') +
      ' · parque ' + used(usage.global) + '/' + (limits.global || '?');
    var ttlSeconds = Number((last.policy && last.policy.branchTtlSeconds) || limits.branchTtlSeconds || 0);
    if (ttlSeconds > 0) { text += ' · TTL ' + (Math.round(ttlSeconds / 360) / 10) + ' h'; }
    if (readOnly) { text += ' · somente leitura (sem permissão de escrita)'; }
    if (last.disabled) { text += ' · criação DESLIGADA (CLOUDIF_PREVIEW_SLOTS)'; }
    if (s.els.quota) { s.els.quota.textContent = text; }
    if (s.els.createBtn) { s.els.createBtn.disabled = !!last.disabled || s.busy || readOnly; }
    if (s.els.branch) { s.els.branch.disabled = readOnly; }
    if (s.els.pick) { s.els.pick.disabled = readOnly; }
    if (s.els.labels) { s.els.labels.disabled = readOnly; }
    var pending = slots.some(function (slot) {
      return slot.status === 'provisioning' && !createJobFailed(s, slot);
    });
    var stuck = slots.some(function (slot) {
      return slot.status === 'provisioning' && !!createJobFailed(s, slot);
    });
    if (s.els.status) {
      s.els.status.textContent = stuck
        ? 'Um preview em preparação falhou (job com erro); use Cancelar e excluir para liberar o slot.'
        : (pending
          ? 'Há preview em preparação; atualização automática a cada 5 s.'
          : (last.disabled ? 'Criação desligada por configuração.' : ''));
    }
    syncCreateLabel(s);
    schedule(s, pending);
  }

  function schedule(s, pending) {
    if (!s || state !== s) { return; }
    if (s.timer) { window.clearTimeout(s.timer); s.timer = 0; }
    if (document.visibilityState === 'hidden') { return; }
    var delay = pending ? POLL_PENDING_MS : POLL_IDLE_MS;
    s.timer = window.setTimeout(function () {
      s.timer = 0;
      if (state === s) { refresh(s, true); }
    }, delay);
  }

  function refresh(s, silent) {
    if (!s || state !== s) { return Promise.resolve(null); }
    if (s.busyList) { return Promise.resolve(null); }
    if (!silent) { say(s, 'Carregando previews…'); }
    s.busyList = true;
    var controller = typeof AbortController === 'function' ? new AbortController() : null;
    s.abort = controller;
    return postList(s, controller ? controller.signal : null).then(function (data) {
      if (state !== s) { return null; }
      s.busyList = false;
      s.abort = null;
      s.last = data;
      if (!silent) { say(s, ''); }
      render(s);
      if (!s.branchesLoaded) { loadBranches(s); }
      return data;
    }).catch(function (error) {
      if (state !== s) { return null; }
      s.busyList = false;
      s.abort = null;
      if (error && error.name === 'AbortError') { return null; }
      if (s.els && s.els.list) {
        s.els.list.innerHTML = '<p class="bpp-empty">Não foi possível carregar os previews deste projeto.</p>';
      }
      say(s, 'Não foi possível carregar os previews: ' + errText(error), true);
      if (s.els && s.els.status) { s.els.status.textContent = 'Nova tentativa automática em 20 s.'; }
      schedule(s, false);
      return null;
    });
  }

  function loadBranches(s) {
    s.branchesLoaded = true;
    mutate(s, 'preview/branches', {}).then(function (data) {
      if (state !== s) { return; }
      var items = (data && data.branches) || [];
      var names = [];
      for (var i = 0; i < items.length; i++) {
        var item = items[i];
        var name = typeof item === 'string' ? item : (item && item.name);
        if (name) { names.push(String(name)); }
      }
      names.sort();
      if (s.els.datalist) {
        s.els.datalist.innerHTML = names.map(function (n) {
          return '<option value="' + esc(n) + '"></option>';
        }).join('');
      }
      if (s.els.pick) {
        s.els.pick.innerHTML = '<option value="">Selecionar branch…</option>' + names.map(function (n) {
          return '<option value="' + esc(n) + '">' + esc(n) + '</option>';
        }).join('');
      }
      if (data && data.warning) { say(s, data.warning, false); }
    }).catch(function (error) {
      if (state === s && error && error.name !== 'AbortError') {
        s.branchesLoaded = false;
      }
    });
  }

  function syncMirror(s) {
    if (!s || s.busy) { return; }
    var btn = s.els && s.els.syncBtn;
    if (btn) { btn.disabled = true; }
    say(s, 'Sincronizando GitHub → Forgejo…', false);
    mutate(s, 'preview/sync', {}).then(function (data) {
      if (state !== s) { return; }
      var ok = data && data.ok;
    var details = [];
    if (data && typeof data.total === 'number') { details.push(data.total + ' branches'); }
    if (data && data.added && data.added.length) { details.push('+' + data.added.length); }
    if (data && data.updated && data.updated.length) { details.push('~' + data.updated.length); }
    if (data && data.removed && data.removed.length) { details.push('-' + data.removed.length); }
    var message = details.length ? ('Espelho sincronizado: ' + details.join(' · ') + '. Recarregando…') : 'Espelho sincronizado, sem mudanças. Recarregando…';
    say(s, ok ? message : 'O Forgejo não confirmou a sincronização.', !ok);
      s.branchesLoaded = false;
      loadBranches(s);
    }).catch(function (error) {
      if (state === s && error && error.name !== 'AbortError') {
        say(s, 'Não foi possível disparar a sincronização agora.', true);
      }
    }).then(function () {
      if (btn) { btn.disabled = false; }
    });
  }

  function setBusy(s, busy) {
    s.busy = busy;
    if (s.els && s.els.createBtn) {
      var readOnly = !!(s.last && s.last.access && s.last.access.canWrite === false);
      s.els.createBtn.disabled = busy || readOnly || !!(s.last && s.last.disabled);
    }
    if (s.els && s.els.refreshBtn) { s.els.refreshBtn.disabled = busy; }
  }

  function guardBranch(s, name) {
    var branch = String(name || '').trim();
    if (!branch) { say(s, 'Informe a branch do preview.', true); return ''; }
    var reserved = ['main', 'master', 'head', 'cloudiff/preview'];
    if (reserved.indexOf(branch.toLowerCase()) >= 0) {
      say(s, '"' + branch + '" é branch reservada: o W1 continua sendo o preview de homologação.' +
        ' Use uma branch de trabalho.', true);
      return '';
    }
    return branch;
  }

  function selectedBranch(s) {
    var typed = s.els && s.els.branch && s.els.branch.value;
    var picked = s.els && s.els.pick && s.els.pick.value;
    return String(typed || picked || '').trim();
  }

  function activeSlotFor(s, branch) {
    var name = String(branch || '').trim();
    if (!name) { return null; }
    var slots = (s.last && s.last.slots) || [];
    for (var i = 0; i < slots.length; i++) {
      var slot = slots[i];
      if (slot.canonical) { continue; }
      if (String(slot.branch || '') !== name) { continue; }
      if (slot.status === 'online' || slot.status === 'provisioning' || slot.status === 'degraded') {
        return slot;
      }
    }
    return null;
  }

  function syncCreateLabel(s) {
    if (!s || !s.els || !s.els.createBtn) { return; }
    var branch = selectedBranch(s);
    var existing = branch ? activeSlotFor(s, branch) : null;
    s.els.createBtn.textContent = existing
      ? 'Reutilizar ' + (existing.stageCode || ('W' + existing.slot)) + ' (mesma URL)'
      : 'Criar preview';
  }

  function create(s, branchName, options) {
    if (!s || state !== s) { return; }
    var access = (s.last && s.last.access) || {};
    if (access.canWrite === false) {
      say(s, 'Criar preview exige permissão de escrita no projeto.', true);
      return;
    }
    var branch = guardBranch(s, branchName);
    if (!branch || s.busy) { return; }
    var opts = options || {};
    var labels = parseLabels(s.els && s.els.labels ? s.els.labels.value : '');
    if (labels === null) {
      say(s, 'Labels inválidos: use até 8 etiquetas em minúsculas, com [a-z0-9._-] e até 32 caracteres (ex.: qa, hotfix).', true);
      return;
    }
    var existing = activeSlotFor(s, branch);
    var payload = { branch: branch, reuseSlot: true };
    if (opts.slot) { payload.slot = Number(opts.slot); }
    else if (existing) { payload.slot = Number(existing.slot); }
    if (labels.length) { payload.labels = labels; }
    setBusy(s, true);
    say(s, 'Enfileirando o preview de ' + branch + '…');
    mutate(s, 'preview/slots', payload).then(function (data) {
      if (state !== s) { return; }
      setBusy(s, false);
      var stage = data.stageCode || ('W' + data.slot);
      var url = String(data.url || '');
      var commit = String(data.commit || '').slice(0, 12);
      var feedback = (url ? ' · URL ' + url : '') + (commit ? ' · commit ' + commit : '');
      if (data.alreadyActive) {
        say(s, 'A branch ' + branch + ' já tem o ' + stage + ' (' + (data.status || 'ativo') +
          '); reutilizei a mesma URL' + feedback + ' — nenhum slot novo foi criado.');
      } else if (data.reused) {
        var verb = data.reactivated ? 'reativado (novo ciclo de ' +
          Math.round((data.ttlSeconds || 14400) / 3600) + ' h)' : 'reaberto';
        say(s, 'Preview ' + stage + ' ' + verb + ' para ' + branch + feedback +
          ' · Job #' + (data.jobId || '?') + ' na fila; o runner assume em até 1 min.');
      } else {
        say(s, 'Preview ' + stage + ' reservado para ' + branch + feedback +
          ' · Job #' + (data.jobId || '?') + ' na fila; o runner assume em até 1 min.');
      }
      if (s.els.branch) { s.els.branch.value = branch; }
      refresh(s, true);
    }).catch(function (error) {
      if (state !== s) { return; }
      setBusy(s, false);
      say(s, 'Não foi possível criar o preview: ' + errText(error), true);
    });
  }

  // ---------------------------------------------------------------------
  // Tela de acompanhamento da exclusão (confirmação embutida + etapas)
  // ---------------------------------------------------------------------
  function ensureDialog(s) {
    if (s.dlg && s.dlg.root && s.dlg.root.parentNode) { return s.dlg; }
    var holder = document.createElement('div');
    holder.innerHTML = '<div class="bpp-scrim" id="bpp-release-overlay" data-bpp-scrim hidden>' +
      '<div class="bpp-dlg" role="dialog" aria-modal="true" tabindex="-1" ' +
        'aria-labelledby="bpp-dlg-title" aria-describedby="bpp-dlg-desc">' +
        '<div class="bpp-dlg-head">' +
          '<span class="bpp-code" data-bpp-dlg-code>W?</span>' +
          '<div class="bpp-dlg-titles">' +
            '<h4 class="bpp-dlg-title" id="bpp-dlg-title" data-bpp-dlg-title>Excluir preview</h4>' +
            '<p class="bpp-dlg-sub" id="bpp-dlg-desc" data-bpp-dlg-desc></p>' +
          '</div>' +
          '<span class="bpp-dlg-clock" data-bpp-dlg-clock aria-hidden="true">00:00</span>' +
        '</div>' +
        '<div class="bpp-bar" data-bpp-dlg-bar role="progressbar" aria-valuemin="0" ' +
          'aria-valuemax="100" aria-valuenow="0" aria-label="Progresso da exclusão">' +
          '<span class="bpp-bar-fill" data-bpp-dlg-fill></span>' +
        '</div>' +
        '<ol class="bpp-steps" data-bpp-dlg-steps></ol>' +
        '<p class="bpp-dlg-job" data-bpp-dlg-job role="status" aria-live="polite"></p>' +
        '<p class="bpp-dlg-result" data-bpp-dlg-result role="alert" hidden></p>' +
        '<div class="bpp-dlg-foot">' +
          '<button type="button" class="bpp-btn" data-bpp-rel-cancel>Cancelar</button>' +
          '<button type="button" class="bpp-btn bpp-btn-danger" data-bpp-rel-confirm>' +
            'Excluir definitivamente</button>' +
          '<button type="button" class="bpp-btn" data-bpp-rel-retry hidden>Tentar novamente</button>' +
          '<button type="button" class="bpp-btn bpp-btn-primary" data-bpp-rel-close disabled>' +
            'Fechar</button>' +
        '</div>' +
      '</div></div>';
    var overlay = holder.children && holder.children[0];
    if (!overlay) { return null; }
    // em <body>: fora do stacking/containing block do wizard de publicação do Portal
    var mountPoint = document.body || document.documentElement;
    mountPoint.appendChild(overlay);
    s.dlg = {
      root: overlay,
      box: overlay.querySelector('.bpp-dlg'),
      code: overlay.querySelector('[data-bpp-dlg-code]'),
      title: overlay.querySelector('[data-bpp-dlg-title]'),
      desc: overlay.querySelector('[data-bpp-dlg-desc]'),
      clock: overlay.querySelector('[data-bpp-dlg-clock]'),
      bar: overlay.querySelector('[data-bpp-dlg-bar]'),
      fill: overlay.querySelector('[data-bpp-dlg-fill]'),
      steps: overlay.querySelector('[data-bpp-dlg-steps]'),
      job: overlay.querySelector('[data-bpp-dlg-job]'),
      result: overlay.querySelector('[data-bpp-dlg-result]'),
      cancel: overlay.querySelector('[data-bpp-rel-cancel]'),
      confirm: overlay.querySelector('[data-bpp-rel-confirm]'),
      retry: overlay.querySelector('[data-bpp-rel-retry]'),
      close: overlay.querySelector('[data-bpp-rel-close]')
    };
    bindDialog(s);
    return s.dlg;
  }

  function dialogFocusables(overlay) {
    var nodes = overlay.querySelectorAll('button');
    var out = [];
    for (var i = 0; i < nodes.length; i++) {
      if (nodes[i].hidden || nodes[i].disabled) { continue; }
      out.push(nodes[i]);
    }
    return out;
  }

  function focusDialog(s) {
    var box = s && s.dlg && s.dlg.box;
    if (box && typeof box.focus === 'function') {
      try { box.focus(); } catch (error) { /* foco indisponível */ }
    }
  }

  function bindDialog(s) {
    if (s.overlayBound || !s.dlg) { return; }
    s.overlayBound = true;
    s.dlg.root.addEventListener('click', function (event) {
      if (state !== s || !s.rel) { return; }
      var target = event && event.target;
      var button = target && target.closest ? target.closest('button') : null;
      if (button) {
        if (button.hasAttribute('data-bpp-rel-cancel')) { closeRelease(s); return; }
        if (button.hasAttribute('data-bpp-rel-confirm')) { startRelease(s); return; }
        if (button.hasAttribute('data-bpp-rel-retry')) { startRelease(s); return; }
        if (button.hasAttribute('data-bpp-rel-close')) { closeRelease(s); }
        return;
      }
      if (target === s.dlg.root) { closeRelease(s); }
    });
    s.onDialogKey = function (event) {
      if (state !== s || !s.rel || !s.dlg || s.dlg.root.hidden) { return; }
      var key = event && event.key;
      var sess = s.rel;
      var terminal = sess.phase === 'done' || sess.phase === 'failed' ||
        sess.phase === 'timeout' || sess.phase === 'confirm';
      if (key === 'Escape') {
        if (!terminal) { return; }
        if (event.preventDefault) { event.preventDefault(); }
        closeRelease(s);
        return;
      }
      if (key !== 'Tab') { return; }
      var items = dialogFocusables(s.dlg.root);
      if (!items.length) { return; }
      var active = document.activeElement;
      var index = items.indexOf(active);
      var next = event.shiftKey ? (index <= 0 ? items.length - 1 : index - 1)
        : (index >= items.length - 1 ? 0 : index + 1);
      if (event.preventDefault) { event.preventDefault(); }
      if (items[next] && typeof items[next].focus === 'function') {
        try { items[next].focus(); } catch (error) { /* foco indisponível */ }
      }
    };
    if (typeof document.addEventListener === 'function') {
      document.addEventListener('keydown', s.onDialogKey);
    }
  }

  function openRelease(s, slot, options) {
    if (!s || state !== s) { return; }
    if (s.rel && Number(s.rel.slot) === Number(slot) &&
        (s.rel.phase === 'requesting' || s.rel.phase === 'tracking')) {
      focusDialog(s);
      return;
    }
    var opts = options || {};
    var row = slotRow(s, slot) || {};
    if (!ensureDialog(s)) { return; }
    if (s.rel) {
      // outra sessão (confirm de outro slot): descarta os timers antes de trocar o estado
      if (s.rel.timer) { window.clearTimeout(s.rel.timer); s.rel.timer = 0; }
      if (s.rel.clock) { window.clearTimeout(s.rel.clock); s.rel.clock = 0; }
    }
    var job = opts.job || releaseJobFor(s, slot);
    var active = !!job && (job.status === 'queued' || job.status === 'running');
    var sess = {
      slot: Number(slot),
      code: String(row.stageCode || ('W' + slot)),
      branch: String(row.branch || ''),
      url: String(row.url || ''),
      slotStatus: String(row.status || ''),
      provisioning: String(row.status || '') === 'provisioning',
      phase: 'confirm',
      jobId: 0,
      jobStatus: '',
      jobStep: '',
      hasJob: false,
      stepIndex: 0,
      failedIndex: -1,
      stepTimes: {},
      message: '',
      error: '',
      probe: '',
      probed: false,
      startedAt: 0,
      requestedAt: 0,
      lastChangeAt: 0,
      polling: false,
      timer: 0,
      clock: 0
    };
    if (opts.track || active) {
      sess.phase = 'tracking';
      if (job) {
        sess.jobId = Number(job.jobId) || 0;
        sess.hasJob = true;
        sess.jobStatus = String(job.status || '');
        sess.jobStep = String(job.step || '');
        sess.message = String(job.message || '');
        sess.startedAt = isoMs(job.createdAt) || Date.now();
        sess.requestedAt = isoMs(job.createdAt) || Date.now();
        sess.lastChangeAt = Date.now();
        if (sess.jobStatus === 'running') {
          var index = indexForStep(sess.jobStep);
          if (index > 0) { sess.stepIndex = index; }
        }
        markStepTimes(sess);
      } else {
        sess.startedAt = Date.now();
        sess.requestedAt = Date.now();
        sess.lastChangeAt = Date.now();
        sess.message = 'Procurando o job de exclusão deste slot…';
      }
    }
    s.rel = sess;
    s.relFocus = (typeof document.activeElement !== 'undefined') ? document.activeElement : null;
    s.dlg.root.hidden = false;
    renderDialog(s);
    focusDialog(s);
    if (sess.phase === 'tracking') {
      startClock(s);
      if (sess.jobStatus === 'succeeded') {
        markDone(sess);
        renderDialog(s);
        sess.probed = true;
        probeUrl(s);
      } else if (sess.jobStatus === 'failed' || sess.jobStatus === 'orphaned') {
        markFailed(sess, job);
        renderDialog(s);
      } else {
        pollRelease(s);
      }
    }
  }

  function releaseStepsHtml(sess) {
    var html = '';
    var failed = sess.failedIndex;
    for (var i = 0; i < RELEASE_STEPS.length; i++) {
      var step = RELEASE_STEPS[i];
      var state = 'pending';
      if (failed >= 0) {
        if (i === failed) { state = 'failed'; }
        else if (i < failed) { state = 'done'; }
      } else if (sess.phase === 'done' || i < sess.stepIndex) {
        state = 'done';
      } else if (i === sess.stepIndex && (sess.phase === 'requesting' || sess.phase === 'tracking')) {
        state = 'active';
      }
      var mark = String(i + 1);
      if (state === 'done') { mark = '✓'; }
      else if (state === 'active') { mark = '•'; }
      else if (state === 'failed') { mark = '!'; }
      var timeText = '';
      if (state === 'done') {
        var nextStart = (i + 1 < RELEASE_STEPS.length)
          ? (sess.stepTimes[RELEASE_STEPS[i + 1].key] || 0) : 0;
        var start = sess.stepTimes[step.key] || 0;
        if (start && nextStart) { timeText = secsText(nextStart - start); }
        else if (start && sess.phase === 'done') { timeText = secsText(Date.now() - start); }
      } else if (state === 'failed') {
        var from = sess.stepTimes[step.key] || sess.startedAt;
        timeText = secsText(Date.now() - from);
      }
      html += '<li class="bpp-step" data-state="' + state + '" data-bpp-step="' + esc(step.key) + '">' +
        '<span class="bpp-step-mark" aria-hidden="true">' + mark + '</span>' +
        '<span class="bpp-step-text"><b>' + esc(step.label) + '</b>' +
          '<small>' + esc(step.hint) + '</small></span>' +
        '<span class="bpp-step-time" data-bpp-step-time="' + esc(step.key) + '">' +
          esc(timeText) + '</span>' +
        '</li>';
    }
    return html;
  }

  function releaseJobLine(sess) {
    if (sess.phase === 'confirm') { return ''; }
    if (sess.phase === 'requesting') { return 'Solicitando a exclusão ao portal…'; }
    var bits = [];
    if (sess.jobId) { bits.push('job #' + sess.jobId); }
    if (sess.jobStatus) {
      var label = sess.jobStatus;
      if (sess.jobStatus === 'queued') { label = 'na fila'; }
      else if (sess.jobStatus === 'running') { label = 'executando'; }
      else if (sess.jobStatus === 'succeeded') { label = 'concluído'; }
      else if (sess.jobStatus === 'failed') { label = 'falhou'; }
      else if (sess.jobStatus === 'orphaned') { label = 'worker perdido'; }
      bits.push(label);
    }
    if (sess.jobStatus === 'running' || sess.jobStatus === 'queued') {
      var stepLabel = releaseStepLabel({ step: sess.jobStep });
      if (stepLabel) { bits.push('etapa ' + stepLabel); }
    }
    if (sess.message && sess.phase !== 'confirm') { bits.push(String(sess.message).slice(0, 200)); }
    return bits.join(' · ');
  }

  function releaseResultText(sess) {
    if (sess.phase === 'done') {
      var text = 'Exclusão concluída: o runner terminou o job #' + (sess.jobId || '?') +
        ' e o slot está liberado neste projeto';
      if (sess.slotStatus) { text += ' (estado na API: ' + sess.slotStatus + ')'; }
      text += '.';
      if (sess.probe) { text += ' ' + sess.probe; }
      return text;
    }
    if (sess.phase === 'failed') { return 'A exclusão falhou: ' + (sess.error || 'o runner não informou o motivo'); }
    if (sess.phase === 'timeout') { return 'Sem confirmação do runner: ' + (sess.message || 'tempo esgotado'); }
    return '';
  }

  function renderDialog(s) {
    var sess = s && s.rel;
    var dlg = s && s.dlg;
    if (!sess || !dlg) { return; }
    var confirm = sess.phase === 'confirm';
    var busy = sess.phase === 'requesting' || sess.phase === 'tracking';
    var done = sess.phase === 'done';
    var failed = sess.phase === 'failed' || sess.phase === 'timeout';
    dlg.code.textContent = sess.code;
    dlg.title.textContent = confirm ? ('Excluir ' + sess.code + '?') : ('Excluindo ' + sess.code);
    dlg.desc.textContent = confirm
      ? ('A URL ' + (sess.url || 'do slot') + ' deixa de responder; containers, gateway, NPM e banco' +
         ' do slot são removidos e o slot é liberado. O W1 não é afetado.' +
         (sess.provisioning
           ? ' Este slot está em preparação: o job em andamento é cancelado ao excluir.'
           : ''))
      : ((sess.branch ? 'branch ' + sess.branch + ' · ' : '') + (sess.url || 'sem URL'));
    dlg.bar.hidden = confirm;
    dlg.steps.hidden = confirm;
    if (!confirm) {
      dlg.steps.innerHTML = releaseStepsHtml(sess);
      var doneCount = 0;
      for (var i = 0; i < RELEASE_STEPS.length; i++) {
        var key = RELEASE_STEPS[i].key;
        if (done || (sess.failedIndex >= 0 && i < sess.failedIndex)) { doneCount++; }
        else if (sess.failedIndex < 0 && sess.stepIndex > i) { doneCount++; }
      }
      var pct = done ? 100 : Math.max(4, Math.round((doneCount * 100) / RELEASE_STEPS.length));
      dlg.fill.setAttribute('style', 'width:' + pct + '%');
      dlg.bar.setAttribute('aria-valuenow', String(pct));
    }
    dlg.clock.hidden = confirm;
    dlg.clock.textContent = clockText(sess.startedAt ? (Date.now() - sess.startedAt) : 0);
    dlg.job.hidden = confirm;
    dlg.job.textContent = releaseJobLine(sess);
    var resultText = releaseResultText(sess);
    dlg.result.hidden = !resultText;
    dlg.result.className = 'bpp-dlg-result' + (sess.phase === 'done' ? '' : (failed ? ' is-bad' : ''));
    dlg.result.textContent = resultText;
    dlg.box.setAttribute('aria-busy', busy ? 'true' : 'false');
    dlg.cancel.hidden = !confirm;
    dlg.confirm.hidden = !confirm;
    dlg.confirm.disabled = !confirm;
    dlg.retry.hidden = !failed;
    dlg.retry.disabled = !failed;
    dlg.close.hidden = confirm;
    dlg.close.disabled = !(done || failed);
  }

  function markDone(sess) {
    sess.phase = 'done';
    sess.stepIndex = RELEASE_STEPS.length - 1;
    sess.failedIndex = -1;
    sess.error = '';
  }

  function markFailed(sess, job) {
    sess.phase = 'failed';
    var index = -1;
    var message = String((job && job.message) || sess.message || '');
    var match = /na etapa '([^']+)'/.exec(message);
    if (match) {
      var label = String(match[1] || '').trim().toLowerCase();
      if (Object.prototype.hasOwnProperty.call(RELEASE_FAIL_LABELS, label)) {
        index = RELEASE_FAIL_LABELS[label];
      } else {
        for (var i = 0; i < RELEASE_STEPS.length; i++) {
          if (String(RELEASE_STEPS[i].label).toLowerCase() === label) { index = i; break; }
        }
      }
    }
    if (index < 0) { index = Math.max(0, sess.stepIndex); }
    sess.failedIndex = index;
    sess.stepIndex = index;
    sess.error = sess.message || message || 'o runner não informou o motivo';
  }

  function startClock(s) {
    var sess = s && s.rel;
    if (!sess) { return; }
    if (sess.clock) { window.clearTimeout(sess.clock); sess.clock = 0; }
    sess.clock = window.setTimeout(function () {
      sess.clock = 0;
      if (state !== s || s.rel !== sess) { return; }
      paintClock(s);
      if (sess.phase === 'tracking' || sess.phase === 'requesting') { startClock(s); }
    }, 1000);
  }

  function stopClock(s) {
    var sess = s && s.rel;
    if (!sess) { return; }
    if (sess.clock) { window.clearTimeout(sess.clock); sess.clock = 0; }
  }

  function paintClock(s) {
    var sess = s && s.rel;
    var dlg = s && s.dlg;
    if (!sess || !dlg || sess.phase === 'confirm') { return; }
    dlg.clock.textContent = clockText(sess.startedAt ? (Date.now() - sess.startedAt) : 0);
    var step = RELEASE_STEPS[sess.stepIndex];
    if (!step) { return; }
    var node = dlg.steps.querySelector('[data-bpp-step-time="' + step.key + '"]');
    if (node && sess.failedIndex < 0 && sess.phase === 'tracking') {
      node.textContent = secsText(Date.now() - (sess.stepTimes[step.key] || sess.startedAt));
    }
  }

  function stopPoll(s, sessArg) {
    var sess = sessArg || (s && s.rel);
    if (!sess) { return; }
    if (sess.timer) { window.clearTimeout(sess.timer); sess.timer = 0; }
    sess.polling = false;
  }

  function schedulePoll(s) {
    var sess = s && s.rel;
    if (!sess) { return; }
    if (sess.timer) { window.clearTimeout(sess.timer); sess.timer = 0; }
    sess.timer = window.setTimeout(function () {
      sess.timer = 0;
      if (state === s && s.rel === sess) { pollRelease(s); }
    }, POLL_JOB_MS);
  }

  function applyJob(sess, job) {
    var status = String(job.status || '');
    var step = String(job.step || '');
    var nowMs = Date.now();
    if (sess.jobStatus !== status || sess.jobStep !== step) { sess.lastChangeAt = nowMs; }
    sess.hasJob = true;
    sess.jobId = Number(job.jobId) || sess.jobId;
    sess.jobStatus = status;
    sess.jobStep = step;
    sess.message = String(job.message || '');
    if (status === 'succeeded') {
      markDone(sess);
      return sess;
    }
    if (status === 'failed' || status === 'orphaned') {
      markFailed(sess, job);
      return sess;
    }
    var index = indexForStep(step);
    if (index > sess.stepIndex) { sess.stepIndex = index; }
    if (sess.stepIndex === 0) { sess.stepIndex = 1; }
    sess.phase = 'tracking';
    markStepTimes(sess);
    return sess;
  }

  function checkReleaseTimeouts(s) {
    var sess = s && s.rel;
    if (!sess || sess.phase !== 'tracking') { return; }
    var nowMs = Date.now();
    if (!sess.hasJob || !sess.jobId) {
      if (nowMs - sess.requestedAt > JOB_APPEAR_MS) {
        sess.phase = 'timeout';
        sess.message = 'O portal aceitou a exclusão, mas o runner ainda não publicou o job. ' +
          'Tente novamente ou acompanhe pelo histórico de jobs.';
      }
      return;
    }
    if (sess.jobStatus === 'queued' && nowMs - sess.startedAt > QUEUE_STALL_MS) {
      sess.phase = 'timeout';
      sess.message = 'O job #' + sess.jobId + ' está na fila há ' + secsText(QUEUE_STALL_MS) +
        '; o runner pode estar parado.';
      return;
    }
    if (nowMs - sess.lastChangeAt > RUN_STALL_MS) {
      sess.phase = 'timeout';
      sess.message = 'Sem atualização do job #' + sess.jobId + ' há ' + secsText(RUN_STALL_MS) + '.';
      return;
    }
    if (nowMs - sess.startedAt > RELEASE_HARD_MS) {
      sess.phase = 'timeout';
      sess.message = 'A exclusão passou de ' + secsText(RELEASE_HARD_MS) + ' sem concluir.';
    }
  }

  function pollRelease(s) {
    var sess = s && s.rel;
    if (!sess || state !== s) { return Promise.resolve(null); }
    if (sess.polling) { return Promise.resolve(null); }
    sess.polling = true;
    return postList(s, null).then(function (data) {
      if (state !== s || s.rel !== sess) { return null; }
      sess.polling = false;
      s.last = data;
      render(s);
      var row = slotRow(s, sess.slot);
      if (row) { sess.slotStatus = String(row.status || ''); }
      var job = sess.jobId ? jobById(s, sess.jobId) : null;
      if (!job) { job = releaseJobFor(s, sess.slot); }
      if (job) { applyJob(sess, job); }
      checkReleaseTimeouts(s);
      renderDialog(s);
      if (sess.phase === 'tracking') { schedulePoll(s); }
      else {
        stopPoll(s, sess);
        stopClock(s);
        if (sess.phase === 'done' && !sess.probed) {
          sess.probed = true;
          probeUrl(s);
        }
      }
      return data;
    }).catch(function (error) {
      if (state !== s || s.rel !== sess) { return null; }
      sess.polling = false;
      if (error && error.name === 'AbortError') { return null; }
      // CSRF pode expirar numa aba aberta por muito tempo: descarta e busca token novo no próximo poll
      if (error && error.code === 'invalid_csrf') { s.csrf = ''; }
      sess.message = 'Não foi possível consultar o andamento agora: ' + errText(error);
      checkReleaseTimeouts(s);
      renderDialog(s);
      if (sess.phase === 'tracking') { schedulePoll(s); }
      return null;
    });
  }

  function startRelease(s) {
    var sess = s && s.rel;
    if (!sess || state !== s) { return; }
    if (sess.phase === 'requesting' || sess.phase === 'tracking' || sess.phase === 'done') { return; }
    sess.phase = 'requesting';
    sess.error = '';
    sess.probe = '';
    sess.probed = false;
    sess.hasJob = false;
    sess.jobId = 0;
    sess.jobStatus = '';
    sess.jobStep = '';
    sess.stepIndex = 0;
    sess.failedIndex = -1;
    sess.stepTimes = {};
    sess.startedAt = Date.now();
    sess.requestedAt = Date.now();
    sess.lastChangeAt = Date.now();
    sess.message = '';
    renderDialog(s);
    startClock(s);
    setBusy(s, true);
    mutate(s, 'preview/slots/release', { slot: Number(sess.slot) }).then(function (data) {
      if (state !== s || s.rel !== sess) { return; }
      setBusy(s, false);
      sess.jobId = Number((data && data.jobId) || 0);
      sess.hasJob = sess.jobId > 0;
      sess.jobStatus = 'queued';
      sess.jobStep = '';
      sess.phase = 'tracking';
      sess.requestedAt = Date.now();
      sess.lastChangeAt = Date.now();
      sess.message = sess.jobId
        ? 'Aguardando o runner publicar o job…'
        : 'Exclusão aceita; procurando o job do runner…';
      markStepTimes(sess);
      renderDialog(s);
      render(s);
      pollRelease(s);
    }).catch(function (error) {
      if (state !== s || s.rel !== sess) { return; }
      setBusy(s, false);
      sess.phase = 'failed';
      sess.error = 'Não foi possível solicitar a exclusão: ' + errText(error);
      sess.message = '';
      stopPoll(s, sess);
      stopClock(s);
      renderDialog(s);
    });
  }

  function probeUrl(s) {
    var sess = s && s.rel;
    if (!sess || !sess.url || typeof fetch !== 'function') { return; }
    var controller = typeof AbortController === 'function' ? new AbortController() : null;
    var timer = window.setTimeout(function () {
      if (controller && typeof controller.abort === 'function') {
        try { controller.abort(); } catch (error) { /* já abortado */ }
      }
    }, PROBE_TIMEOUT_MS);
    sess.probe = 'Conferindo se a URL ainda responde…';
    renderDialog(s);
    fetch(sess.url, {
      method: 'GET', mode: 'no-cors', cache: 'no-store', credentials: 'omit',
      signal: controller ? controller.signal : undefined
    }).then(function () {
      window.clearTimeout(timer);
      if (state !== s || s.rel !== sess) { return; }
      sess.probe = 'Teste da URL: ainda respondeu HTTP agora (o proxy/DNS pode continuar ativo por' +
        ' alguns minutos); o registro do slot já está liberado.';
      renderDialog(s);
    }, function (error) {
      window.clearTimeout(timer);
      if (state !== s || s.rel !== sess) { return; }
      sess.probe = (error && error.name === 'AbortError')
        ? ('Teste da URL: não respondeu em ' + secsText(PROBE_TIMEOUT_MS) + ' (tempo esgotado).')
        : 'Teste da URL: não responde mais (conexão recusada ou nome sem destino).';
      renderDialog(s);
    });
  }

  function closeRelease(s, force) {
    var sess = s && s.rel;
    if (!sess) { return; }
    var terminal = sess.phase === 'done' || sess.phase === 'failed' ||
      sess.phase === 'timeout' || sess.phase === 'confirm';
    if (!terminal && !force) { return; }
    stopPoll(s, sess);
    stopClock(s);
    if (s.dlg && s.dlg.root) { s.dlg.root.hidden = true; }
    s.rel = null;
    var focus = s.relFocus;
    s.relFocus = null;
    if (focus && typeof focus.focus === 'function') {
      try { focus.focus(); } catch (error) { /* foco indisponível */ }
    }
    if (state === s) { refresh(s, true); }
  }

  function openReleaseTracking(s, slot) {
    var job = releaseJobFor(s, slot);
    openRelease(s, slot, job ? { track: true, job: job } : { track: true });
  }


  function copyText(s, text, label) {
    if (navigator.clipboard && navigator.clipboard.writeText) {
      navigator.clipboard.writeText(text).then(function () {
        if (state === s) { say(s, label + ' copiado: ' + text); }
      }, function () {
        if (state === s) { say(s, 'Copie manualmente: ' + text, true); }
      });
    } else {
      say(s, 'Copie manualmente: ' + text);
    }
  }

  function copyUrl(s, url) {
    if (navigator.clipboard && navigator.clipboard.writeText) {
      navigator.clipboard.writeText(url).then(function () {
        if (state === s) { say(s, 'URL copiada: ' + url); }
      }, function () {
        if (state === s) { say(s, 'Copie manualmente: ' + url, true); }
      });
    } else {
      say(s, 'Copie manualmente: ' + url);
    }
  }

  function bind(s) {
    var panel = s.panel;
    s.els = {
      list: panel.querySelector('[data-bpp-list]'),
      msg: panel.querySelector('[data-bpp-msg]'),
      quota: panel.querySelector('[data-bpp-quota]'),
      status: panel.querySelector('[data-bpp-status]'),
      pick: panel.querySelector('[data-bpp-branch-pick]'),
      branch: panel.querySelector('[data-bpp-branch]'),
      labels: panel.querySelector('[data-bpp-labels]'),
      datalist: panel.querySelector('#bpp-branches'),
      createBtn: panel.querySelector('[data-bpp-create]'),
      syncBtn: panel.querySelector('[data-bpp-sync]'),
      refreshBtn: panel.querySelector('[data-bpp-refresh]')
    };
    function on(target, event, handler) {
      if (target) { target.addEventListener(event, handler); }
    }
    on(s.els.createBtn, 'click', function () {
      if (state !== s) { return; }
      var value = (s.els.branch && s.els.branch.value) || (s.els.pick && s.els.pick.value) || '';
      create(s, value);
    });
    on(s.els.syncBtn, 'click', function () {
      if (state !== s) { return; }
      syncMirror(s);
    });
    on(s.els.refreshBtn, 'click', function () {
      if (state !== s) { return; }
      s.branchesLoaded = false;
      refresh(s, false);
    });
    on(s.els.pick, 'change', function () {
      if (state === s && s.els.pick && s.els.pick.value && s.els.branch) {
        s.els.branch.value = s.els.pick.value;
      }
      if (state === s) { syncCreateLabel(s); }
    });
    on(s.els.branch, 'input', function () {
      if (state === s) { syncCreateLabel(s); }
    });
    on(s.els.branch, 'keydown', function (event) {
      if (state !== s || !event || event.key !== 'Enter') { return; }
      if (event.preventDefault) { event.preventDefault(); }
      create(s, s.els.branch.value);
    });
    on(s.els.list, 'click', function (event) {
      if (state !== s) { return; }
      var target = event && event.target;
      var button = target && target.closest ? target.closest('button') : null;
      if (!button) { return; }
      if (button.hasAttribute('data-bpp-copy')) {
        copyUrl(s, button.getAttribute('data-bpp-copy'));
        return;
      }
      if (button.hasAttribute('data-bpp-copy-commit')) {
        copyText(s, button.getAttribute('data-bpp-copy-commit'), 'Commit');
        return;
      }
      if (button.hasAttribute('data-bpp-release')) {
        openRelease(s, button.getAttribute('data-bpp-release'));
        return;
      }
      if (button.hasAttribute('data-bpp-rel-track')) {
        openReleaseTracking(s, button.getAttribute('data-bpp-rel-track'));
        return;
      }
      if (button.hasAttribute('data-bpp-recreate')) {
        create(s, button.getAttribute('data-branch'), { slot: button.getAttribute('data-bpp-recreate') });
        return;
      }
      if (button.hasAttribute('data-bpp-reuse')) {
        var branch = button.getAttribute('data-bpp-reuse');
        if (s.els.branch) { s.els.branch.value = branch; }
        if (s.els.pick) { s.els.pick.value = branch; }
        syncCreateLabel(s);
      }
    });
    s.onVisibility = function () {
      if (state !== s) { return; }
      if (document.visibilityState === 'hidden') { schedule(s, false); }
      else { refresh(s, true); }
    };
    if (typeof document.addEventListener === 'function') {
      document.addEventListener('visibilitychange', s.onVisibility);
    }
  }

  function teardown() {
    var s = state;
    state = null;
    if (!s) { return; }
    if (s.timer) { window.clearTimeout(s.timer); s.timer = 0; }
    if (s.rel) {
      stopPoll(s, s.rel);
      stopClock(s);
      s.rel = null;
    }
    if (s.abort && typeof s.abort.abort === 'function') {
      try { s.abort.abort(); } catch (error) { /* já encerrado */ }
      s.abort = null;
    }
    if (s.onDialogKey && typeof document.removeEventListener === 'function') {
      document.removeEventListener('keydown', s.onDialogKey);
      s.onDialogKey = null;
    }
    if (s.onVisibility && typeof document.removeEventListener === 'function') {
      document.removeEventListener('visibilitychange', s.onVisibility);
      s.onVisibility = null;
    }
    if (s.dlg && s.dlg.root && s.dlg.root.parentNode) {
      s.dlg.root.parentNode.removeChild(s.dlg.root);
      s.dlg = null;
    }
    if (s.panel && s.panel.parentNode) { s.panel.parentNode.removeChild(s.panel); }
    var style = document.getElementById(STYLE_ID);
    if (style && style.parentNode) { style.parentNode.removeChild(style); }
    if (s.host) { clearNote(s.host); }
  }

  function mount(hostArg, options) {
    var host = resolveHost(hostArg);
    if (!host) { return null; }
    var opts = options || {};
    var slug = slugFrom(opts);
    if (!slug) {
      teardown();
      note(host, 'Previews de branch: informe o projeto (slug) para ver os previews.', true);
      return null;
    }
    if (!supported(slug)) {
      teardown();
      note(host, 'Previews de branch não estão disponíveis para o projeto "' + slug + '".', false);
      return null;
    }
    if (state && state.panel && state.slug === slug) {
      var sameHost = state.host === host;
      if (!sameHost) {
        if (state.panel.parentNode) { state.panel.parentNode.removeChild(state.panel); }
        host.appendChild(state.panel);
        state.host = host;
      }
      clearNote(host);
      if (!sameHost || document.visibilityState !== 'hidden') { refresh(state, true); }
      return state.panel;
    }
    teardown();
    ensureStyle();
    clearNote(host);
    var holder = document.createElement('div');
    holder.innerHTML = TEMPLATE
      .replace(/<x-(select|input)/g, function (match, tag) { return '<' + tag; })
      .replace(/<\\/x-(select|input)/g, function (match, tag) { return '</' + tag; });
    var panel = holder.firstElementChild || (holder.children && holder.children[0]) ||
      holder.querySelector('#' + PANEL_ID);
    if (!panel) { return null; }
    panel.setAttribute('data-bpp', 'branch-previews-v1');
    panel.setAttribute('data-bpp-slug', slug);
    host.appendChild(panel);
    var next = {
      slug: slug, host: host, panel: panel, els: null, timer: 0, busy: false,
      busyList: false, csrf: '', last: null, branchesLoaded: false, abort: null, onVisibility: null
    };
    state = next;
    bind(next);
    refresh(next, false);
    return panel;
  }

  function unmount() {
    var existed = !!state;
    teardown();
    return existed;
  }

  function mountFromDom(rootArg) {
    var scope = resolveHost(rootArg) || document;
    var node = null;
    try { node = scope.querySelector('[data-cloudiff-branch-previews]'); } catch (error) { node = null; }
    if (!node) { return null; }
    return mount(node, { slug: node.getAttribute('data-cloudiff-branch-previews') || '' });
  }

  REGISTRY.version = '2.3.0';
  REGISTRY.supported = SUPPORTED.slice();
  REGISTRY.mount = mount;
  REGISTRY.unmount = unmount;
  REGISTRY.mountFromDom = mountFromDom;
  REGISTRY.isMounted = function () {
    return !!(state && state.panel && state.panel.parentNode);
  };
  REGISTRY.current = function () {
    return state ? { slug: state.slug, host: state.host, panel: state.panel } : null;
  };
})();
</script>
"""


def render(projects=None) -> str:
    """Devolve o `<script>` que define ``window.CloudIFBranchPreviews`` (sem montar nada).

    ``projects`` é aceito só por compatibilidade com `cloudif-admin-portal-base.py`
    (`branch_previews_panel(user)` chama `render(projects)`); a decisão de projeto usa
    `opts.slug`/`?project=`, nunca essa lista — ela pode chegar vazia para o usuário.
    """
    section_src = SECTION.strip().replace('"', "'")
    # tags de formulário ofuscadas: o pós-processador do Portal injeta aria-label="..."
    # dentro de <select>/<input> mesmo dentro de <script>.
    section_src = (section_src.replace('<select', '<x-select')
                   .replace('</select', '</x-select')
                   .replace('<input', '<x-input'))
    style_src = STYLE.strip().replace('"', "'")
    return (SCRIPT
            .replace('__SUPPORTED__', json.dumps(list(SUPPORTED_SLUGS), ensure_ascii=False))
            .replace('__TEMPLATE__', json.dumps(section_src, ensure_ascii=False))
            .replace('__CSS__', json.dumps(style_src, ensure_ascii=False)))


def script() -> str:
    """Alias explícito de :func:`render` para quem só quer registrar a API na página."""
    return render()


__all__ = ["API_GLOBAL", "SUPPORTED_SLUGS", "render", "script", "SECTION", "STYLE", "SCRIPT"]
