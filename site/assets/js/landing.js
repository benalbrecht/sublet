import { getPath, mergePatch } from './datastar.js';

const cfgEl = document.getElementById('stage-config');
if (cfgEl) {
  const cfg = JSON.parse(cfgEl.textContent);
  let timers = [];

  const clearTimers = () => {
    timers.forEach(clearTimeout);
    timers = [];
  };

  const format = (tpl, vars) =>
    tpl.replace(/\{(\w+)\}/g, (_, k) => (k in vars ? vars[k] : ''));

  const patchStage = (patch) => mergePatch({ stage: patch });

  window.__subletStage = (kind) => {
    if (getPath('stage.busy')) return;
    clearTimers();

    const prevSlot = getPath('stage.liveSlot');
    const version = getPath('stage.version');
    const nextSlot = prevSlot === 'blue' ? 'green' : 'blue';
    const nextPort = nextSlot === 'blue' ? cfg.blue_port : cfg.green_port;
    const prevPort = prevSlot === 'blue' ? cfg.blue_port : cfg.green_port;
    const nextVersion = kind === 'rollback' ? Math.max(1, version - 1) : version + 1;
    const nextSha = cfg.shas[nextVersion % cfg.shas.length];
    const nextLabel = `v${nextVersion} · ${nextSha}`;
    const nextVerKey = `${nextSlot}Ver`;
    const prevVerKey = `${prevSlot}Ver`;

    const vars = {
      version: nextVersion,
      sha: nextSha,
      slot: nextSlot,
      port: nextPort,
      prevPort,
      slotClass: nextSlot === 'blue' ? 't-blue' : 't-ok'
    };

    const reduced = matchMedia('(prefers-reduced-motion: reduce)').matches;
    const stepMs = reduced ? 0 : 380;
    const lines = [];

    const pushLine = (tpl) => {
      lines.push(`<div>${format(tpl, vars)}</div>`);
      return lines.join('');
    };

    const at = (n, fn) => {
      if (reduced) {
        fn();
        return;
      }
      timers.push(setTimeout(fn, n * stepMs));
    };

    if (kind === 'rollback') {
      patchStage({
        busy: true,
        stageCmd: cfg.rollback_cmd,
        litCol: 'runtime',
        builderState: cfg.builder_skipped,
        builderWarn: false,
        stagingSlot: nextSlot,
        [nextVerKey]: nextLabel,
        termHtml: pushLine(cfg.rollback_lines[0])
      });

      at(1, () => patchStage({ termHtml: pushLine(cfg.rollback_lines[1]) }));

      at(2, () =>
        patchStage({
          litCol: 'ingress',
          termHtml: pushLine(cfg.rollback_lines[2])
        })
      );

      at(3, () =>
        patchStage({
          liveSlot: nextSlot,
          version: nextVersion,
          stagingSlot: '',
          [prevVerKey]: cfg.drained_label,
          routeSlot: nextSlot,
          litCol: '',
          builderState: cfg.builder_idle,
          busy: false,
          termHtml: pushLine(cfg.rollback_lines[3])
        })
      );
      return;
    }

    patchStage({
      busy: true,
      stageCmd: cfg.deploy_cmd,
      litCol: 'builder',
      builderState: format(cfg.builder_building, vars),
      builderWarn: true,
      termHtml: pushLine(cfg.deploy_lines[0])
    });

    at(1, () => patchStage({ termHtml: pushLine(cfg.deploy_lines[1]) }));

    at(2, () =>
      patchStage({
        litCol: 'runtime',
        builderState: cfg.builder_cleaned,
        builderWarn: false,
        stagingSlot: nextSlot,
        [nextVerKey]: nextLabel,
        termHtml: pushLine(cfg.deploy_lines[2])
      })
    );

    at(3, () => patchStage({ termHtml: pushLine(cfg.deploy_lines[3]) }));

    at(4, () =>
      patchStage({
        litCol: 'ingress',
        routeSlot: nextSlot,
        termHtml: pushLine(cfg.deploy_lines[4])
      })
    );

    at(5, () =>
      patchStage({
        liveSlot: nextSlot,
        version: nextVersion,
        stagingSlot: '',
        [prevVerKey]: cfg.standby_label,
        litCol: '',
        builderState: cfg.builder_idle,
        busy: false,
        termHtml: pushLine(cfg.deploy_lines[5])
      })
    );
  };
}
