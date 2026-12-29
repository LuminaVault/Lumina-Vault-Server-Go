# Handoff: LuminaVault server, web and iPhone

> Written 2026-12-29, at server `main` = `e643a771`, web `main` = `b2fc3902`, iPhone `main` = `d16cc20`. This is a snapshot: check `git log` for what changed since, and update it when you hand over again. This repo is public, so nothing private goes in here.

## Where to look first

The work list is **not in this repo**. Every ticket is an issue in the private repo `LuminaVault/LuminaVaultInfra`, and tracking issue #919 lists them all in order, with a checkbox each and the rules for picking one. Tick it there. The boxes below are only what is open right now.

This one file covers three code repos:

| Repo | What it is | A merge to `main` |
|---|---|---|
| `Lumina-Vault-Server-Go` | The API, in Go | Reaches staging by itself. Production needs a promotion pull request in the infra repo, merged by the owner |
| `LuminaVaultWebApp` | The web app, SvelteKit on Cloudflare | Reaches staging by itself. Production is the `Deploy` workflow with `deploy_production=true` |
| `LuminaVaultClient` | The iPhone app, SwiftUI | Nothing for users. Only P0 fixes are merged until 1.0 is approved, and each needs the owner's yes |

`LuminaVaultShared` holds the types and the guided-start contract that iPhone and web share. `LuminaVaultServer` (Swift) is archived; do not work there.

## Where it stands

- No pull request is open in these repos.
- The first group of tickets, "P0, fix first", has 21 tickets. Nine are closed.
- Nothing in P1 to P9 has started.
- Server #230 and #231 are on `main` and not yet in production.

### Tested, and not

- All nine checks passed on #230 and on #231, including the comparison with the old Swift server. The combined `main` was still being checked when this was written.
- Chat sources with line numbers (#229) and properties after an edit (web #190) were checked by hand in production.
- **Not checked by hand yet:** #230 and #231 in production.
- **Never done:** web dictation with a real recording in Chrome and in Safari, and an import of a real Notion export.
- **Staging cannot prove AI answers.** It runs a stub model and has no public address.

## Next steps

In this order. The number is the issue in the infra repo.

- [ ] #1043 and #1044: check staging, promote #230 and #231, then check production. Old briefs must leave the top of Memories, and chat must not call a new note "legacy".
- [ ] #1010: after 07:00 UTC, check that the daily brief ran and arrived, then close.
- [ ] #924: the owner tries web dictation in Chrome and in Safari, then close.
- [ ] #1011: the owner runs the count from the issue. The repair itself waits for their yes.
- [ ] #922: analyse links inside an import (server). Free to start.
- [ ] #1012: opening the web app without a connection (web). Free to start.
- [ ] #927, #929, #930, #931: iPhone fixes. Build on branches and ask before merging.
- [ ] P1 to P9: 77 tickets. Take them in the order of #919.

### Blocked

- [ ] #928, email: the owner creates the mail account and key.
- [ ] #1002, Notion import: the owner provides a real export.
- [ ] #1000 and #1001, desktop: need a Windows and Linux laptop, and first users.
- [ ] #966, math and diagrams: only if the web bundle has room.

## Set up a laptop

The repos sit beside each other under these names, because scripts and docs use the paths:

```sh
mkdir lumina && cd lumina
gh repo clone LuminaVault/Lumina-Vault-Server-Go LuminaVaultServerV2
gh repo clone LuminaVault/LuminaVaultWebApp
gh repo clone LuminaVault/LuminaVaultClient
gh repo clone LuminaVault/LuminaVaultShared
gh repo clone LuminaVault/LuminaVaultCollection
```

You also need read access to `LuminaVaultInfra` for the tickets. No real API key is needed for any test, and none may be used.

**Server.** Go 1.27.5, golangci-lint v2.15.0 and Docker, which the database tests start by themselves.

```sh
make build
make check     # lint, all tests, known vulnerabilities
make gen       # after changing api/openapi.yaml or a query
```

**Web.** Use bun; the README still says npm in places.

```sh
bun install
cp .env.example .env     # the build fails without it
bun run check && bun run lint
bunx vitest run --project server
bun run build
bunx playwright test     # needs Playwright's Chromium
```

`bun run gen:api` and `bun run gen:api:go` read the spec from `../LuminaVaultServerV2`, so update that checkout first.

**iPhone.** CI uses Xcode 26.4. Open `LuminaVaultClient.xcodeproj`, let it resolve packages, pick a simulator. Read `AGENTS.md` first.

## Traps

- **"Closes" closes too early.** A merge closes the ticket before the change is live. Reopen it until production is checked.
- **The next migration is `00020`.** Migrations only add: the old image must still boot on the new schema.
- **A new route** goes `api/openapi.yaml`, then the module's `oapi-codegen.yaml`, then `make gen`.
- **Haiku 5.5 refuses** `temperature`, `top_p`, `top_k` and a prefilled answer with a 400. Do not add them back.
- **Differences from Swift** go in `docs/migration/cutover-log.md`, in the same pull request.
- **After a web deploy**, Cloudflare needs up to a minute to spread the files. Check that you test the new version.
- **The web bundle is close to its limit**, and lazy chunks count. P1.1 (#932) frees space, so most editor tickets wait for it.
- **Three `RecapDialog` browser tests** failed on one Mac on an unchanged `main` and pass in CI.
- **Read live settings from the infra repo on GitHub**, not from an old local copy.
- **Many old local branches show as unmerged.** Pull requests are squashed, so git cannot tell. Look for the pull request before assuming work was lost.

## Ground rules

- Ask the owner before merging, promoting or deploying.
- One ticket, one repo, one pull request. Start from `origin/main` in a new worktree.
- A ticket adds no new tab, sidebar item or top-level button. It names the screen it belongs to.
- Notes stay plain Markdown. AI never changes a note's text without the person accepting it.
- These repos are public: no plans, unfixed weaknesses, secrets or private infrastructure in commits and pull requests.
