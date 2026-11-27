# mxexport

Export Messenger group chats (non end-to-end-encrypted) to JSON without a browser.
Uses your logged-in messenger.com session from Firefox automatically.

## Build

    go build -o mxexport .

## Use

    ./mxexport list                                   # all your chats (newest first), with ids
    ./mxexport list --groups --active-since 01/09/26  # just groups active since 1 Sep - fast
    ./mxexport export --until 24/11/26 --out ~/data/messenger 4333785289972440 6133183820137864
    ./mxexport export --until 01/05/25 --groups --active-since 01/09/26 --parallel 3   # every group active since 1 Sep

Flags for `export`:

| flag | default | |
|---|---|---|
| `--until` | full history | oldest day to include: `DD/MM/YY`, `DD/MM/YYYY` or `YYYY-MM-DD` |
| `--out` | `messenger-exports` | output folder |
| `--parallel` | 2 | chats exported at the same time (max 6) |
| `--delay` | 400ms | pause between history requests per chat |
| `--groups` | off | add every group chat you're in (inbox only, not message requests) |
| `--active-since` | none | with `--groups`: only groups with activity on/after this date. Chats load newest first, ~5 per request, so this also skips loading the whole list (all ~780 chats takes a few minutes) |
| `--profile` | auto | Firefox profile directory to take cookies from |
| `--verbose` | off | library debug logs |

Output: `<out>/messenger_<group>_<oldest day>_<newest day>_<group id>.json`, the same format as
the browser script (`../messenger-export.js`). Ctrl-C stops cleanly and still writes what was fetched.

## Notes

- Cookies: reads `cookies.sqlite` from your Firefox profiles (a temporary copy, so Firefox can stay
  open). Prefers messenger.com over facebook.com, then the most recently used session.
  If Messenger rejects the session, open messenger.com in Firefox once and retry.
- Run it on your own machine/network: the session suddenly appearing from a server IP is what
  triggers Facebook security checks.
- Built on `messagix` from [mautrix-meta](https://github.com/mautrix/meta) (AGPL-3.0). Fine for
  internal use; distributing the binary or running it as a service brings AGPL obligations.
  When Meta changes the protocol, update it with
  `go get go.mau.fi/mautrix-meta@main && go mod tidy && go build -o mxexport .`
