# Static assets

`htmx.js` is htmx **2.0.10**, vendored from `unpkg.com/htmx.org@2.0.10/dist/htmx.min.js`.

`DESIGN.md` targets htmx v4. At the time of writing v4 exists only as
`4.0.0-beta6` on the `next` npm tag, with 2.0.10 as the latest stable — so the
example ships the stable release, and the framework reads the headers htmx
actually sends rather than the `HX-Request-Type` the design assumes. See the
note above `headerRequestType` in `local/web/web.go`.

Nothing in the templates depends on which of the two is loaded: every `hx-`
attribute is spelled out rather than inherited, which is v4's default behaviour
and works identically under v2.
