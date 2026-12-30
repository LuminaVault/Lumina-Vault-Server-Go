# Handoff: LuminaVault server, web and iPhone

> Written 2026-12-30, at server `main` = `f69470c3`, web `main` = `b2fc3902`, iPhone `main` = `68419ba4`. This is a snapshot: check `git log` for what changed since, and update it when you hand over again. This repo is public, so nothing private goes in here.

## Where to look first

The work list is **not in this repo**. Every ticket is an issue in the private repo `LuminaVault/LuminaVaultInfra`, and tracking issue #919 lists them all in order, with a checkbox each and the rules for picking one. Tick it there. The boxes below are only what is open right now.

This one file covers three code repos:

| Repo | What it is | A merge to `main` |
|---|---|---|
| `Lumina-Vault-Server-Go` | The API, in Go | Reaches staging by itself. Production needs a promotion pull request in the infra repo, merged by the owner |
| `LuminaVaultWebApp` | The web app, SvelteKit on Cloudflare | Reaches staging by itself. Production is the `Deploy` workflow with `deploy_production=true` |
| `LuminaVaultClient` | The iPhone app, SwiftUI | Uploads a TestFlight build by itself once its tests pass. The App Store is separate. Only P0 fixes are merged until 1.0 is approved, and each needs the owner's yes |

`LuminaVaultShared` holds the types and the guided-start contract that iPhone and web share. `LuminaVaultServer` (Swift) is archived; do not work there.

## Where it stands

- Three iPhone pull requests are open: #288, #289 and #290. Merge #289 before or together with #290.
- The first group of tickets, "P0, fix first", has 27 tickets. Fifteen are closed.
- Nothing in P1 to P9 has started.
- Production runs everything on `main`, in the server and the web app.
- TestFlight build 244 has the iPhone fixes up to #286.

### Tested, and not

- CI is green on server `main` at `e643a771`; only this file changed after it.
- Checked by hand in production: chat sources with line numbers (#229), old briefs (#230), the source label in chat (#231) and properties after an edit (web #190).
- **Never done:** web dictation with a real recording in Chrome and in Safari, and an import of a real Notion export.
- **Staging cannot prove AI answers.** It runs a stub model and has no public address.

## Next steps

In this order. The number is the issue in the infra repo.

- [ ] #1010: after 07:00 UTC, check that the daily brief ran and arrived, then close.
- [ ] #924: the owner tries web dictation in Chrome and in Safari, then close.
- [ ] #1011: the owner runs the count from the issue. The repair itself waits for their yes.
- [ ] #922: analyse links inside an import (server). Free to start.
- [ ] #1012: opening the web app without a connection (web). Free to start.
- [ ] #1055, #1057, #1058: the three open iPhone pull requests. After the merge, wait for the tests on `main`, then close.
- [ ] #927, #930, #931: iPhone fixes. Build on branches and ask before merging.
- [ ] P1 to P9: 80 tickets. Take them in the order of #919.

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

On Xcode 27, until #931 is done:

- The package Grape does not build. In your own package checkout, in `Sources/Grape/Gestures/GraphDragGesture.swift`, remove `@inlinable` from the `@State` and public declarations and use `@usableFromInline` for the rest.
- Test helpers written as an `actor` for one of the app's protocols do not compile, so run only the test files you need and leave the full suite to CI. A `@MainActor` class works on both versions.
- Use an iOS 27 simulator. Tests crash on iOS 26.2 because of a Swift bug.
- Run built tests with `xcodebuild test-without-building -xctestrun <file>`; otherwise every package is fetched again.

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
- **A macOS job that fails with "not acquired by Runner" never ran.** GitHub had no machine. Run it again.
- **Format new Swift files** with the repo's `.swiftformat` before pushing. CI fails on an added file that is not formatted.

## Ground rules

- Ask the owner before merging, promoting or deploying.
- One ticket, one repo, one pull request. Start from `origin/main` in a new worktree.
- A ticket adds no new tab, sidebar item or top-level button. It names the screen it belongs to.
- Notes stay plain Markdown. AI never changes a note's text without the person accepting it.
- These repos are public: no plans, unfixed weaknesses, secrets or private infrastructure in commits and pull requests.
