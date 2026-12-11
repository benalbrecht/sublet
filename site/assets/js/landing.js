import { action, mergePatch } from './datastar.js';

let copyTimer = null;

action({
  name: 'copyText',
  async apply(_ctx, text) {
    clearTimeout(copyTimer);
    try {
      await navigator.clipboard.writeText(text);
      mergePatch({ _copyState: 'copied' });
      copyTimer = setTimeout(() => mergePatch({ _copyState: 'idle' }), 1600);
    } catch {
      mergePatch({ _copyState: 'failed' });
    }
  }
});

const cfgEl = document.getElementById('stage-config');
if (cfgEl) {
  const cfg = JSON.parse(cfgEl.textContent);
  const el = (id) => document.getElementById(id);
  const stageEl = document.querySelector('.stage');
  const btnDeploy = el('btn-deploy');
  const btnRollback = el('btn-rollback');
  const btnStratBG = el('btn-strat-bg');
  const btnStratRecreate = el('btn-strat-recreate');
  const stratNote = el('stage-strat-note');
  const runtimeState = el('runtime-state');
  const stageDot = el('stage-dot');
  const stageCmd = el('stage-cmd');
  const colBuilder = el('col-builder');
  const colRuntime = el('col-runtime');
  const colIngress = el('col-ingress');
  const builderState = el('builder-state');
  const routeLine = el('route-line');
  const stageTerm = el('stage-term');

  const slots = {
    blue: { row: el('row-blue'), ver: el('ver-blue'), port: cfg.blue_port },
    green: { row: el('row-green'), ver: el('ver-green'), port: cfg.green_port }
  };

  const state = {
    strategy: 'blue-green',
    slot: cfg.initial_slot,
    version: cfg.initial_version,
    busy: false,
    timers: []
  };

  const format = (tpl, vars) => tpl.replace(/\{(\w+)\}/g, (_, k) => vars[k] ?? '');

  const setSlot = (name, mode, label) => {
    const { row, ver, port } = slots[name];
    const glyph = mode === 'live' ? '●' : mode === 'staging' ? '◐' : '○';
    row.className = 'slot-row' + (mode === 'live' ? ` is-${name}` : mode === 'staging' ? ' is-staging' : '');
    row.firstElementChild.textContent = `${glyph} ${name} :${port}`;
    if (label && typeof label === 'object') {
      ver.textContent = `v${label.version} `;
      const shaEl = document.createElement('span');
      shaEl.className = 'slot-sha';
      shaEl.textContent = label.sha;
      ver.appendChild(shaEl);
    } else {
      ver.textContent = label;
    }
  };

  const setRoute = (name, draining = false) => {
    const port = slots[name].port;
    if (draining) {
      routeLine.className = 'route-line is-warn';
      routeLine.textContent = `⏸ draining (:${port})`;
      stageDot.className = 'run-dot is-busy';
      return;
    }
    routeLine.className = 'route-line' + (name === 'green' ? ' is-green' : '');
    routeLine.textContent = `→ :${port} (${name})`;
    stageDot.className = 'run-dot' + (name === 'green' ? ' is-green' : '');
  };

  const setControlsDisabled = (disabled) => {
    btnDeploy.disabled = disabled;
    btnRollback.disabled = disabled;
    if (btnStratBG) btnStratBG.disabled = disabled;
    if (btnStratRecreate) btnStratRecreate.disabled = disabled;
  };

  const setStrategy = (nextStrat) => {
    if (state.busy || state.strategy === nextStrat) return;
    state.strategy = nextStrat;
    const isRec = nextStrat === 'recreate';
    if (stageEl) stageEl.dataset.strategy = nextStrat;
    if (btnStratBG) {
      btnStratBG.classList.toggle('is-active', !isRec);
      btnStratBG.setAttribute('aria-pressed', String(!isRec));
    }
    if (btnStratRecreate) {
      btnStratRecreate.classList.toggle('is-active', isRec);
      btnStratRecreate.setAttribute('aria-pressed', String(isRec));
    }
    if (stratNote) stratNote.textContent = isRec ? cfg.recreate_note : cfg.bg_note;
    if (runtimeState) runtimeState.textContent = isRec ? cfg.runtime_recreate_state : cfg.runtime_bg_state;

    const otherSlot = state.slot === 'blue' ? 'green' : 'blue';
    setSlot(otherSlot, 'idle', isRec ? cfg.recreate_unused_label : cfg.standby_label);
    const sha = cfg.shas[state.version % cfg.shas.length];
    const lines = isRec ? cfg.recreate_initial_lines : cfg.initial_lines;
    const vars = {
      version: state.version,
      sha,
      slot: state.slot,
      port: slots[state.slot].port,
      slotClass: state.slot === 'blue' ? 't-blue' : 't-ok'
    };
    stageTerm.innerHTML = lines.map((tpl) => `<div>${format(tpl, vars)}</div>`).join('');
  };

  const runStage = (kind) => {
    if (state.busy) return;
    state.timers.forEach(clearTimeout);
    state.timers = [];
    state.busy = true;
    setControlsDisabled(true);

    const isRec = state.strategy === 'recreate';
    const prevSlot = state.slot;
    const nextSlot = isRec ? prevSlot : (prevSlot === 'blue' ? 'green' : 'blue');
    const otherSlot = nextSlot === 'blue' ? 'green' : 'blue';
    const nextVersion = kind === 'rollback' ? Math.max(1, state.version - 1) : state.version + 1;
    const nextSha = cfg.shas[nextVersion % cfg.shas.length];
    const nextLabel = { version: nextVersion, sha: nextSha };
    const vars = {
      version: nextVersion,
      sha: nextSha,
      slot: nextSlot,
      port: slots[nextSlot].port,
      prevPort: slots[prevSlot].port,
      slotClass: nextSlot === 'blue' ? 't-blue' : 't-ok'
    };

    const reduced = matchMedia('(prefers-reduced-motion: reduce)').matches;
    const stepMs = reduced ? 0 : 380;
    const lines = [];
    const pushLine = (tpl) => {
      lines.push(`<div>${format(tpl, vars)}</div>`);
      stageTerm.innerHTML = lines.join('');
    };
    const at = (n, fn) => (reduced ? fn() : state.timers.push(setTimeout(fn, n * stepMs)));

    stageCmd.textContent = kind === 'rollback' ? cfg.rollback_cmd : cfg.deploy_cmd;
    stageDot.className = 'run-dot is-busy';

    const finish = (idleLabel) => {
      state.slot = nextSlot;
      state.version = nextVersion;
      state.busy = false;
      setSlot(nextSlot, 'live', nextLabel);
      setSlot(otherSlot, 'idle', isRec ? cfg.recreate_unused_label : idleLabel);
      setRoute(nextSlot);
      colRuntime.className = 'host-col';
      colIngress.className = 'host-col';
      builderState.textContent = cfg.builder_idle;
      btnDeploy.textContent = `Deploy v${state.version + 1}`;
      setControlsDisabled(false);
    };

    if (isRec) {
      if (kind === 'rollback') {
        colRuntime.className = 'host-col is-lit';
        builderState.className = 'col-state';
        builderState.textContent = cfg.builder_skipped;
        pushLine(cfg.recreate_rollback_lines[0]);
        at(1, () => {
          setSlot(nextSlot, 'idle', cfg.draining_label);
          setRoute(nextSlot, true);
          pushLine(cfg.recreate_rollback_lines[1]);
        });
        at(2, () => {
          setSlot(nextSlot, 'staging', nextLabel);
          colIngress.className = 'host-col is-lit-green';
          pushLine(cfg.recreate_rollback_lines[2]);
        });
        at(3, () => {
          finish(cfg.recreate_unused_label);
          pushLine(cfg.recreate_rollback_lines[3]);
        });
        return;
      }

      colBuilder.className = 'host-col is-lit';
      builderState.className = 'col-state is-warn';
      builderState.textContent = format(cfg.builder_building, vars);
      pushLine(cfg.recreate_deploy_lines[0]);
      at(1, () => pushLine(cfg.recreate_deploy_lines[1]));
      at(2, () => {
        colBuilder.className = 'host-col';
        colRuntime.className = 'host-col is-lit';
        builderState.className = 'col-state';
        builderState.textContent = cfg.builder_cleaned;
        setSlot(nextSlot, 'idle', cfg.draining_label);
        setRoute(nextSlot, true);
        pushLine(cfg.recreate_deploy_lines[2]);
      });
      at(3, () => {
        setSlot(nextSlot, 'staging', nextLabel);
        pushLine(cfg.recreate_deploy_lines[3]);
      });
      at(4, () => {
        colRuntime.className = 'host-col';
        colIngress.className = 'host-col is-lit-green';
        setRoute(nextSlot);
        pushLine(cfg.recreate_deploy_lines[4]);
      });
      at(5, () => {
        finish(cfg.recreate_unused_label);
        pushLine(cfg.recreate_deploy_lines[5]);
      });
      return;
    }

    if (kind === 'rollback') {
      colRuntime.className = 'host-col is-lit';
      builderState.className = 'col-state';
      builderState.textContent = cfg.builder_skipped;
      setSlot(nextSlot, 'staging', nextLabel);
      pushLine(cfg.rollback_lines[0]);
      at(1, () => pushLine(cfg.rollback_lines[1]));
      at(2, () => {
        colIngress.className = 'host-col is-lit-green';
        pushLine(cfg.rollback_lines[2]);
      });
      at(3, () => {
        finish(cfg.drained_label);
        pushLine(cfg.rollback_lines[3]);
      });
      return;
    }

    colBuilder.className = 'host-col is-lit';
    builderState.className = 'col-state is-warn';
    builderState.textContent = format(cfg.builder_building, vars);
    pushLine(cfg.deploy_lines[0]);
    at(1, () => pushLine(cfg.deploy_lines[1]));
    at(2, () => {
      colBuilder.className = 'host-col';
      colRuntime.className = 'host-col is-lit';
      builderState.className = 'col-state';
      builderState.textContent = cfg.builder_cleaned;
      setSlot(nextSlot, 'staging', nextLabel);
      pushLine(cfg.deploy_lines[2]);
    });
    at(3, () => pushLine(cfg.deploy_lines[3]));
    at(4, () => {
      colRuntime.className = 'host-col';
      colIngress.className = 'host-col is-lit-green';
      setRoute(nextSlot);
      pushLine(cfg.deploy_lines[4]);
    });
    at(5, () => {
      finish(cfg.standby_label);
      pushLine(cfg.deploy_lines[5]);
    });
  };

  btnDeploy.addEventListener('click', () => runStage('deploy'));
  btnRollback.addEventListener('click', () => runStage('rollback'));
  if (btnStratBG) btnStratBG.addEventListener('click', () => setStrategy('blue-green'));
  if (btnStratRecreate) btnStratRecreate.addEventListener('click', () => setStrategy('recreate'));
}
