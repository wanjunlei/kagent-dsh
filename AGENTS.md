# DSH kagent adapter

- DSH adapts to unmodified official kagent UI/API/Controller/CRD/SDK; no platform fork. Scope and architecture: docs/design.md.
- Keep the bounded three-category scope. The current adaptation is based on DeepSeek; whether other models work correctly is unknown. No automatic provider/protocol expansion; outputSchema and equivalent strict schemas remain unsupported.
- Never put credentials in source, fixtures, commands or reports; use existing Secret references.
- Native session/files/checkpoints live in Actor /data. Idle suspension is automatic; release checks require durable VOLUMES and original Task/Context/native identity.
- Keep process boundaries: runtime/plugins are DSH entrypoints, modules imported code, helpers independent Node programs, converters Python. Resolve resources through internal/adapter/runtime_layout.go; source identity uses scripts/source_manifest.py.
- Local check/test/build and complete native/image checks are separate from actual Actor/model/UI release acceptance. Skipped/subset checks are not full proof. Preserve upstream sources, lockfiles and notices. Generated reports stay in ignored build/result directories.
- Maintain two project documents: README.md for workflows and docs/design.md for architecture, behavior/scope, design choices and configuration. Update these instead of adding progress/checklist duplicates. Keep third-party docs and the fixtures used by active tests.

- Keep deploy/ limited to the image dependency downloader/lock, reusable manifests in examples/. Do not add one-off release scripts or generated environment manifests to the source tree.

- Do not commit historical acceptance records or old PoC tooling. Keep tests/node and the Go tests/fixtures next to internal/adapter. Match verification effort to the change: documentation/references need only relevant syntax/link checks.

- Ordinary adapter configuration exposes only native tool approval, BYO compaction and turn timeout. Consume kagent compiled configuration for platform fields; use image/internal defaults otherwise. Questions default to enabled. Keep existing advanced overrides for special deployments without expanding the ordinary configuration section.
