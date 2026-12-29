# soju-enhanced

`soju-enhanced` is a fork of [soju] adding a modular `ext/` extension hook layer
and native support for custom IRCv3 capabilities without cluttering upstream
files.

[soju] is a user-friendly IRC bouncer. soju connects to upstream IRC servers on
behalf of the user to provide extra functionality. soju supports many features
such as multiple users, numerous [IRCv3] extensions, chat history playback and
detached channels. It is well-suited for both small and large deployments.

## Extensions

Custom protocol extensions live as self-contained Go packages under [`ext/`](ext/README.md),
wired into core `soju` through thin generic hooks in [`ext.go`](ext.go) and [`ext/ext.go`](ext/ext.go):

- **`ext/seedpool` (`seedpool/enhanced`)**:
  - Automatically negotiates `seedpool/enhanced` with upstream servers and exposes it as a passthrough capability to downstream clients (or sends `CAP DEL` when an upstream doesn't support it).
  - Caches per-channel `SPGROUPS` and `SPJOIN` group state across `NICK`, `PART`, `KICK`, `QUIT`, and `CASEMAPPING` updates.
  - Replays synthesized `SPGROUPS` right after `RPL_ENDOFNAMES` when enhanced clients attach, reconnect, or issue `NAMES`.
  - Filters live `SPGROUPS` and `SPJOIN` broadcasts to attached downstream clients with `seedpool/enhanced` enabled.

See [ext/README.md](ext/README.md) for how to add new extensions.

## Features

- **Parameterized `cap=value` forwarding**:
  - Preserves upstream IRCv3 capability values (`cap=value`) when advertising passthrough and `ext/` capabilities to CAP 302 downstream clients via `CAP LS`, `CAP NEW`, and `CAP DEL`.
  - Extensions can optionally implement `ext.CapValueHandler` to transform or filter capability values per upstream.
- **IRCv3 `draft/multiline`**:
  - Negotiates `draft/multiline` (with `max-bytes`/`max-lines` values) with upstream servers and advertises it to downstream clients when supported.
  - Handles incoming and outgoing `BATCH +ref draft/multiline` batches for `PRIVMSG` and `NOTICE`, including `draft/multiline-concat`, blank lines, `echo-message`, `labeled-response`, and `FAIL BATCH MULTILINE_*` validation errors.
  - Automatically splits multiline messages into individual non-blank lines (with `msgid` on the first line only) for downstream clients that did not negotiate `draft/multiline`.
  - Persists and replays multiline messages cleanly across `db`, `memory`, and `fs` message stores, including `CHATHISTORY`, `SEARCH`, and legacy backlog replay.
- **IRCv3 `draft/metadata-2`**:
  - Subscribes to `avatar`, `display-name`, `pronouns`, `status`, `bot`, `homepage` and `color` on upstream servers that support metadata, and relays them to downstream clients that subscribe.
  - Keeps the current values for users and channels in view, and sends them when a client subscribes or a channel is attached.
  - Forwards `SET`, `CLEAR` (own user) and `GET` of anything not cached to the upstream server. `soju.im/*` keys stay local.
- **`downstream-hostmask` (`soju.conf`)**:
  - Maps downstream client IPs, CIDRs, or a `default` fallback for unmatched visitors to custom IRC hostmasks (longest-prefix match, IPv4-mapped IPv6 unmapping, reloadable via `SIGHUP`) while preserving real client IPs in server logs and `accept-proxy-ip` checks.

## Docker

Multi-arch images (`linux/amd64`, `linux/arm64`) are published to GHCR as a
drop-in replacement for `codeberg.org/emersion/soju:latest`:

    docker pull ghcr.io/fhori/soju-enhanced:latest

Available tags: `:latest`, `:edge`, `:sha-<short>`, and `v*` release tags.

## Usage

* [Getting started]
* [Man page]
* [User-contributed resources]

## Building and installing

Dependencies:

- Go
- BSD or GNU make
- a C89 compiler (optional, for SQLite)
- scdoc (optional, for man pages)

For end users, a `Makefile` is provided:

    make
    sudo make install

For development, you can use `go run ./cmd/soju` as usual. See the
[development setup] page.

To link with the system libsqlite3, set `GOFLAGS="-tags=libsqlite3"`. To disable
SQLite support, set `GOFLAGS="-tags=nosqlite"`. To use an alternative SQLite
library that does not require CGO, set `GOFLAGS="-tags=moderncsqlite"`. To
build with PAM authentication support, set `GOFLAGS="-tags=pam"`.

## Contributing

Upstream `soju`: send patches on [Codeberg] and report bugs on the [issue tracker],
or discuss in [#soju on Libera Chat][IRC channel].

## License

AGPLv3, see LICENSE.

Copyright (C) 2020 The soju Contributors

[soju]: https://soju.im
[Getting started]: doc/getting-started.md
[Man page]: https://soju.im/doc/soju.1.html
[User-contributed resources]: contrib/README.md
[development setup]: doc/dev-setup.md
[Codeberg]: https://codeberg.org/emersion/soju
[issue tracker]: https://codeberg.org/emersion/soju/issues
[IRC channel]: ircs://irc.libera.chat/#soju
[IRCv3]: https://ircv3.net/
