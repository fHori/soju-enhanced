# soju-enhanced extensions

Self-contained bouncer extensions live under `ext/<name>/`, keeping upstream
`soju` files untouched beyond the generic hook surface in `ext.go`.

## Adding an extension

1. Create `ext/<name>/<name>.go` in package `<name>`:
   - Import `"codeberg.org/emersion/soju/ext"`.
   - Register your extension in `init()` via `ext.Register(...)`.
   - Implement `ext.Extension` (`Name()` and `Caps()`), plus any optional hook
     interfaces you need (`ext.UpstreamHandler`, `ext.DownstreamHandler`,
     `ext.ChannelNamesHandler`, `ext.ChannelMemberHandler`,
     `ext.CapValueHandler`).
   - Store per-channel extension state on `ext.Channel` with `GetState`/`SetState`.
2. Add a blank import in the root `ext.go`:
   ```go
   _ "codeberg.org/emersion/soju/ext/<name>"
   ```

Caps returned by `Caps()` are automatically added to `permanentUpstreamCaps`
and `passthroughDownstreamCaps` at startup (colliding with core
`permanentDownstreamCaps` will panic). Upstream `cap=value` parameters are
forwarded verbatim to CAP 302 downstream clients by default; implement
`ext.CapValueHandler` to customize or filter the advertised value.
