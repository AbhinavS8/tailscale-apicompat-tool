# gorelease → apicompat: Full Architecture Walkthrough

## Context

`tool/apicompat/` holds a copy of `golang.org/x/exp/cmd/gorelease` (4 files, ~2200 lines).
gorelease does two jobs at once:
1. **API diff:** compare the public API of the checked-out code against a published version.
2. **Semver policy:** suggest or validate the *next version number* based on that diff.

For the Tailscale contribution only job 1 matters: "is the code in my working tree
backwards-compatible with the previous release?". Your diagram (`sample_architecture.png`) keeps the 4-stage pipeline
`runRelease → loadLocalModule → loadDownloadedModule → makeReleaseReport` and drops the
version machinery. That is correct. This document goes through every function and block and
labels each one:

- **KEEP**: needed as-is
- **SIMPLIFY**: needed, but parts of it are about versions
- **DROP**: only serves semver suggestion or validation

## Decisions

- **Opt-in packages:** only packages with a `//apicompat:stable` directive above their `package`
  clause (in base or release) are checked, for both API and JSON. See §11.5.

- **Default base = latest stable version on the Go module proxy.** With no `-base`, always ask
  the proxy (`go list -m -versions`) and pick the highest non-prerelease, non-retracted version.
  The local module cache is **never** used to choose the version. It only avoids re-downloading
  that exact version (`go mod download` takes it from the cache if present, checked against its hash).
  Details in §6.1.
- **Keep `modPathMajor` for now.** `tailscale.com` has no major suffix today, but keeping the
  `SplitPathVersion` call and `CheckPathMajor` costs almost nothing and covers a future v2.
  Its version-only uses (tag prefix, `canVerifyReleaseVersion`) are still dropped.

- **No semver.** Only check backwards compatibility against a base version.
- **No git dependency.** The tool never runs `git`. It checks the developer's local working tree,
  uncommitted changes included. As a result `repoRoot`, `findRepoRoot`, `tryCreateFromVCS`,
  `hasGitUncommittedChanges` and the git branch of `copyModuleToTempDir` are all DROPPED.
  The release side is always built from `modRoot` on disk. The base side comes from the Go
  module proxy (`go mod download`), not from git.

---

## 1. Call graph (what really runs)

```
main()                                         gorelease.go:138
└─ runRelease(ctx, w, dir, args)               gorelease.go:163
   ├─ flag parsing / base-vs-version checks    :166-208   (mostly DROP)
   ├─ findModuleRoot(dir)                      :708
   ├─ findRepoRoot(modRoot)                    :690       (DROP: no git)
   ├─ loadLocalModule(ctx, modRoot, repoRoot, releaseVersion)   :294   ── "release"
   │   ├─ modfile.ParseLax + checkModPath + SplitPathVersion
   │   ├─ tagPrefix / subdirectory checks       :336-382  (DROP)
   │   ├─ copyModuleToTempDir                   :885
   │   │   └─ tryCreateFromVCS → hasGitUncommittedChanges, zip.CreateFromVCS
   │   │      or zip.CreateFromDir; then zip.Unzip
   │   ├─ prepareLoadDir(cached=false)          :1065
   │   │   ├─ collectImportPaths                :1291
   │   │   ├─ `go get -d .`
   │   │   └─ sumsMatchIgnoringPath             :1230
   │   ├─ loadPackages                          :1343  (golang.org/x/tools/go/packages)
   │   ├─ packagesHaveErrors / constructReplaceExcludeDiagnostic
   │   ├─ findSelectedVersion                   :1457  (DROP)
   │   └─ loadRetractions                       :1485  (DROP / optional)
   ├─ base module-path adjustment               :225-245  (SIMPLIFY)
   ├─ loadDownloadedModule(ctx, baseModPath, baseVersion, max)  :463  ── "base"
   │   ├─ inferBaseVersion → loadVersions (proxy)   [maybeFirstVersion DROPPED]
   │   ├─ queryVersion
   │   ├─ downloadModule (`go mod download -json`)
   │   ├─ prepareLoadDir(cached=true)
   │   ├─ loadPackages
   │   └─ existingVersions                      :660  (DROP)
   ├─ makeReleaseReport(ctx, base, release)     :566
   │   ├─ zipPackages                           :1417
   │   ├─ apidiff.Changes(old, new)             ← the actual compatibility engine
   │   ├─ report.addPackage                     report.go:115
   │   └─ canVerifyReleaseVersion → suggestReleaseVersion / validateReleaseVersion (DROP)
   ├─ report.String()                           report.go:58
   └─ report.isSuccessful()                     report.go:358  (MUST CHANGE)
```

**Key insight:** the compatibility check itself is one call to `apidiff.Changes(basePkg.Types,
releasePkg.Types)` (gorelease.go:640). Everything else exists to produce two sets of
type-checked `*packages.Package` values: one for HEAD and one for the base version.

---

## 2. Data model

### `moduleInfo` (gorelease.go:262-284)
| Field | Purpose | Verdict |
|---|---|---|
| `modRoot` | dir containing go.mod (local dir, or module-cache dir for base) | KEEP |
| `repoRoot` | VCS root, used to build the zip from git `HEAD` | DROP (no git) |
| `modPath` | module path from go.mod (`tailscale.com`) | KEEP |
| `version` | release: proposed version; base: resolved version or `"none"` | KEEP for base (print "compared against v1.98.9"); drop for release |
| `versionQuery` | the raw `-base=latest` string, for display | DROP (or keep for nicer output) |
| `versionInferred` | true if base was auto-picked | KEEP (only for "Inferred base version:" message) |
| `highestTransitiveVersion` | detects module depending on a higher version of itself | DROP |
| `modPathMajor` | major-version suffix of the module path (`/v2`, `.v3`), computed by `SplitPathVersion`. `""` for `tailscale.com` today (v0/v1 need no suffix) | KEEP for now: lets the tool handle a future `tailscale.com/v2` and is used by `CheckPathMajor` |
| `tagPrefix` | git tag prefix for submodules | DROP |
| `goModPath`, `goModData` | go.mod location/bytes | KEEP |
| `goSumData` | **never assigned anywhere** (dead field) | DROP |
| `goModFile` | parsed go.mod | KEEP |
| `diagnostics` | non-package problems (missing go.sum entries etc.) | KEEP (optional) |
| `pkgs` | the loaded, type-checked packages | **KEEP: core** |
| `existingVersions` | all published tags, used only by version suggestion/validation | DROP |

### `report` (report.go:19-52)
| Field | Verdict |
|---|---|
| `base`, `release` | KEEP |
| `packages []packageReport` | KEEP: per-package diff |
| `versionInvalid *versionMessage` | DROP |
| `haveCompatibleChanges` | KEEP (informational) |
| `haveIncompatibleChanges` | **KEEP: this is your pass/fail signal** |
| `haveBaseErrors`, `haveReleaseErrors` | KEEP |

### `packageReport` (report.go:388-392): KEEP
Embeds `apidiff.Report` (a list of `Change{Message, Compatible}`) plus the package path and any
load errors on each side.

### `packagePair` (gorelease.go:1408): KEEP. A (base, release) pair; one side is nil when a package was added or removed.

---

## 3. Stage 0: `main` (gorelease.go:138-158), KEEP (rename)

| Lines | What it does |
|---|---|
| 139-140 | Logging prefix `gorelease: ` → rename to `apicompat: ` |
| 141 | Uses the working directory as the starting point |
| 145 | Puts env (`os.Environ()` + `GO111MODULE=on`) into the context under the string key `"env"`. `copyEnv` reads it back for each `go` subprocess. Using a plain string as a context key is bad style (go vet / staticcheck will flag it). Use a typed key, or pass env explicitly. `GO111MODULE=on` is a no-op on modern Go. |
| 146 | Calls `runRelease`, writing to stdout |
| 147-154 | `usageError` → exit 2, other errors → exit 1 via log.Fatal |
| 155-157 | `!success` → exit 1 |

---

## 4. Stage 1: `runRelease` (gorelease.go:163-260)

| Lines | What it does | Verdict |
|---|---|---|
| 166-171 | FlagSet with `-base` and `-version` | KEEP `-base`, DROP `-version` |
| 172-178 | Parse errors and positional args → usageError | KEEP |
| 180-187 | Checks that `-version` is canonical semver with no `+build` metadata | DROP |
| 189-197 | Splits `-base`: `path@ver` → (path, ver); a string that looks like a path (dot before first slash) → path only; anything else → version | KEEP if you want `-base=v1.2.3` / `-base=latest`. SIMPLIFY if comparing against forks is out of scope (just treat it as a version). |
| 198-205 | Checks base < release when both are given | DROP |
| 206-208 | Rejects `path@none` | DROP (or keep if you keep `path@`) |
| 211-215 | `findModuleRoot`, `findRepoRoot` | KEEP `findModuleRoot` (see bug §9.1), DROP `findRepoRoot` (no git) |
| 218-221 | Loads HEAD → `release` | KEEP, without the `releaseVersion` argument |
| 225-245 | Works out `baseModPath`. If the user gave `-base=v1.0.0` but the module is `/v2`, rewrites the path to the v1 module (handles `gopkg.in` too). Otherwise uses `release.modPath` and sets `max = releaseVersion`. | SIMPLIFY to `baseModPath = release.modPath; max = ""` |
| 246-249 | Downloads and loads the base | KEEP |
| 252-255 | Builds the report | KEEP |
| 256-259 | Prints it and returns `isSuccessful()` | KEEP, but change `isSuccessful` (§7) |

---

## 5. Stage 2: `loadLocalModule` (gorelease.go:294-447)

| Lines | What it does | Verdict |
|---|---|---|
| 295-297 | modRoot must be inside repoRoot | DROP (no repoRoot) |
| 300-305 | Starts the `moduleInfo` | KEEP (remove `version`) |
| 307-309 | Warns if the proposed version sorts below pseudo-versions | DROP |
| 311-321 | Reads go.mod, `ParseLax` (ignores replace/exclude), checks for a module directive | KEEP |
| 322-325 | `modPath`, `checkModPath` (friendly errors for bad `/v0`, `/v1`, `/v1.2` suffixes) | KEEP modPath; `checkModPath` is optional (`module.CheckPath` is enough) |
| 326-331 | `SplitPathVersion` → `modPathMajor` (also confirms the path is valid) | KEEP |
| 332-334 | Warns if the `go` directive is missing | optional |
| 336-382 | **Tag-prefix logic** for modules in subdirectories: works out `tagPrefix`, checks that the module path matches the directory, finds go.mod duplicated across `sub/` and `sub/v2/` | DROP. Release-tagging hygiene, not API compatibility. |
| 389-397 | `copyModuleToTempDir`: zips the module the way the proxy would, unzips it to a temp dir, removes it on return | SIMPLIFY: always `zip.CreateFromDir(modRoot)`, so local uncommitted changes are included. Optional: skip the copy and point `prepareLoadDir`'s replace straight at `modRoot`. |
| 398-406 | `prepareLoadDir(..., cached=false)`: builds the synthetic "consumer" module | KEEP |
| 408-412 | `loadPackages`: type-checks everything | **KEEP: core** |
| 414-415 | Adds prepare/load diagnostics | KEEP |
| 416-425 | If packages had errors, adds a hint that replace/exclude directives aren't applied | KEEP (useful: tailscale.com uses `replace` directives) |
| 427-438 | `findSelectedVersion`: finds a module cycle (A→B→A at a higher version) | DROP |
| 440-444 | `loadRetractions`: warns about retracted dependencies (`go list -m -u all`, network-heavy) | DROP (dependency hygiene, not API compat) |

### Helpers used by Stage 2

**`copyModuleToTempDir` (885-942): SIMPLIFY (drop the `repoRoot` parameter)**
- 888-893: fake version `v0.0.0-gorelease` (or `vN.0.0-gorelease`). `x/mod/zip` needs some valid version. Keep; it's internal.
- 895-913: temp zip file plus temp dir, cleaned up on error.
- 915-922: in a repo, tries `tryCreateFromVCS` (zip from `git HEAD`). **DROP.**
- 924-933: otherwise, or as a fallback, `zip.CreateFromDir`. **Make this the only path.**
  It still leaves out nested modules and `vendor/`, and it validates file names/sizes.
- 935-941: unzips into the temp dir and returns it.

**`tryCreateFromVCS` (948-976): DROP (no git)**
- 953-960: **refuses to run if `git status --porcelain` shows anything**, including untracked
  files. Right now `sample_architecture.png` is untracked in your repo, so the tool would fail.
  For a CI/dev tool, consider skipping this check or always using `CreateFromDir`.
- 962: `zip.CreateFromVCS(..., "HEAD", modRel)`: zips the *committed* tree, not your working copy.

**`hasGitUncommittedChanges` (1559-1568): DROP (no git)**

**`prepareLoadDir` (1065-1226): KEEP, the second most important function**
It creates a throwaway module `gorelease-load-module` that *depends on* the target module, so the
target is loaded as a dependency would be: its own replace/exclude directives are ignored.
- 1076-1084: fake version if none/invalid. KEEP; this is how it works with no `-version`.
- 1086-1089: temp dir.
- 1091-1107: writes go.mod: `require modPath version`. For local (non-cached) modules it adds a
  wildcard `replace modPath => modRoot` so the local copy wins even if MVS picks a higher
  version through a cycle. (This comment was added in your copy; it's a real fix.)
- 1108-1115: copies the original `go` directive and `require` lines.
- 1124-1130: copies go.sum.
- 1134-1145: writes `tmp.go` with `import _ "pkg"` for every package (via `collectImportPaths`)
  so `go get` doesn't prune requirements.
- 1148-1153: `go get -d .` fills in missing requirements. `-d` is deprecated and a no-op on
  modern Go; use `go get .` or `go mod tidy`.
- 1156-1203: diffs go.mod before and after `go get`. New requirements → diagnostic "run go mod tidy".
- 1208-1223: (local only) diffs go.sum → "sums are missing" diagnostic.
- *Verdict:* the diagnostics part (1155-1223) is optional hygiene. The scaffolding (1076-1153) is required.

**`sumsMatchIgnoringPath` (1230-1280):** set-equality of go.sum lines, ignoring the module itself. KEEP only if you keep the go.sum diagnostic.

**`collectImportPaths` (1291-1327): KEEP**
Walks the module tree and skips `.x`, `_x`, `testdata`, and **`internal`** directories (internal
APIs aren't public, so they're excluded from the diff). Uses `go/build` `ImportDir`, which applies
**the host's GOOS/GOARCH build tags** (see §9.5). Includes `main` packages, which are later skipped
in the comparison.

**`loadPackages` (1343-1376): KEEP (core)**
`packages.Load` with `NeedName|NeedTypes|NeedImports|NeedDeps` from the temp load dir. Sorts by
PkgPath (needed by `zipPackages`'s merge). Trims modRoot from error positions.
`diagnostics` is never filled in here, so it always returns nil.

**`packagesHaveErrors` (1378), `constructReplaceExcludeDiagnostic` (1387): KEEP (small, useful)**

**`findSelectedVersion` (1457): DROP**
**`loadRetractions` (1485), `shortRetractionRationale` (1531): DROP**

---

## 6. Stage 3: `loadDownloadedModule` (gorelease.go:463-557)

| Lines | What it does | Verdict |
|---|---|---|
| 466-469 | `checkModPath` | KEEP (or `module.CheckPath`) |
| 471-476 | `modPathMajor` | KEEP (used by `CheckPathMajor` below) |
| 478-482 | `-base=none` → nothing to compare | DROP. "None" means there's nothing to check compatibility against, so just error out. Or keep it and report "no base, nothing to check". |
| 483-491 | No base given → `inferBaseVersion(modPath, max)`: the highest non-prerelease published version | SIMPLIFY: `inferBaseVersion(ctx, modPath, modPathMajor)` = highest stable version from the proxy (§6.1). Drop `max`. |
| 492-504 | Base is a query (`latest`, branch, commit) → `queryVersion` resolves it; check it's < max | KEEP the query resolution, DROP the max check |
| 505-513 | Canonical version → must match the major suffix (`CheckPathMajor`) | KEEP (cheap sanity check) |
| 519-522 | `downloadModule`: `go mod download -json mod@ver` → cache dir and .mod path | KEEP |
| 523-532 | Reads and parses the base go.mod, takes modPath from it (handles forks) | KEEP |
| 535-543 | `prepareLoadDir(..., cached=true)`: plain `require`, no replace | KEEP (see bug §9.3) |
| 545-547 | `loadPackages` | **KEEP: core** |
| 550-554 | `existingVersions`: lists all tags | DROP |

### Helpers used by Stage 3
- **`inferBaseVersion` (750-774): SIMPLIFY.** Proxy only, no `max`. See §6.1.
- **`queryVersion` (777-806): KEEP** if you support `-base=<query>`. Rejects `upgrade`/`patch`
  (they depend on a main go.mod). Runs `go list -m -f {{.Version}} mod@query` in an empty temp dir.
  Line 800 adds GO111MODULE again (redundant).
- **`loadVersions` (811-845): KEEP** as the proxy fallback. `go list -m -versions`, drops the first field (the module path), sorts by semver.
- **`maybeFirstVersion` (849-860): DROP.** Only decides whether `max` looks like a first release.
- **`downloadModule` (980-1026): KEEP.** Runs from an empty temp dir so a broken local go.mod
  doesn't interfere. Parses JSON even when the exit status is non-zero, to get a clean error.
- **`existingVersions` (660-686): DROP.**

### 6.1 Default base: latest stable version on the proxy

**Source of truth = the proxy.** `loadVersions` runs `go list -m -versions -- tailscale.com` in
an empty temp dir. That always asks `GOPROXY` (default `https://proxy.golang.org`) and never
answers from the local cache alone. With `GOPROXY=off` it fails with "module lookup disabled by
GOPROXY=off" (checked on this machine), so a stale cache can't silently pick the base.

**New `inferBaseVersion(ctx, modPath, modPathMajor) (string, error)`:**
1. `loadVersions(ctx, modPath)`: sorted list from the proxy. Retracted versions are already
   left out by `go list -m -versions` (it only shows them with `-retracted`).
2. Walk from highest to lowest and return the first `v` with `semver.Prerelease(v) == ""` and
   `module.CheckPathMajor(v, modPathMajor) == nil`. That skips `-pre` tags and, for a future
   `/v2` module, any v1 versions. (This is where `modPathMajor` is used.)
3. If none is found, return `baseVersionError` ("no released version found on the proxy; pass -base=vX.Y.Z").
   The `max` argument and `maybeFirstVersion` are gone.

**Where the cache comes in (only as a download cache):** `downloadModule` runs `go mod download -json
tailscale.com@<that exact version>`. If that version is already cached, Go reuses it; the
version was still chosen by the proxy. Cached files are checked against their recorded hash,
and new downloads are checked against the checksum database (`GOSUMDB`), so a reused copy is
the same code the proxy serves.

**Requirements and edge cases:**
- **A network connection is required** when `-base` isn't given. Offline runs fail with a clear
  error. A developer can then pass `-base=vX.Y.Z`, which works offline if that version is cached.
- **`GOPROXY` is respected.** A corporate mirror works. `GOPROXY=direct` would make Go itself
  query the VCS (git) for versions. That's Go's own behavior, not something the tool calls,
  and it doesn't happen with the default setting.
- **Proxy delay:** proxy.golang.org can take a few minutes to list a tag that was just pushed.
  Right after a release, the base may briefly be the previous release.
- **"Previous" relative to the branch:** without git the tool can't know the working tree's
  version. On an old branch, the newest release is newer than the branch, so its additions show
  up as breaks. Print `Inferred base version: vX (latest on proxy)` and let `-base` override it.

---

## 7. Stage 4: `makeReleaseReport` (gorelease.go:566-656) and report.go

| Lines | What it does | Verdict |
|---|---|---|
| 572 | `shouldCompare := base.version != "none"` | DROP if "none" is dropped |
| 573-584 | `isInternal`: does any path element after modPath equal `internal`? | KEEP |
| 585-588 | Starts the report | KEEP |
| 589 | `zipPackages`: merge-join two sorted package lists by path suffix (relative to modPath, so forks and major-version moves line up) | KEEP |
| 592-608 | **Removed package**: non-internal → incompatible "package removed". Internal ones are reported only if they had errors. | KEEP |
| 610-628 | **Added package**: non-internal → compatible "package added" | KEEP |
| 630-643 | **Matched**: if not internal and not `main` → `apidiff.Changes(base.Types, release.Types)` | **KEEP: the actual check** |
| 647-653 | `canVerifyReleaseVersion` → `suggestReleaseVersion` / `validateReleaseVersion` | **DROP** |

### report.go, function by function
| Function | What it does | Verdict |
|---|---|---|
| `report.String` (58-113) | Prints each packageReport. **Gated on `canVerifyReleaseVersion`** (64), then diagnostics, then "# summary" with inferred base, suggested/valid version, versionInvalid | SIMPLIFY: print packages, diagnostics, "Compared against base vX", "N incompatible changes / OK" |
| `addPackage` (115-136) | Adds a package and sets the have* flags; changes count only when neither side had load errors | KEEP |
| `validateReleaseVersion` (141-209) | Checks major suffix vs version, version already exists, incompatible changes in v1+, minor bump for compatible changes, self-cycle | DROP. Its one useful part ("incompatible → fail", 195-197) moves into `isSuccessful`. |
| `suggestReleaseVersion` (213-296) | Computes the next patch/minor/first version | DROP |
| `canVerifyReleaseVersion` (300-308) | Base and release paths match, ignoring /vN | DROP |
| `requirementsChanged` (321-354) | Did go.mod deps or the go version change (forces a minor bump)? | DROP (could become an informational note) |
| `isSuccessful` (358-360) | `no diagnostics && versionInvalid == nil` | **MUST CHANGE**: today incompatible changes fail the run *only* through `versionInvalid`. If you delete validate/suggest without changing this, **breaking changes will exit 0**. New rule: `!r.haveIncompatibleChanges && !r.haveReleaseErrors` (plus `len(diagnostics)==0` if you keep diagnostics fatal). |
| `versionMessage` (362-368) | Message type | DROP |
| `incDecimal` (371-386) | "9" → "10" string increment | DROP |
| `packageReport.String` (394-438) | `# pkg`, base errors, release errors, incompatible list, compatible list | KEEP |
| `parseVersion` (444-463) | Splits `vX.Y.Z-pre+meta` | DROP |

---

## 8. Utilities

| Function | File | Verdict |
|---|---|---|
| `findRepoRoot` | gorelease.go:690. Walks up looking for .git/.hg/.svn/.bzr | DROP (no git) |
| `findModuleRoot` | gorelease.go:708. Walks up looking for go.mod | KEEP (bug §9.1) |
| `checkModPath`, `dirMajorSuffix` | gorelease.go:727, 869 | Optional (bug §9.4) |
| `copyEnv` | gorelease.go:1474. Clones the env from ctx | KEEP or replace with explicit env |
| `hasPathPrefix` | path.go:15. Slash-path prefix on element boundaries (used by isInternal) | KEEP |
| `hasFilePathPrefix`, `trimFilePathPrefix` | path.go:33, 57. OS-path versions, Windows-volume aware | KEEP |
| `trimPathPrefix` | path.go:79. Used by zipPackages | KEEP |
| `usageError`, `usageErrorf`, `usageText` | errors.go:17-33 | KEEP, update text to `apicompat [-base=version]` and remove the `go doc x/exp/cmd/gorelease` hint |
| `baseVersionError` | errors.go:35-52. Suggests `-version=v0.1.0` / `-base=none` | SIMPLIFY: message becomes "no released version of X found on the module proxy; pass -base=vX.Y.Z" |
| `downloadError` | errors.go:54-66 | KEEP |
| `cleanCmdError` | errors.go:74-81. Returns stderr of a failed `go` command as the error | KEEP |

---

## 9. Bugs and gotchas found while reading

1. **`findModuleRoot` returns `dir`, not `d`** (gorelease.go:712). Run from a subdirectory, it
   returns the subdirectory as modRoot and the go.mod read on line 311 fails. Same bug upstream. Fix: `return d, nil`.
2. **Uncommitted-changes check includes untracked files** (gorelease.go:953-960). Any untracked
   file makes the tool error out. *Resolved:* the git path is dropped and the working tree is
   always used (`CreateFromDir`).
3. **Wrong variable in the cleanup error** (gorelease.go:541): `fmt.Errorf("...: %v", err)` should use `rerr`.
4. **Operator precedence in `dirMajorSuffix`** (gorelease.go:871): `i > 0 && (digit) || path[i-1]=='.'`
   can index `path[-1]` when `i == 0`. It needs parentheses. Moot if you drop `checkModPath`.
5. **Build tags / GOOS**: `collectImportPaths` and `packages.Load` use only the host
   GOOS/GOARCH. Tailscale has a lot of platform-specific API (`_windows.go`, `_darwin.go`), so a
   breaking change in a Windows-only file is invisible when run on Linux. Possible later step:
   loop over a GOOS/GOARCH matrix and merge the reports.
6. **Redundant nested `if r.haveReleaseErrors`** (report.go:152-153). Dropped anyway.
7. **`moduleInfo.goSumData` is never set.** Dead field.
8. **`go get -d`** (gorelease.go:1148): `-d` is deprecated on modern Go (tailscale's go.mod says go 1.26).
9. **String context key `"env"`**: go vet / staticcheck will complain inside tailscale's CI.
10. **Performance**: tailscale.com is large. `NeedDeps` type-checks the whole dependency graph
    twice (base + HEAD). Expect it to be slow. Narrowing to a package list (e.g. `tailscale.com/client/...`)
    would be a natural `-pkgs` flag later.

---

## 10. Proposed slim architecture (what to build)

```
main
└─ run(ctx, w, dir, args)                      flags: -base (default: latest stable version on the proxy)
   ├─ findModuleRoot                           (no repoRoot, no git)
   ├─ release := prepareLocalModule(ctx, modRoot)
   │     go.mod parse → copyModuleToTempDir (CreateFromDir only) → collectImportPaths (all + //apicompat:stable)
   ├─ base := prepareDownloadedModule(ctx, release.modPath, baseVersion)
   │     inferBaseVersion (proxy) | queryVersion → downloadModule → collectImportPaths (all + stable)
   ├─ check := union(release.stablePkgs, base.stablePkgs)          (§11.5)
   ├─ loadModulePackages(release, check); loadModulePackages(base, check)
   │     prepareLoadDir (only checked packages) → loadPackages
   ├─ r := compareModules(base, release)       (was makeReleaseReport, minus lines 647-653)
   │     zipPackages → isInternal filter → apidiff.Changes + jsonChanges (NEW, §11) → r.addPackage
   ├─ fmt.Fprint(w, r.String())               (per-package API + JSON changes + "compared against vX")
   └─ return r.isSuccessful()                  (no incompatible API/JSON changes, no release errors)
```

**Delete entirely:** `validateReleaseVersion`, `suggestReleaseVersion`, `canVerifyReleaseVersion`,
`requirementsChanged`, `incDecimal`, `parseVersion`, `versionMessage`, `maybeFirstVersion`,
`existingVersions`, `findSelectedVersion`, `loadRetractions`, `shortRetractionRationale`,
tag-prefix block (gorelease.go:336-382), `-version` flag and its checks,
`findRepoRoot`, `tryCreateFromVCS`, `hasGitUncommittedChanges`, `moduleInfo.repoRoot`.

**Rough size:** ~2200 lines → ~900-1000.

Dependencies are already in tailscale's go.mod: `golang.org/x/exp` (apidiff), `golang.org/x/mod`, `golang.org/x/tools`.

---

## 11. JSON wire-compatibility check (NEW, placeholder for now)

**Why (GitHub issue):** `tailscale.com/cmd/tailscale/jsonoutput` promises "stable and versioned JSON
serialisation for CLI output", and third parties (e.g. Headscale) import its structs. Two things
can break:
1. **Go API**: renamed or removed types or fields. `apidiff` already catches this.
2. **JSON wire format**: the Go API can stay compatible while the encoding changes, e.g. a field's
   `json:"..."` tag is renamed, `omitempty` is added, or a field type changes from `int` to `string`
   behind a type alias or a custom `MarshalJSON`. apidiff doesn't look at struct tags, so this
   needs its own check. It sits next to apidiff and has the same shape.

> Path note: the issue says `cmd/tailscale/cli/jsonoutput`, but #20591 moved it to
> `cmd/tailscale/jsonoutput`. The move is in v1.104.0 and later, so with the proxy-latest base
> (currently v1.104.x) both sides use the new path and `zipPackages` pairs them correctly.
> Against `-base=v1.102.x` it would show up as "package removed" plus "package added".

### 11.1 New file `tool/apicompat/jsoncompat.go`
Same shape as apidiff, so the real implementation can be dropped in later without touching callers:
```go
// jsonChange is one difference in the JSON encoding of a package's exported types.
type jsonChange struct {
	Message    string // e.g. "ResponseEnvelope.ResponseWarning: JSON key _WARNING renamed to _WARN"
	Compatible bool
}

// jsonReport mirrors apidiff.Report.
type jsonReport struct {
	Changes []jsonChange
}

// jsonChanges reports changes in how the exported types of old and new encode to JSON.
// PLACEHOLDER: always returns an empty report. See §11.4 for the real implementation.
func jsonChanges(old, new *types.Package) jsonReport {
	return jsonReport{}
}
```
It takes `*types.Package`, like `apidiff.Changes`. That's enough for the real version too:
`loadPackages` already loads `NeedTypes`, and struct tags are available from
`(*types.Struct).Tag(i)`, so no extra loading is needed.

### 11.2 Wiring into `makeReleaseReport` (gorelease.go:566)
- **Matched packages** (630-643): next to `Report: apidiff.Changes(...)`, set
  `jsonReport: jsonChanges(basePkg.Types, releasePkg.Types)`. Same filters as apidiff: skip
  `internal` and `main` packages.
- **Removed package** (592-608): no JSON entry. apidiff already reports "package removed" as incompatible.
- **Added package** (610-628): no JSON entry.

### 11.3 Changes in `report.go`
| Where | Change |
|---|---|
| `packageReport` (388) | Add field `jsonReport jsonReport` next to the embedded `apidiff.Report` |
| `report` struct (19) | Add `haveJSONCompatibleChanges`, `haveJSONIncompatibleChanges bool` (kept separate so the output can say which check failed) |
| `addPackage` (115) | Count `p.jsonReport.Changes` the same way as `p.Changes`: only when neither side had load errors |
| `packageReport.String` (394) | The early `return ""` must also check `len(p.jsonReport.Changes)`. Add sections `## incompatible JSON changes` / `## compatible JSON changes` after the API ones |
| `isSuccessful` (358) | `!haveIncompatibleChanges && !haveJSONIncompatibleChanges && !haveReleaseErrors` |
| `report.String` summary | One line per check, e.g. `API: 0 incompatible changes`, `JSON: 0 incompatible changes` |

No new flag: the check always runs. While it's a placeholder it reports nothing, so output and
exit codes are unchanged.

### 11.4 Later: the real `jsonChanges` (not part of this step)
For each exported named type in both packages whose underlying type is a struct, work out its
JSON field set the way `encoding/json` does:
- key from the tag name (or the field name); `json:"-"` is skipped; `omitempty`/`omitzero`/`string` options
- flattening of embedded structs, and exported fields only
- custom `MarshalJSON`/`UnmarshalJSON`/`MarshalText` methods (can't be analyzed, so report "custom marshaler added/removed")

Then compare base against release:
- key removed or renamed, or the field's JSON kind changed → **incompatible**
- `omitempty`/`omitzero` added (a consumer may stop seeing the key) → **incompatible**
- `,string` added or removed → **incompatible**
- key added → **compatible**

Recurse into field types (slices, maps, pointers, nested named structs) without visiting a type twice.
A prior-art check is worth doing first: does `x/exp/apidiff` or any `x/tools` analyzer already compare tags?

### 11.5 Which packages are checked: the `//apicompat:stable` directive (NEW)

**Rule:** only packages that opt in are checked, for **both** the API diff and the JSON check.
Everything else in `tailscale.com` is ignored, so ordinary PRs never trip the CI check.

**Syntax:** a directive comment in the comment block directly above the `package` clause of any
non-test `.go` file in the package:
```go
// Package jsonoutput provides stable and versioned JSON serialisation for CLI output.
// ...
//
//apicompat:stable
package jsonoutput
```
- No space after `//`. That's Go's directive form (`//go:build`, `//go:generate`). `go/ast` and
  `go doc` treat a `//word:word` line as a directive and **leave it out of the rendered package
  docs**, so it doesn't show up on pkg.go.dev.
- For `jsonoutput`, add it above `package jsonoutput` in `cmd/tailscale/jsonoutput/jsonoutput.go:133`,
  after the existing package doc. This one-line change is part of the PR.
- Named `apicompat` after the tool, because it gates both the API diff and the JSON check.

**Detection: cheap, before type-checking.** `collectImportPaths` (gorelease.go:1291) already visits
every package directory with `build.Default.ImportDir`. For each of `p.GoFiles` (non-test files
for the current GOOS/GOARCH), run `parser.ParseFile(fset, file, nil, parser.PackageClauseOnly|parser.ParseComments)`
and look for the exact line `//apicompat:stable` in `f.Doc.List`. `PackageClauseOnly` stops after the
`package` line, so this costs almost nothing. The new signature is
`collectImportPaths(modPath, root) (all, stable []string, err error)`, and `moduleInfo` gets a new
field `stablePkgs map[string]bool`, keyed by the path **relative to modPath** (the same key
`zipPackages` matches on).

**Which side decides:** a package is checked if it's marked in the **base or the release**:
| Base | Release | Result |
|---|---|---|
| marked | marked | normal API + JSON comparison |
| not marked / absent | marked | newly stable: compared if it exists in base, otherwise "package added" (compatible) |
| marked | not marked | **incompatible**: "package no longer marked //apicompat:stable" (removing the promise is itself a break), plus the normal comparison |
| marked | removed | **incompatible**: "package removed" (already reported by apidiff) |

**Pipeline change.** Only marked packages are loaded, so the run is fast even on `tailscale.com`.
This needs both marker sets before either side is type-checked, so `loadLocalModule` and
`loadDownloadedModule` are each split into two steps:
```
release := prepareLocalModule(modRoot)          // parse go.mod, copy to temp dir, collectImportPaths → all + stable
base    := prepareDownloadedModule(modPath, v)  // resolve version, downloadModule, collectImportPaths → all + stable
check   := union(release.stable, base.stable)   // relative paths
loadModulePackages(&release, check)             // prepareLoadDir + loadPackages, limited to check ∩ release.all
loadModulePackages(&base,    check)             // same for base
compareModules(base, release)                   // as before; also emits the "no longer marked" change
```
`prepareLoadDir` takes the filtered list for `tmp.go` and `pkgPaths`, so `go get` and
`packages.Load` only touch marked packages and their dependencies. One side effect: the
"missing requirements" go.mod diagnostic only covers those packages, which is fine.

**Edge cases**
- **No marked packages on either side:** print `no packages marked //apicompat:stable; nothing to check` and exit 0.
- **Marker on an `internal` or `main` package:** report a diagnostic (it can't be imported, so it can't be stable) and skip it.
- **Marker only in a GOOS-specific file** (e.g. `foo_windows.go`): not seen on Linux. Document that it belongs in a file without build constraints, ideally the one with the package doc.
- **Typos** such as `// apicompat:stable` (with a space) or `//apicompat: stable` aren't recognized.
  Optional: warn on any comment line that starts with `//apicompat` or `// apicompat` but isn't an exact match.
- **Escape hatch (optional):** an `-all` flag to check every package regardless of markers, for local
  exploration (expect lots of noise on tailscale.com).
---

## 12. Verification (once the slimming is done)

- `go build ./tool/apicompat && go vet ./tool/apicompat`
- From the repo root (uncommitted changes are fine): `go run ./tool/apicompat` should print
  `Inferred base version: <latest stable on proxy>` and exit 0 if there are no API breaks.
  Cross-check against `go list -m -versions tailscale.com` (highest non-`-pre` entry).
- Proxy is the source of truth: with an older version cached and a newer one on the proxy, the
  newer one is picked. `GOPROXY=off go run ./tool/apicompat` (no `-base`) fails with a clear error;
  `GOPROXY=off go run ./tool/apicompat -base=<cached version>` works.
- Without committing, remove an exported func (e.g. in `types/...`): it should report
  `## incompatible changes` and exit 1. Add an exported func: listed as compatible, exit 0.
- `go run ./tool/apicompat -base=v1.98.8` checks an explicit base.
- Directive: with `//apicompat:stable` only on `jsonoutput`, the report lists only that package and
  the run is much faster than a full-module run. Remove the marker locally → exit 1 with "no longer
  marked". No markers anywhere → "nothing to check", exit 0. Unit-test the detector with a marker
  above `package`, a marker with a space (not detected), and a marker in a `_test.go` file (ignored).
- JSON placeholder: `go run ./tool/apicompat` output and exit code are the same as before the JSON
  wiring (the placeholder returns nothing). A unit test with a stub `jsonChanges` that returns one
  incompatible change should exit 1 and print `## incompatible JSON changes`.
- Port the relevant upstream gorelease txtar tests (x/exp/cmd/gorelease/testdata) if you want test coverage. Keep only the API-diff cases and drop the version-suggestion ones.

