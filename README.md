<!-- PROJECT LOGO -->
<br />
<div align="center">
  <a href="#">
    <img src=".github/docs/logo.svg" alt="Logo" height="120">
  </a>

  <h3 align="center">grip-live-diff</h3>

  <p align="center">
    Preview Markdown with GitHub's look, and see what changed since you last looked.
  </p>
</div>

## What it is

`grip-live-diff` is a single Go binary that renders a Markdown file in your browser the way GitHub
would, reloads the page whenever the file changes on disk, and highlights what changed, word by word,
inside the rendered document.

It started as a fork of [go-grip](https://github.com/chrishrb/go-grip) by Christoph Herb, a Go
reimplementation of [grip](https://github.com/joeyespo/grip) that renders offline instead of calling
GitHub's API. The rendering engine is still go-grip's. What this fork adds is everything around
*reading a document while something else is writing it*: an editor, a teammate, or an AI agent rewriting
a spec in place. After an auto-reload the page just looks different and you have to re-read it all to
find the delta. This tool shows the delta.

## Install

```bash
go install github.com/babs/grip-live-diff@latest
```

Prebuilt binaries for Linux, macOS and Windows, amd64 and arm64, plus 386 on Linux and Windows, are on the
[releases page](https://github.com/babs/grip-live-diff/releases), as `.xz` archives (`.zip` too on Windows) plus a
`grip-live-diff.sha256sum`. A release binary updates itself in place, after checking the published
checksum:

```bash
grip-live-diff update
```

## Usage

```bash
grip-live-diff README.md   # render one file
grip-live-diff docs        # README.md of docs/, or a file listing if there is none
grip-live-diff             # the same for the current directory
```

The browser opens on http://localhost:6419. The server serves the file's directory, or the parent of
the directory given, so its `../` links work; any non-restricted `.md` under it is served as well,
at its own path.
It watches only what the open pages show: their directory and the directories of the images they
embed, so a large tree (`node_modules`, build output) costs nothing until a page opens in it.

| Flag                  | Default     | Effect                                                             |
| --------------------- | ----------- | ------------------------------------------------------------------ |
| `-p`, `--port`        | `6419`      | Port to listen on                                                  |
| `-b`, `--browser`     | `true`      | Open a browser tab on start (`-b=false` to disable)                |
| `--no-reload`         | `false`     | Do not push a reload to the browser when the file changes          |
| `-H`, `--host`        | `localhost` | Host used in the printed and opened URL (the server binds all interfaces) |
| `--bounding-box`      | `true`      | Draw the GitHub-style box around the document                      |
| `--restricted-files`  | `false`     | Allow serving restricted files (`0?00` permissions, dotfiles, `CVS`) |
| `--version`           |             | Print version and commit                                           |

By default, paths under the served tree with owner-only Unix permissions (`0?00` such as `0400`,
`0600`, `0700`), any dotfile or dot-directory other than `.scratchpad`, `.claude`, and `.github`
themselves (dotfiles inside them stay blocked), and `CVS` are hidden from listings, answered
identically to a missing path (`404` on HTTP and WebSocket endpoints, or `301` on `.../index.html`
canonical redirects), and refused with an error on CLI startup. Pass `--restricted-files` to lift
both locks. Directory listings show only directories (excluding `*.annotations.d`), `.md` files,
and media (images, videos, audio); direct links to other non-restricted files still work.

The start line names the port and the PID of the instance:
`🚀 Starting server: http://localhost:6419/README.md (pid 4242)`. The page title comes from the file
name (`my-guide_v2.md` becomes `My Guide V2`). `Ctrl-C` stops the server.

## Seeing what changed

The `±` button in the toolbar switches the diff on and off (key `d`). It carries a dot as soon as the
file on disk differs from the version you opened, so a reload tells you *something* moved even before
you look. With the diff on, a second row picks the reference, one click each:

- **since open** (`?diff=open`, key `1`), everything that changed since you opened the file;
- **last edit** (`?diff=last`, key `2`), only what the most recent save brought;
- **HEAD** (`?diff=head`, key `3`), everything not committed yet, against `git HEAD`. Greyed out
  when the file is not served from a git work tree; a file that has never been committed says so
  instead of showing the whole document as new.

Switching the diff back on returns to the reference you used last.

Insertions are green, removals are struck through in red, and the comparison is done on words, not
lines, so re-wrapping a paragraph is not a change. Inside a code block indentation still counts. The
diff survives the auto-reload, so the highlights refresh on every save.

**Mark as read** takes the current disk content as the new reference for *since open* and *last edit*.
It is greyed out against `HEAD`, which is git's to move, and when there is nothing new. The scroll
position is kept.

### Minimap

While a diff is on, a minimap of the whole document runs along the right edge, VS Code style: a scaled
rendering with every insertion and removal marked in green and red, and a box for the part on screen.
Click it to jump, drag the box to scroll. On a long document the minimap slides with the page so the
current position stays visible. The button next to *Mark as read* hides it.

## Annotating for an agent

When the thing rewriting the file is an agent, the feedback loop has a gap: you read the preview, spot
a sentence to rework, then describe *where* it is in the chat. Annotations close it. Turn capture on
with the pencil button, select text, click **Annotate** (or press `a`) and type what should change.
A double-click turns capture on if it was off, and the selection it starts (a word, or words dragged
from one) opens the box directly. While the box is open the selection stays tinted, the focus having
left it.
The passage is marked Confluence-style, a yellow tint with an orange underline, and the comment is
saved next to the file as `<name>.annotations.json5`:

```json5
// grip-live-diff annotations for README.md. JSON5: comments and trailing commas are fine.
// ... how to take part, what not to touch, the entry format ...
{
  "version": 2,
  "file": "README.md",
  "trigger": "auto",
  "annotations": [
    {
      "id": "k3f9x2",
      "exact": "the quick brown fox",
      "prefix": "e sentence before it ends with ",
      "suffix": " jumps over the lazy dog. Then",
      "lines": [42, 42],
      "file_hash": "sha256:3b2f…",
      "thread": [
        { "by": "reader", "at": "2026-09-05T11:52:03+02:00", "text": "Too informal, rephrase." }
      ]
    }
  ]
}
```

Then hand the file to the agent: *"handle the comments in README.annotations.json5"*. The header of
the file tells it the rules: take an exclusive `flock` on the file while editing it; answer by appending
`{ "by": "agent", "at": …, "text": … }` to the `thread`; once a request is handled, set
`status: "done"` as well, or delete the entry; when it rewrites an annotated passage, put the new
wording in `exact` so the mark follows; reader messages, `id` and `file_hash` are the reader's and
must not change. A reader message after the agent's reopens the entry: `status` is dropped and the
agent handles it again. `lines` is a hint into the markdown source, recomputed at every save from the
browser, so `exact` is the truth. A comment with `exact: null` is about the whole document (the
document button, or `A`). A version 1 sidecar (`comment` / `reply`) is read and rewritten as
version 2 on the next save.

Every version of the file that has annotations against it is kept beside the sidecar, in
`<name>.annotations.d/<hash>.md`, written with the first comment on that version and removed with
the last entry that refers to it; the sidecar lists them under `revisions`, keyed by `file_hash`.
After a wholesale rewrite, an entry whose text is gone links to the diff against that version
(`?diff=<hash>`, also offered in the reference picker as "annotated · HH:MM"), where the lost
passage shows struck through. A kept copy cannot be annotated itself.

Marks are drawn whenever the file has annotations, capture on or off. Hovering one shows the thread;
clicking it opens the box: the messages in order, each labelled "you" or "agent", a badge saying
open, done or reopened, and a textarea that edits your last message or, once the agent has answered,
composes a follow-up. The row under the toolbar walks
through them, `n` and `p` do the same: document-level comments first, then in document order, then
the ones whose text is gone from the file. Each comment box says which version of the file it was
written against and whether the file changed since; a passage that was reworded is re-anchored on its
surroundings and drawn with a dashed underline, a passage that disappeared with its surroundings is
kept in the file and reachable last. An entry the agent marked done turns grey; a follow-up turns it
back.

The marks are also listed at the foot of the document, in the same order; hovering an item lights its
mark, clicking it opens the comment. Saving writes the sidecar without reloading the page, and when
the agent writes it, the marks, the list and an open box refresh in place, what is being typed kept.
A reload due while you are selecting, have the **Annotate** bubble up or a box open waits until the
selection is dropped, the box saved or closed; then it runs. Marks need the CSS Custom Highlight API
(Chrome 105, Firefox 140, Safari 17.2); older browsers keep the file but draw nothing.

By default the agent acts on every save (`"trigger": "auto"`). To batch comments and have the
markdown rewritten once, switch the document to **manual** with the auto / manual button in the
annotation row:

- comments pile up; **Go**, enabled once an entry is open (not done, last message yours), writes
  `<name>.annotations.ready` beside the sidecar:
  `{ "sent_at": <RFC 3339>, "pid": null, "via": <port> }`, `via` absent when routing is off;
- the agent claims it with `grip-live-diff pending … --claim <its PID>` (below), which sets `pid`
  and `claimed_at` under the sidecar's flock and fails if `pid` is already set; it handles the
  entries the claim lists and deletes the file last. The PID is the one of its long-lived process:
  in Claude Code the shell's `$PPID`;
- the button reads **Sent → :port** until claimed, **Agent working · pid N** while that process
  lives, **Agent gone · pid N** once it exited, where Go sends again; **✕** cancels the batch by
  removing the file. The page follows the file without reloading, and checks a working agent every
  5 s;
- a ready file in auto is stale: switching to auto, or any save in auto, drops it;
- with **Hold reload while sent** on in the settings menu, a markdown change waits while the batch
  is sent or worked on, then reloads once the file is gone or the agent is.

### Several instances on one file

Two instances can serve the same file, `grip-live-diff -p 6419 docs/` for one agent session and
`grip-live-diff -p 6420 docs/specs/` for another, sharing its sidecar. Each instance keeps a file in
a registry under the user cache directory (`~/.cache/grip-live-diff/instances/` on Linux,
`~/Library/Caches/grip-live-diff/instances/` on macOS), `<pid>.json` with its port, PID, root (the
start argument, resolved) and the pages open in it. It rewrites it every 15 s and removes it on
`Ctrl-C` or `SIGTERM`; an instance not seen for 60 s is ignored, the file of a dead PID removed.
The terminal says when a page is open elsewhere too:
`⚠ specs/toto.md also open in :6419 (pid 4242)`.

A page open in another instance shows a banner above the document, *Also open in :6419. Send to:
[:6420 (this page)]*, whose selector picks the instance whose agent gets the next message; the
choice is kept per tab and document. The server stamps each new reader message with `via`, the
port it is routed to: the one chosen, if that instance has the page open and its root contains the
file, else this instance if its root contains the file, else the lowest port among the others that
have the page open and contain it, else the live instance of lowest port whose root contains it. A message
routed elsewhere shows **→ :port**, **(gone)** once that instance stopped; the next save hands it to
the live instance of lowest port whose root contains the file. **Go** names the instance the same
way and is refused when the batch is another instance's or nothing open is routed to it.

An agent learns which entries are its own from gld, not by parsing the sidecar:

```bash
grip-live-diff pending --port 6420 --pid 4242 docs/specs      # a sidecar, markdown or ready file, or a directory
# docs/specs/toto.annotations.json5	k3f9x2                    # one line per open entry; exit 1 when none, 2 on an error
grip-live-diff pending --port 6420 --pid 4242 --claim "$PPID" docs/specs/toto.annotations.json5
```

The port and PID are those of the start line of the instance the agent started. In manual mode a
`<sidecar><TAB>ready` line comes first when the batch is the instance's and unclaimed; `--claim`
takes it and prints the entries of the batch; it takes one sidecar. A sidecar that cannot be read
is reported on stderr and skipped. A ready file stands for its sidecar. A missing sidecar or
ready file is no entry yet, as an auto sidecar goes with its last entry; a missing directory or
markdown file is exit 2. An instance whose PID is dead owns nothing; one that runs without a
registry file (read-only cache directory: routing off, logged once) owns every open entry, and
`pending` says so on stderr: a different `XDG_CACHE_HOME` than the instance's gives the same. A
Monitor script that wakes the agent only on a change of what it owns, and stops with its instance:

```bash
last=
while sleep 2; do
  now=$(grip-live-diff pending --port 6420 --pid 4242 docs/specs)
  [ $? -eq 2 ] && exit 2
  [ -n "$now" ] && [ "$now" != "$last" ] && printf '%s\n' "$now"
  last=$now
done
```

## Toolbar

| Button | Does                                                                                                             |
| ------ | ---------------------------------------------------------------------------------------------------------------- |
| house  | Back to the index, the listing of the served directory                                                           |
| `±`    | Diff on/off, see above                                                                                           |
| gear   | Settings: width **normal** (896px), **wide** (1400px), **full**; theme system/light/dark; hold reload while sent |
| pencil | Annotation capture on/off, see above                                                                             |
| mode   | Trigger auto/manual of the document; in manual, **Go** sends the batch, ✕ cancels it                             |

Keys: `d` toggles the diff, `1` `2` `3` pick the reference, `n` `p` walk the annotations, `a`
annotates the selection, `A` comments on the whole document, `Esc` closes a comment box,
`Ctrl-Enter` (`Cmd-Enter` on macOS) saves it.

Width, theme and the reload hold are kept in `settings.json` under the user config directory
(`~/.config/grip-live-diff/` on Linux, `~/Library/Application Support/grip-live-diff/` on macOS,
`%AppData%\grip-live-diff\` on Windows), shared by every instance whatever its port; a change
applies at once to its page, other open pages pick it up on their next load. Minimap visibility,
annotation capture and the last diff reference are kept in `localStorage`, so they survive
restarts. The open/closed state of `<details>` blocks and the scroll position survive a reload,
per tab.

## Rendering

Inherited from go-grip, so the output matches GitHub for the things that matter:

- GitHub Flavored Markdown with tables, task lists and footnotes
- syntax highlighting with a copy button on every code block
- GitHub emojis (`:+1:`) and `#hashtags` styled like GitHub
- issue and PR references (`grafana/grafana#22`) linked to GitHub
- mermaid diagrams, with zoom
- math, inline (`$...$`), block (`$$...$$`) and in `math` code fences
- alerts (`> [!NOTE]`, `[!TIP]`, `[!IMPORTANT]`, `[!WARNING]`, `[!CAUTION]`)
- YAML frontmatter rendered as a table
- a print stylesheet

Open this README in the tool to see three of them:

```mermaid
graph LR;
    edit[file changes] --> reload --> diff[diff highlighted]
```

$$\left( \sum_{k=1}^n a_k b_k \right)^2 \leq \left( \sum_{k=1}^n a_k^2 \right) \left( \sum_{k=1}^n b_k^2 \right)$$

> [!TIP]
> Set `?diff=head` in the URL to review your uncommitted edits to a document before committing.

<img src="./.github/docs/example-1.png" alt="A spec in diff mode, with the minimap" width="1000"/>

## Development

Tooling is pinned in `mise.toml` (Go, golangci-lint, prek):

```bash
mise run build   # -> bin/grip-live-diff
mise run test
mise run lint
```

`scripts/e2e/run.sh` drives headless Chrome through the manual trigger UI and the instance banner on
two ports (needs go, node 22+, curl and Chrome; about two minutes; not run in CI).

Features start as a spec in [`specs/`](specs/README.md) before any code. `release.sh` builds the
release matrix and the checksum file; the `Build and release` workflow runs it on every `v*` tag.

## Lineage

- [grip](https://github.com/joeyespo/grip) by Joe Esposito: the original, Python, rendering through
  GitHub's API.
- [go-grip](https://github.com/chrishrb/go-grip) by Christoph Herb: the offline Go rewrite this
  project forks. Rendering, theming, mermaid, math and emoji support are his work.
- grip-live-diff: the live diff, minimap, inline annotations for an agent, settings menu (width,
  theme), git `HEAD` comparison and self-update.

MIT, see [LICENSE](LICENSE).
