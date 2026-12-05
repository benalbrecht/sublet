# Documentation Index

| Document | Purpose |
| :--- | :--- |
| [`SPEC.md`](./SPEC.md) | Normative behavioral contract: lifecycle, state and secrets, manifest and Quadlet semantics, security and diagnostics. The source of truth. Update it together with behavior changes. |
| [`ARCHITECTURE.md`](./ARCHITECTURE.md) | Architecture, privilege separation, threat model, manifest sketch, package layout and shipped-phase history. |
| [`ROADMAP.md`](./ROADMAP.md) | Open work only. |
| [`HOST_SETUP.md`](./HOST_SETUP.md) | Day-0 host setup, dual-account SSH bootstrap, Traefik TLS, and a day-2 recovery cheat sheet. |
| [`../TESTING.md`](../TESTING.md) | Three-tier, packaging and soak testing strategy. |
| [`SOAK_SPEC.md`](./SOAK_SPEC.md) | Soak suite and fleet runner contract. |
| [`RELIABILITY_LEDGER.md`](./RELIABILITY_LEDGER.md) | Incidents found by the soak fleet, with root causes, fixes and regression guards. |
| [`VERIFICATION_PLAN.md`](./VERIFICATION_PLAN.md) | Verification proposals: rely-guarantee, translation validation, stuttering simulation, linearizability. Sections 1–3 are implemented. |
| [`LINEARIZABILITY_PLAN.md`](./LINEARIZABILITY_PLAN.md) | In-progress implementation plan for the linearizability checker. |
| [`COMPARISON.md`](./COMPARISON.md) | Architecture and isolation comparison with other PaaS and runtime options. |
| [`UX_COMPARISON.md`](./UX_COMPARISON.md) | Operator-facing UX comparison with Dokku, Kamal, Coolify and similar tools. |
| [`archive/`](./archive/) | Completed plans and point-in-time reviews, kept for history. They are not kept current. |

`docs/launch/` holds local, gitignored launch drafts.
