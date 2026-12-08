(() => {
  // ── 1. Copy install commands ─────────────────────────────────
  const copyBtn = document.getElementById('copy-install');
  copyBtn?.addEventListener('click', async () => {
    const snippet = [
      'sudo apt-get update',
      'curl -fsSL https://sublet.dev/install.sh | sudo sh',
      'sudo sublet doctor --probe'
    ].join('\n');
    try {
      await navigator.clipboard.writeText(snippet);
      copyBtn.textContent = 'Copied';
      setTimeout(() => { copyBtn.textContent = 'Copy commands'; }, 1600);
    } catch {
      copyBtn.textContent = 'Copy failed';
    }
  });

  // ── 2. Interactive Hero Blue/Green Deploy & Rollback ─────────
  const el = (id) => document.getElementById(id);
  const btnDeploy = el('btn-deploy');
  const btnRollback = el('btn-rollback');

  if (btnDeploy && btnRollback) {
    const state = { liveSlot: 'blue', version: 41, busy: false, timers: [] };
    const shas = ['d4e902', '3c7b51', '9f10a8', '61e2bc', 'a7c409', '8a3f1c', 'e2b940'];

    const stageDot = el('stage-dot');
    const stageCmd = el('stage-cmd');
    const colBuilder = el('col-builder');
    const colRuntime = el('col-runtime');
    const colIngress = el('col-ingress');
    const builderState = el('builder-state');
    const rowBlue = el('row-blue');
    const rowGreen = el('row-green');
    const verBlue = el('ver-blue');
    const verGreen = el('ver-green');
    const routeLine = el('route-line');
    const stageTerm = el('stage-term');

    const clearTimers = () => {
      state.timers.forEach(clearTimeout);
      state.timers = [];
    };

    const setIdleSlot = (row, ver, name, port, label) => {
      row.className = 'slot-row';
      row.firstElementChild.textContent = `○ ${name} :${port}`;
      ver.textContent = label;
    };

    const setLiveSlot = (row, ver, name, port, label) => {
      row.className = 'slot-row ' + (name === 'blue' ? 'is-blue' : 'is-green');
      row.firstElementChild.textContent = `● ${name} :${port}`;
      ver.textContent = label;
    };

    const setStagingSlot = (row, ver, name, port, label) => {
      row.className = 'slot-row is-staging';
      row.firstElementChild.textContent = `◐ ${name} :${port}`;
      ver.textContent = label;
    };

    const setRoute = (slot) => {
      const port = slot === 'blue' ? 18002 : 18003;
      routeLine.className = 'route-line' + (slot === 'green' ? ' is-green' : '');
      routeLine.textContent = `→ :${port} (${slot})`;
      stageDot.className = 'run-dot' + (slot === 'green' ? ' is-green' : '');
    };

    const runTransition = (kind) => {
      if (state.busy) return;
      clearTimers();
      state.busy = true;
      btnDeploy.disabled = true;
      btnRollback.disabled = true;

      const nextSlot = state.liveSlot === 'blue' ? 'green' : 'blue';
      const nextPort = nextSlot === 'blue' ? 18002 : 18003;
      const prevPort = state.liveSlot === 'blue' ? 18002 : 18003;
      const nextVersion = kind === 'rollback' ? Math.max(1, state.version - 1) : state.version + 1;
      const nextSha = shas[nextVersion % shas.length];
      const nextLabel = `v${nextVersion} · ${nextSha}`;

      const targetRow = nextSlot === 'blue' ? rowBlue : rowGreen;
      const targetVer = nextSlot === 'blue' ? verBlue : verGreen;
      const prevRow = state.liveSlot === 'blue' ? rowBlue : rowGreen;
      const prevVer = state.liveSlot === 'blue' ? verBlue : verGreen;

      const reduced = matchMedia('(prefers-reduced-motion: reduce)').matches;
      const stepMs = reduced ? 0 : 380;

      stageCmd.textContent = kind === 'rollback'
        ? '$ sublet rollback -a billing --host paas.example.com'
        : '$ sublet deploy --host paas.example.com';
      stageDot.className = 'run-dot is-busy';

      const lines = [];
      const pushLine = (html) => {
        lines.push(`<div>${html}</div>`);
        stageTerm.innerHTML = lines.join('');
      };
      const at = (n, fn) => {
        if (reduced) { fn(); return; }
        state.timers.push(setTimeout(fn, n * stepMs));
      };

      if (kind === 'rollback') {
        colRuntime.className = 'host-col is-lit';
        builderState.className = 'col-state';
        builderState.textContent = 'skipped · saved build';
        setStagingSlot(targetRow, targetVer, nextSlot, nextPort, nextLabel);
        pushLine(`<span class="t-dim">01</span> <span class="t-hi">restore</span> loaded saved release v${nextVersion} (sha ${nextSha}, current secrets)`);

        at(1, () => {
          pushLine(`<span class="t-dim">02</span> <span class="t-hi">start</span>   started ${nextSlot} slot on :${nextPort}`);
        });

        at(2, () => {
          colIngress.className = 'host-col is-lit-green';
          pushLine(`<span class="t-dim">03</span> <span class="t-hi">health</span>  GET :${nextPort}/healthz → 200 OK (188ms)`);
        });

        at(3, () => {
          state.liveSlot = nextSlot;
          state.version = nextVersion;
          setLiveSlot(targetRow, targetVer, nextSlot, nextPort, nextLabel);
          setIdleSlot(prevRow, prevVer, nextSlot === 'blue' ? 'green' : 'blue', prevPort, 'drained');
          setRoute(nextSlot);
          colRuntime.className = 'host-col';
          colIngress.className = 'host-col';
          builderState.textContent = 'staging: empty';
          pushLine(`<span class="t-ok">✓</span>  <span class="t-hi">Rolled back billing</span> (<span class="${nextSlot === 'blue' ? 't-blue' : 't-ok'}">slot=${nextSlot} port=${nextPort}</span>, old :${prevPort} stopped, 0.51s)`);
          state.busy = false;
          btnDeploy.textContent = `Deploy v${state.version + 1}`;
          btnDeploy.disabled = false;
          btnRollback.disabled = false;
        });
        return;
      }

      colBuilder.className = 'host-col is-lit';
      builderState.className = 'col-state is-warn';
      builderState.textContent = `building v${nextVersion}`;
      pushLine(`<span class="t-dim">01</span> <span class="t-hi">sync</span>    uploaded 2 changed files over SSH (65ms)`);

      at(1, () => {
        pushLine(`<span class="t-dim">02</span> <span class="t-hi">build</span>   rebuilt image on host with cached layers (590ms)`);
      });

      at(2, () => {
        colBuilder.className = 'host-col';
        colRuntime.className = 'host-col is-lit';
        builderState.className = 'col-state';
        builderState.textContent = 'staging: cleaned';
        setStagingSlot(targetRow, targetVer, nextSlot, nextPort, nextLabel);
        pushLine(`<span class="t-dim">03</span> <span class="t-hi">load</span>    imported new layer into app runtime, cleaned stage (171ms)`);
      });

      at(3, () => {
        pushLine(`<span class="t-dim">04</span> <span class="t-hi">health</span>  GET :${nextPort}/healthz → 200 OK (254ms)`);
      });

      at(4, () => {
        colRuntime.className = 'host-col';
        colIngress.className = 'host-col is-lit-green';
        setRoute(nextSlot);
        pushLine(`<span class="t-dim">05</span> <span class="t-hi">cutover</span> switched HTTPS route to :${nextPort}, stopped old :${prevPort} (282ms)`);
      });

      at(5, () => {
        state.liveSlot = nextSlot;
        state.version = nextVersion;
        setLiveSlot(targetRow, targetVer, nextSlot, nextPort, nextLabel);
        setIdleSlot(prevRow, prevVer, nextSlot === 'blue' ? 'green' : 'blue', prevPort, 'standby');
        colIngress.className = 'host-col';
        builderState.textContent = 'staging: empty';
        pushLine(`<span class="t-ok">✓</span>  <span class="t-hi">Deployed billing</span> (<span class="${nextSlot === 'blue' ? 't-blue' : 't-ok'}">slot=${nextSlot} port=${nextPort}</span>, total=1.36s)`);
        state.busy = false;
        btnDeploy.textContent = `Deploy v${state.version + 1}`;
        btnDeploy.disabled = false;
        btnRollback.disabled = false;
      });
    };

    btnDeploy.addEventListener('click', () => runTransition('deploy'));
    btnRollback.addEventListener('click', () => runTransition('rollback'));
  }

  // ── 3. Interactive CLI Accordion + Synchronized Artifact ─────
  const artifactFile = el('artifact-file');
  const artifactMeta = el('artifact-meta');
  const artifactPre = el('artifact-pre');
  const stepEls = [...document.querySelectorAll('#cli-steps .step')];

  if (artifactFile && artifactPre && stepEls.length) {
    const artifacts = {
      manifest: {
        file: 'sublet.toml',
        meta: 'app manifest',
        html: `<span class="tok-c"># Committed alongside your application code</span>
app = <span class="tok-s">"billing"</span>

<span class="tok-k">[[routes]]</span>
port    = 3000
domains = [<span class="tok-s">"billing.example.com"</span>]

<span class="tok-k">[deploy]</span>
strategy = <span class="tok-s">"blue-green"</span>   <span class="tok-c"># or "recreate" for SQLite</span>
release  = <span class="tok-s">"./bin/migrate up"</span>

<span class="tok-k">[web]</span>
healthcheck = <span class="tok-s">"/healthz"</span>
volumes     = [<span class="tok-s">"invoices:/var/data/invoices"</span>]

<span class="tok-k">[workers.webhooks]</span>
command = <span class="tok-s">"./bin/billing-worker"</span>

<span class="tok-k">[cron.reconcile]</span>
schedule = <span class="tok-s">"0 3 * * *"</span>
command  = <span class="tok-s">"./bin/reconcile-ledger"</span>

<span class="tok-k">[addons.redis]</span>
image = <span class="tok-s">"docker.io/library/redis:7-alpine"</span>`
      },
      secrets: {
        file: 'sublet secret ls -a billing',
        meta: 'versioned · non-echoing',
        html: `<span class="tok-c">KEY                STATE              PODMAN SECRET</span>
DATABASE_URL       <span class="tok-s">deployed</span>           billing_DATABASE_URL_9a4c1e0b
STRIPE_SECRET_KEY  <span class="tok-w">staged (updated)</span>   billing_STRIPE_SECRET_KEY_2f81d0a3
WEBHOOK_SIGNING    <span class="tok-s">deployed</span>           billing_WEBHOOK_SIGNING_7c09b4e1
LEGACY_TOKEN       <span class="tok-c">staged (removed)</span>   <span class="tok-c">pruned after next deploy</span>

<span class="tok-c"># Staged secrets stay untouched on running units until cutover.</span>
<span class="tok-c"># Values are verified by SHA-256 digest and never printed in CLI or MCP.</span>`
      },
      rollback: {
        file: '/var/lib/sublet/apps/billing/releases/rel_041/release.json',
        meta: 'immutable snapshot',
        html: `{
  <span class="tok-k">"id"</span>: <span class="tok-s">"rel_041"</span>,
  <span class="tok-k">"created_at"</span>: <span class="tok-s">"2026-12-06T14:22:09Z"</span>,
  <span class="tok-k">"slot"</span>: <span class="tok-s">"blue"</span>,
  <span class="tok-k">"image"</span>: <span class="tok-s">"localhost/sublet-billing:8a3f1c"</span>,
  <span class="tok-k">"strategy"</span>: <span class="tok-s">"blue-green"</span>,
  <span class="tok-k">"deployed_secrets"</span>: {
    <span class="tok-k">"DATABASE_URL"</span>: <span class="tok-s">"billing_DATABASE_URL_9a4c1e0b"</span>,
    <span class="tok-k">"WEBHOOK_SIGNING"</span>: <span class="tok-s">"billing_WEBHOOK_SIGNING_7c09b4e1"</span>
  },
  <span class="tok-k">"release_hook_skipped"</span>: <span class="tok-s">true</span>
}`
      },
      history: {
        file: 'sublet history -a billing --json',
        meta: 'wide event',
        html: `{
  <span class="tok-k">"op"</span>: <span class="tok-s">"deploy"</span>,
  <span class="tok-k">"app"</span>: <span class="tok-s">"billing"</span>,
  <span class="tok-k">"strategy"</span>: <span class="tok-s">"blue-green"</span>,
  <span class="tok-k">"from_slot"</span>: <span class="tok-s">"green"</span>,
  <span class="tok-k">"to_slot"</span>: <span class="tok-s">"blue"</span>,
  <span class="tok-k">"port"</span>: 18002,
  <span class="tok-k">"duration_ms"</span>: 1357,
  <span class="tok-k">"phases_ms"</span>: {
    <span class="tok-k">"rsync"</span>: 65,
    <span class="tok-k">"build"</span>: 590,
    <span class="tok-k">"stage_transfer"</span>: 171,
    <span class="tok-k">"daemon_reload"</span>: 76,
    <span class="tok-k">"healthcheck"</span>: 254,
    <span class="tok-k">"drain"</span>: 282
  },
  <span class="tok-k">"durability"</span>: <span class="tok-s">"fsynced"</span>
}`
      },
      mcp: {
        file: 'sublet mcp · tool call: sublet_status',
        meta: 'stdio JSON-RPC · secret-free',
        html: `<span class="tok-c">// Agent calls read-only MCP tool: sublet_status({})</span>
[
  {
    <span class="tok-k">"app"</span>: <span class="tok-s">"billing"</span>,
    <span class="tok-k">"status"</span>: <span class="tok-s">"running"</span>,
    <span class="tok-k">"live_state"</span>: <span class="tok-s">"active"</span>,
    <span class="tok-k">"active_slot"</span>: <span class="tok-s">"blue"</span>,
    <span class="tok-k">"active_ports"</span>: { <span class="tok-k">"3000"</span>: 18002 },
    <span class="tok-k">"maintenance"</span>: false,
    <span class="tok-k">"secret_keys"</span>: [<span class="tok-s">"DATABASE_URL"</span>, <span class="tok-s">"STRIPE_SECRET_KEY"</span>],
    <span class="tok-k">"pending_secrets"</span>: 1
  }
]

<span class="tok-c">// Other MCP tools: sublet_diagnose, sublet_logs, sublet_history,</span>
<span class="tok-c">// sublet_secret_ls, sublet_rollback, sublet_maintenance, sublet_doctor</span>`
      },
      doctor: {
        file: 'sudo sublet doctor --probe',
        meta: 'live host probes',
        html: `<span class="tok-s">PASS</span>  users        5 accounts present; linger enabled for builder &amp; runtime
<span class="tok-s">PASS</span>  subuid       sublet-runtime pool 65,536,000 IDs (1,000 slices)
<span class="tok-s">PASS</span>  cgroup-v2    Delegate=cpu cpuset io memory pids active
<span class="tok-s">PASS</span>  overlayfs    sublet-builder native kernel overlayfs verified
<span class="tok-s">PASS</span>  nftables     table inet sublet_egress blocks RFC1918, CGNAT, 169.254.1.2
<span class="tok-s">PASS</span>  apparmor     userns active + sublet-podman-signal drop-in loaded
<span class="tok-s">PASS</span>  traefik      sublet-api :18000 healthy · sublet-internal :17443 active
<span class="tok-s">PASS</span>  egress       sublet-egress.service active · uidmap.json inode valid

<span class="tok-c">8 passed, 0 warnings, 0 failures</span>`
      }
    };

    const selectStep = (key) => {
      const data = artifacts[key];
      if (!data) return;
      stepEls.forEach((step) => {
        const open = step.dataset.step === key;
        step.classList.toggle('is-open', open);
        step.querySelector('.step-btn').setAttribute('aria-expanded', String(open));
        step.querySelector('.step-caret').textContent = open ? '⌄' : '›';
      });
      artifactFile.textContent = data.file;
      artifactMeta.textContent = data.meta;
      artifactPre.innerHTML = data.html;
    };

    stepEls.forEach((step) => {
      step.querySelector('.step-btn').addEventListener('click', () => selectStep(step.dataset.step));
    });
    selectStep('manifest');
  }

  // ── 4. Egress Mode Tabs ──────────────────────────────────────
  const egressTrace = el('egress-trace');
  const egressTabs = [...document.querySelectorAll('.egress-tab')];
  if (egressTrace && egressTabs.length) {
    const egressViews = {
      tls: `
        <div class="trace-row">
          <span class="trace-verdict allow">ALLOW</span>
          <div>
            <span class="trace-target">billing → auth.example.com:443</span>
            <span class="trace-detail">Forwarded via host-managed socket. Sublet verifies the calling app's Linux UID and checks the TLS hostname without decrypting traffic.</span>
          </div>
        </div>
        <div class="trace-row">
          <span class="trace-verdict reject">BLOCKED</span>
          <div>
            <span class="trace-target">billing → 192.168.10.20:22 or host SSH</span>
            <span class="trace-detail">Rejected by host firewall rules for all running apps.</span>
          </div>
        </div>`,
      tcp: `
        <div class="trace-row">
          <span class="trace-verdict allow">ALLOW</span>
          <div>
            <span class="trace-target">billing → shared-pg:5432</span>
            <span class="trace-detail">Forwarded over a dedicated Unix socket mounted only into billing and verified by caller UID.</span>
          </div>
        </div>
        <div class="trace-row">
          <span class="trace-verdict reject">BLOCKED</span>
          <div>
            <span class="trace-target">other-app → shared-pg:5432</span>
            <span class="trace-detail">No socket mounted and not in allow_apps. Direct LAN packets stay blocked.</span>
          </div>
        </div>`
    };

    egressTabs.forEach((tab) => {
      tab.addEventListener('click', () => {
        const mode = tab.dataset.egress;
        egressTabs.forEach((t) => {
          const active = t === tab;
          t.classList.toggle('is-active', active);
          t.setAttribute('aria-selected', String(active));
        });
        egressTrace.innerHTML = egressViews[mode];
      });
    });
  }
})();
