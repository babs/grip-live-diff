# 014 - Restricted files and filtered directory listings

**Status**: shipped
**Requested by**: babs
**Date**: 2026-12-24

## Problem

`grip-live-diff` binds every network interface (`:port`) and serves the whole tree rooted at the
served directory, including the parent directory when started on a folder so `../` links work. Any
machine on the LAN can browse the directory listing and download arbitrary files readable by the
user running `grip-live-diff`: SSH keys, kubeconfigs, `.env` files, `.git/` metadata, `.svn/` or
`CVS/` trees, and any owner-only (`0600`, `0400`, `0700`) file or directory. On top of the exposure
risk, directory listings clutter navigation with source files, config files, and internal sidecars
that are not documents or media.

## Solution

By default, `grip-live-diff` locks restricted paths out of every read path (directory listings,
direct HTTP requests, Markdown rendering, diff/baseline/annotation/ready/reload endpoints, and CLI
startup targets) and answers `404 Not Found` so remote clients cannot probe whether a locked path
exists. A path is restricted when any component below the served root has owner-only Unix
permissions (`0?00`) or a locked name (any dotfile or dot-directory outside an explicit allowlist,
plus `CVS`). Passing `--restricted-files` lifts both locks.

Independently, directory listings show only directories (excluding internal `*.annotations.d`
revision caches) and Markdown or media files (images, videos, audio), while direct HTTP GET
requests to non-restricted files (such as relative links from a Markdown document to source code or
PDFs) keep working.

## Scope

### Flag

- New root boolean flag `--restricted-files` (default `false`): allows reading and serving paths
  blocked by the permission lock or the name lock.

### Restricted paths (blocked unless `--restricted-files`)

A path is restricted if either rule matches:

1. **Owner-only permissions (`0?00`, Unix only).** Any file or directory whose permission bits have
   zero group and zero other bits (`mode.Perm()&0o077 == 0`, covering `0000`, `0400`, `0500`,
   `0600`, `0700`, etc.).
   - Evaluated on every path component strictly below the served root (so a `0644` file inside a
     `0700` subdirectory is blocked, while serving inside a `0700` home or temp directory still
     works).
   - Evaluated with `os.Stat` (follows symlinks), so a symlink pointing to a `0600` file or a
     `0700` directory is blocked.
   - On Windows, Unix mode bits do not apply; the permission check is a no-op via platform-split
     files (`*_unix.go` / `*_windows.go`, matching `flock` and `proc`), while name locks still
     apply.
2. **Locked names (all platforms).** Any path component matching either:
   - starts with `.` (dotfiles and dot-directories such as `.env`, `.env.local`, `.git`, `.svn`,
     `.hg`, `.ssh`, `.aws`, `.kube`, `.netrc`), except the explicit allowlist `.scratchpad`,
     `.claude`, `.github`;
   - equals `CVS` (case-insensitive).
   - Evaluated on every path component strictly below the served root.
   - Resolved paths (following symlinks and Windows 8.3 short names) are checked across every
     component below the common prefix with the served root, and for intermediate `0?00` modes
     when the resolved target stays inside the served root.
   - Components inside allowlisted directories are still checked individually (`.scratchpad/a.md`
     is allowed; `.scratchpad/.env` and `.scratchpad/secret.md` with mode `0600` are blocked).

### Enforcement points

- **Guarded `http.FileSystem` wrapper** around `http.Dir` used by the HTTP handler, `http.FileServer`,
  Markdown reads, baseline reset, annotations, ready, kept revisions (`?diff=<hash>`), and reload
  endpoints.
  - Opening a restricted path returns `os.ErrNotExist`, so `http.FileServer` and every endpoint
    respond identically to a missing path (`404 Not Found`, or `http.FileServer`'s canonical `301`
    redirect on `.../index.html` before any filesystem lookup).
  - Each denied HTTP request logs one escaped line on the server (`log.Printf` with `%q`) naming
    the requested path, the reason (mode or locked name), and `--restricted-files`.
- **WebSocket reload (`/reload_ws`)**: checks `isMarkdownTarget` first, rejects a restricted `page`
  with the same `404` body as a missing page, and drops any restricted `res` entries before
  subscribing to directory watches, so a client cannot probe or watch restricted directories.
- **CLI startup**: when `grip-live-diff <arg>` is invoked without `--restricted-files` and `<arg>`
  itself (or any intermediate locked name below its common prefix with the working directory, any
  intermediate `0?00` mode when `<arg>` is relative, or any symlinked component's resolved target)
  is restricted, exit non-zero before binding the port or opening the browser, with an error naming
  `<arg>` and `--restricted-files`. When `<arg>` resolves to the served root itself (e.g. `.` or
  `..`), its own `0?00` mode is exempted like an empty argument while locked names (e.g. `.git` or
  a symlink resolving to `.git`) are still refused.
- **Auto-open `README.md`**: when started on a directory whose `README.md` is restricted (`0600`),
  do not open `/README.md` into a 404; fall back to opening the directory listing `/`.

### Directory listing filter

- Applies whenever `http.FileServer` lists a directory (`Readdir`), keeping only entries that are:
  - not restricted (unless `--restricted-files` is set);
  - directories, except `*.annotations.d` (subdirectories are not scanned recursively);
  - regular files (or symlinks to files) whose extension (case-insensitive) is one of:
    - Markdown: `.md`
    - Images: `.png`, `.jpg`, `.jpeg`, `.gif`, `.svg`, `.webp`, `.avif`, `.ico`, `.bmp`
    - Videos: `.mp4`, `.webm`, `.mov`, `.ogv`, `.m4v`
    - Audio: `.mp3`, `.wav`, `.ogg`, `.m4a`, `.opus`, `.flac`, `.aac`
- `Readdir(count)` with `count > 0` loops until `count` kept entries are collected or `io.EOF` is
  reached, preserving the `http.File` contract.
- Direct HTTP GET on non-restricted files outside these extensions (e.g. `.go`, `.yaml`, `.pdf`,
  `.txt`, `index.html`) continues to succeed.

### Docs

- `README.md`: document `--restricted-files`, the default locks (`0?00`, dotfiles/dotdirs except
  `.scratchpad`, `.claude`, `.github`, and `CVS`), the `404` behaviour, and the directory listing
  filter.

## Out of scope

- Blocking `0644` non-dotfile secrets (e.g. `secrets.yaml` or `credentials.json` with default
  umask); those are hidden from directory listings by the extension filter but remain reachable by
  direct GET if unguarded by Unix permissions.
- Configurable allowlists or denylists via CLI flags or settings file.
- Listening only on `127.0.0.1` (separate network-binding decision).
- Blocking symlinks that escape the served root when their target is neither `0?00` nor a locked
  name.
- Recursive empty-directory pruning in listings (would scan large trees like `node_modules`).

## Acceptance criteria

- [x] **AC1** Given a `0600` (or `0400`, `0700`) file under the served root and no
      `--restricted-files` flag, `GET /<file>` returns `404`, the server logs a line mentioning
      `--restricted-files`, and the file does not appear in the directory listing (Unix).
- [x] **AC2** Given a `0644` file inside a `0700` subdirectory under the served root and no
      `--restricted-files` flag, `GET /<dir>/<file>` and `GET /<dir>/` return `404`, and `<dir>`
      is absent from its parent's listing (Unix). Given a `0644` file directly under a `0700`
      served root (e.g. `t.TempDir()`), `GET /<file>` returns `200`.
- [x] **AC3** Given a symlink inside the served root pointing to a `0600` file (Unix) or to a
      locked name such as `.env`, `GET /<link>` returns `404` and `<link>` is absent from the
      directory listing without `--restricted-files`.
- [x] **AC4** Given dotfiles and dot-directories (`.env`, `.env.local`, `.git/config`,
      `.svn/entries`, `.hg/dirstate`, `.ssh/config`) and `CVS/Root` (or `cvs/root`) under the
      served root without `--restricted-files`, `GET` returns `404` for each and none appear in
      directory listings.
- [x] **AC5** Given `.scratchpad/note.md`, `.claude/plan.md`, and `.github/docs/logo.svg` (all
      `0644`) without `--restricted-files`, `GET` returns `200` for each and `.scratchpad`,
      `.claude`, and `.github` appear in directory listings. Given `.scratchpad/.env` (`0644`) or
      `.scratchpad/secret.md` (`0600`, Unix), `GET` returns `404`.
- [x] **AC6** Given a restricted Markdown file without `--restricted-files`, `POST /__baseline`,
      `GET /__annotations`, `PUT /__annotations`, `POST /__annotations/ready`,
      `DELETE /__annotations/ready`, and `/reload_ws?page=...` all return `404` with the same body
      as a missing path; `/reload_ws` drops restricted `res` paths from directory watches; and
      restricted (`0600`) sidecars, ready files, or kept revisions of a public Markdown file are
      not leaked via `/__annotations`, `/__annotations/ready`, or `?diff=<hash>`.
- [x] **AC7** Given `grip-live-diff <restricted-path>` (a `0600` file, `.env`, `.git/HEAD`, or a
      `0700` / `.git` directory) without `--restricted-files`, `Serve` returns an error mentioning
      `--restricted-files` without binding the port. Given a directory whose `README.md` is `0600`,
      `Serve` starts and opens `/` instead of `/README.md`.
- [x] **AC8** Given `--restricted-files`, `0600`/`0700` paths, dotfiles/dotdirs, and `CVS` are
      readable via `GET`, usable via endpoints and CLI startup, and visible in listings when they
      are directories or listed media/Markdown types.
- [x] **AC9** Given a directory containing `doc.md`, `pic.png`, `clip.mp4`, `sound.ogg`, `sub/`,
      `doc.annotations.d/`, `doc.annotations.json5`, `main.go`, `notes.txt`, and `spec.pdf` (all
      `0644`), the directory listing shows only `doc.md`, `pic.png`, `clip.mp4`, `sound.ogg`, and
      `sub/`; direct `GET /main.go`, `GET /notes.txt`, and `GET /spec.pdf` still return `200`.
- [x] **AC10** `go test ./...` green and `GOOS=windows go build ./...` green.

## Phases

### Phase 1 - Guarded filesystem, listing filter, and CLI flag
- Work: add `internal/restricted.go` plus `internal/restricted_unix.go` and
  `internal/restricted_windows.go` implementing the guarded `http.FileSystem` wrapper (permission
  lock, name lock, symlink checks, filtered `Readdir`, server denial logging), wire it into
  `Server`, `reloader.serveWS`, and `Serve` startup checks, add `--restricted-files` in
  `cmd/root.go`, and update `README.md`.
- **Covers**: AC1, AC2, AC3, AC4, AC5, AC6, AC7, AC8, AC9, AC10
- **Data model impact**: none
- **DoD**: `go test ./...`, `GOOS=windows go build ./...`, and `golangci-lint run` (if configured)
  pass with table-driven tests covering AC1 through AC9.

## Data model impact (summary)

None.

## Open questions

- None.

## Decisions

- `mode.Perm()&0o077 == 0` rather than exact `0600`: covers `0400` keys and `0700` directories
  while leaving `umask 027` (`0640`/`0750`) trees usable.
- Check permissions strictly below the served root: avoids locking everything when the user's
  `$HOME` or a test's `t.TempDir()` is `0700`.
- Include audio extensions alongside images and videos in directory listings: matches the media
  tags (`<img>`, `<video>`, `<audio>`) already handled by `internal/htmldiff.go`.
- Hide `*.annotations.d` from directory listings: internal revision caches managed by
  `grip-live-diff`, not user navigation targets (still served via `?diff=<hash>`).
- Keep the listing extension filter active even when `--restricted-files` is set: the flag lifts
  access restrictions, while keeping directory listings focused on navigation (direct GET works on
  all unlocked extensions either way).
- Case-insensitive match for `CVS` and listed extensions: handles macOS/Windows filesystems and
  uppercase names like `PHOTO.JPG` or `README.MD`.

## Logged deviations

- `test` (Claude R2 L1): two defensive mode guards in `checkStartupTarget` (`internal/restricted.go`) protect symlinks targeting `0700` dirs outside the served root and do not have standalone mutation tests; kept as defense-in-depth.
- `style` (Claude R2 L2): `filepath.Abs` in `checkResolvedTarget` (`internal/restricted.go`) is kept as a defensive guard for any future caller passing a relative path.
- `test` (Claude R3 L1): the early `revURL` restriction check and write-overwrite guard in `syncRevisions` (`internal/annotations.go`) are defensive guards already backed by per-file checks; kept without standalone mutation tests.
- `exotic` (Claude R4 L1): passing an absolute `$PWD/a.md` through a symlinked cwd whose target lies under a dotdir is refused (consistent with refusing any symlinked component's resolved target), while relative `a.md` succeeds.
- `test` (Claude R4 L2): `physicalGetwd` in `checkStartupTarget` (`internal/restricted.go`) has no standalone test for relative `a.md` inside a symlinked dotdir cwd; covered by binary verification.
- `style` (Claude R4 L3): `physicalGetwd` stays split by platform (`internal/restricted_unix.go` / `internal/restricted_windows.go`) alongside `physicalAbs`, keeping the Unix `EvalSymlinks` fallback for when `syscall.Getwd` fails.
