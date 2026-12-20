# Contributing to MGU LocalSend

Thank you for your interest in improving MGU LocalSend.

## Repository Layout

- `daemon/` — Go service (`mgu-localsend`), systemd unit files, and `component.json`.
- `client/mgu_localsend_client.js` — Zero-dependency Node 8 IPC client for third-party iDrive apps.
- `apps/localsend/` — Standalone BMW iDrive 7 OAP app (`app.json`, `main.js`, `ui_controller.js`, `lib/`, `local_files.js`, and a byte-identical copy of `mgu_localsend_client.js`).
- `vendor/mgu-kit/` — Shared BMW iDrive 7 OAP build and runtime kit (`chyiz/mgu-kit`).
- `test/` — Node unit tests (`test_client.js`, `test_app.js`) and cross-language integration test (`test_integration.js`).
- `docs/IPC.md` — Public Unix-socket IPC contract.

## Target Runtime Constraints

- **BMW iDrive 7 OAP apps run on Node.js 8.16.2 (`ES2017`).**
  - Do **not** use optional chaining (`?.`), nullish coalescing (`??`), object spread (`{...a}`), `fs.rmSync`, `fs.mkdirSync(..., { recursive: true })`, `Object.fromEntries`, or `Array.prototype.flat`.
  - Every JS file in `apps/localsend/`, `client/`, and `test/` must pass `vendor/mgu-kit/tools/check_es2017.js` and run cleanly on Node 8.16.2.
- **BMW MGU service runs on Linux 4.14 (`amd64`) with systemd 237.**
  - Build the service binary with `-tags headless` (`CGO_ENABLED=0 GOOS=linux GOARCH=amd64`) so zero terminal UI dependencies are linked.
  - Keep `client/mgu_localsend_client.js` and `apps/localsend/mgu_localsend_client.js` byte-identical (enforced by `test/test_client.js`).

## Local Development & Prototyping

For cross-repo work against a local `mgu-kit` checkout without updating the submodule commit on every edit, set `MGU_KIT_DIR`:

```sh
MGU_KIT_DIR=../mgu-kit python3 scripts/build_app.py --omit-sdk localsend
```

## Build & Verification Commands

```sh
# Go formatting, static checks, and race tests (both default and headless tags)
gofmt -l daemon
go -C daemon vet ./...
go -C daemon vet -tags headless ./...
go -C daemon test -v -race ./...
go -C daemon test -tags headless -v -race ./...

# Build host and target headless daemon binaries
make -C daemon host
make -C daemon target

# JS unit tests + cross-language Go <-> JS integration test
npm run test:js
MGU_LOCALSEND_BIN="$PWD/daemon/build/host/mgu-localsend" npm run test:integration

# Package app & tool artifacts and run ES2017 gate
python3 scripts/build_app.py --omit-sdk localsend
node vendor/mgu-kit/tools/check_es2017.js apps/localsend/*.js apps/localsend/lib/*.js apps/localsend/lib/views/*.js client/*.js test/*.js dist/localsend/source/javascript/kit/*.js
node scripts/pack_tool.js
```

## Component Versioning

`mgu-localsend` (MGU Store `tool`, versioned in `daemon/component.json`) and `localsend` (MGU Store `app`, versioned in `apps/localsend/app.json` and root `package.json`) are independent components with their own semantic versions. When an app change relies on a newer daemon IPC contract or feature, bump `requires.mgu-localsend` in `apps/localsend/app.json` together with `MIN_DAEMON_VERSION` / `MIN_DAEMON_API` in `apps/localsend/ui_controller.js`.

## Working with the `localgo` Fork

`daemon/go.mod` points `github.com/bethropolis/localgo` to [`github.com/chyiz/localgo`](https://github.com/chyiz/localgo) (`mgu` branch). Keep protocol enhancements isolated in focused, tested commits on `chyiz/localgo`, verify both `go test -race ./...` and `go test -tags headless -race ./...`, and update the pinned commit in `daemon/go.mod`.

## Commit Guidelines

- Keep each commit focused on a single verified change (separate bug fixes, features, and pure move/refactor commits).
- Run the full relevant test suite and ES2017 check before opening a pull request.
- Keep all end-user iDrive UI copy clear and free of internal protocol or system jargon.
