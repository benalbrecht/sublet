# Documentation Index

| Document | Purpose |
| :--- | :--- |
| [`GETTING_STARTED.md`](./GETTING_STARTED.md) | 5-minute app developer quickstart: workstation CLI setup, `config.toml`, `sublet init`, deploy, secrets, and day-2 commands. |
| [`MANIFEST.md`](./MANIFEST.md) | Complete `sublet.toml` reference: `[web]`, `[build]`, `[deploy]`, `[workers]`, `[cron]`, `[addons]`, `[telemetry]`, `[ingress]`, and volumes. |
| [`HOST_SETUP.md`](./HOST_SETUP.md) | Day-0 host setup, dual-account SSH bootstrap, Traefik TLS, and a day-2 recovery cheat sheet. |
| [`SPEC.md`](./SPEC.md) | Normative behavioral contract: lifecycle, state and secrets, manifest and Quadlet semantics, security and diagnostics. The source of truth. Update it together with behavior changes. |
| [`ARCHITECTURE.md`](./ARCHITECTURE.md) | Architecture, privilege separation, manifest sketch, package layout and shipped-phase history. |
| [`THREAT_MODEL.md`](./THREAT_MODEL.md) | Security principals, trust boundaries, compromised-principal blast radius, and explicit non-goals. |
| [`ROADMAP.md`](./ROADMAP.md) | Open work only. |
| [`RELEASING.md`](./RELEASING.md) | Release pipeline, dry runs, Homebrew tap automation, token rotation, and manual formula recovery. |
| [`../TESTING.md`](../TESTING.md) | Three-tier, packaging and soak testing strategy. |
| [`SOAK_SPEC.md`](./SOAK_SPEC.md) | Soak suite and fleet runner contract. |
| [`RELIABILITY_LEDGER.md`](./RELIABILITY_LEDGER.md) | Incidents found by the soak fleet, with root causes, fixes and regression guards. |
| [`VERIFICATION_PLAN.md`](./VERIFICATION_PLAN.md) | Verification proposals: rely-guarantee, translation validation, stuttering simulation, linearizability. Sections 1–3 are implemented. |
| [`LINEARIZABILITY_PLAN.md`](./LINEARIZABILITY_PLAN.md) | In-progress implementation plan for the linearizability checker. |
| [`COMPARISON.md`](./COMPARISON.md) | Architecture and isolation comparison with other PaaS and runtime options. |
| [`UX_COMPARISON.md`](./UX_COMPARISON.md) | Operator-facing UX comparison with Dokku, Kamal, Coolify and similar tools. |
