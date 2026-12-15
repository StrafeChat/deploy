# Dependency advisory triage

What `npm audit` still reports on the release-readiness candidates, why each item is
acceptable to ship, and what would make us revisit it. Everything listed is **moderate**; each
repository's CI gate is `npm audit --audit-level=high`, which none of them trips. Checked
2026-12-15.

A fix is taken wherever a patched version satisfies the dependent's range (or an override can
supply one without breaking the dependent). What is left below has no such version.

## Fixed (for the record)

| Repo | Advisory | How |
|---|---|---|
| mobile | minimatch GHSA-g3hv-75wg-m249, GHSA-c859-jr93-m5j4 | `overrides["@expo/fingerprint"].minimatch = ^11.0.13` (was 10.2.6) |
| mobile | glob GHSA-c6wh-w8c3-cv3g | scoped `glob ^14.0.9` for `@jest/reporters`, `jest-config`, `jest-runtime`, `test-exclude` (were glob 7.2.3); they only call `glob.sync`, which 14 keeps. The 1500 tests still pass |
| desktop/electron | minimatch (both) | scoped overrides under `app-builder-lib`: its own and `@electron/universal`'s minimatch go to 11.0.13; `dir-compare` and `filelist`, which sit below them and are not affected, are pinned back to their own 3.1.5 / 5.1.9 so the override does not change their API |
| strafe.js | none to fix | the other minimatch copies were already 11.0.13 |

## Remaining

### 1. css-what (mobile) - GHSA-4x64-245j-54h4, GHSA-2xp8-p559-r942, GHSA-9j36-46c5-8qff

- **Path:** `react-native-svg@15.15.4 > css-select@5.2.2 > css-what@6.2.2`.
- **Shipped or dev:** present in the app bundle, because react-native-svg's entry imports its
  XML/CSS helpers.
- **Why no fix:** the patched line is css-what 8.1.0, which is ESM-only; css-select 5 loads it
  with `require` and pins `^6.1.0`. Only css-select 7 takes it (css-select 6 uses css-what 7, still
  affected), while react-native-svg depends on css-select `^5.1.0` in 15.15.4 and in the
  newest release, 15.16.2. Forcing css-what 8 under css-select 5 breaks Metro's CJS
  resolution.
- **Reachability:** the vulnerable code is css-what's selector parser/serializer, called by
  css-select only from react-native-svg's `SvgXml` / `SvgCss` / `SvgUri` style inlining
  (`src/css/css.tsx`). The app imports react-native-svg in exactly two places, the QR code
  (`src/features/settings/qr.ts`, `components/QrCode.tsx`), which draw primitives such as
  `Svg`, `Rect` and `Path` from locally generated data. Nothing parses SVG markup, and the
  selectors would come from the SVG's own `<style>` element, never from messages, profiles or
  servers. The advisories need an attacker-controlled selector string.
- **Revisit when:** react-native-svg updates css-select/css-what, or the app first renders SVG
  from a string or URL (`SvgXml`, `SvgUri`, `SvgCss`). In that case sanitize the markup or
  stop using the CSS path before shipping it.

### 2. glob 7.2.3 (desktop/electron) - GHSA-c6wh-w8c3-cv3g

- **Path:** `electron-builder@26.18.0 > app-builder-lib > @electron/asar@3.4.1 > glob@7.2.3`;
  also `electron-builder-squirrel-windows > electron-winstaller > temp > rimraf@2.6.3 > glob@7.2.3`.
- **Shipped or dev:** build tooling only. `electron-builder` is a `devDependency` of the
  Linux shell and is not in the AppImage, deb or rpm. The squirrel/rimraf chain is the Windows
  Squirrel packager, which the Linux build never loads (Windows ships from Tauri).
- **Why no fix:** `app-builder-lib` pins `@electron/asar` exactly at 3.4.1, which calls
  `promisify(glob)`, glob's callback API. glob 14 is promise-only, so an override breaks
  packaging. `@electron/asar` 4 is ESM-only and needs Node 22.12, and `app-builder-lib` still
  `require`s it.
- **Reachability:** the bug is an `ignore` pattern bypassed when the glob's `root`/`cwd` has
  braces in its path. `asar` globs the project's own staging directory with patterns it
  builds itself, in CI or on a developer machine. No untrusted input reaches it, and the
  output is not code that runs for users.
- **Revisit when:** electron-builder moves to `@electron/asar` 4 or a glob-14-compatible asar,
  or the Electron shell is built somewhere whose path contains `{`.

### 3. minimatch 10.2.6 (strafe.js) - GHSA-g3hv-75wg-m249, GHSA-c859-jr93-m5j4

- **Path:** `typedoc@0.28.20 > minimatch@10.2.6` (pinned by `overrides.typedoc.minimatch`).
- **Shipped or dev:** development only. TypeDoc builds the API reference (`npm run
  docs:api`) and is a `devDependency`; the published `@strafechat/strafe.js` package has no
  minimatch dependency.
- **Why no fix:** TypeDoc 0.28.20 is the latest release and calls `Minimatch.matchOne`
  (`dist/node-utils.js`, the glob walker), which minimatch 11 removed. Forcing 11.0.13
  breaks the docs build, as found in `Patch dev dependencies flagged by Dependabot`.
- **Reachability:** TypeDoc matches only the patterns in this repository's `typedoc.json`
  (entry points and `exclude`). They are authored by us and are fixed; no network or user
  input reaches them, and a pathological pattern would stall a docs build, not a user.
- **Revisit when:** TypeDoc releases a version that supports minimatch 11, then drop the
  `typedoc` override.

## Unchanged and clean

- `desktop/web` (the web client submodule) and the web client itself report 0 advisories.
- `cargo audit` for the Tauri shell is part of desktop CI and is not covered here.
