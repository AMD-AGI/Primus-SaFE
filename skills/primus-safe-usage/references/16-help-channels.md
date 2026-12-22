# Help channels: not clearly stated in the docs

Source: https://amd-agi.github.io/Primus-SaFE/contributing/ (docs-site, as-of 2026-12-18)
Source: https://amd-agi.github.io/Primus-SaFE/administration/manage-users/ (docs-site, as-of 2026-12-18)
Source: code paths in the entries are Primus-SaFE@a852724ed (origin/main); as-of 2026-12-18
Marks: doc = stated in the SaFE docs (docs-site or SaFE/docs/apis); code = found only in code (not in the docs); unconfirmed = inferred or not verified on a cluster. For unconfirmed items answer "inferred from code, not confirmed", never as a conclusion.

## Answer notes

- The repository and docs do not state a help channel, an on-call owner, or a fault/maintenance notification channel. Do not invent channel names; until confirmed, answer "the documentation does not state this" and suggest asking the administrator of your own workspace first (workspace configuration, members, priority); for nodes, clusters, users and roles, contact a system-admin.

## Entries

### [g4-20] Where do I get help, and from whom, when I cannot figure out SaFE or a workload misbehaves?
Mark: unconfirmed | docs-site: not covered
Source: Primus-SaFE@a852724ed: docs-site/docusaurus.config.ts:113-127; docs-site/docs/contributing.md:6-12; docs-site/docs/administration/manage-users.md:73-85; SaFE/charts/primus-safe/values.yaml:216; Web/apps/safe/src/pages/NoAccess/NoAccessPage.vue:7-28
Doc: https://amd-agi.github.io/Primus-SaFE/contributing/ https://amd-agi.github.io/Primus-SaFE/administration/manage-users/

Not stated. The repository and docs contain only: 1) the GitHub Issues link in the docs-site footer (the open-source repository AMD-AGI/Primus-SaFE), and CONTRIBUTING points to the issues and PRs of the same repository; this is aimed at open-source contributors and is not a support channel; 2) the deployment config console.access_contact, shown only on the "no permissions yet" page, with the default text "Please contact an administrator to get access"; "Ask the platform team in #help" in the administrator docs is only an example, not a real channel; 3) the console has no help, documentation or feedback entry. The division of responsibility that can be stated (code): workspace configuration, members and priority go to the manager (workspace-admin) of that workspace; nodes, clusters, users and roles go to a system-admin. The name of a help channel, on-call owners and the channel for fault and maintenance notices are not in the repository or docs [unconfirmed]; until they are confirmed, answer "the documentation does not state this" and suggest asking the administrator of your own workspace first.
