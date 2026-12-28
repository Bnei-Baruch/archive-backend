# Media in LLM clients (MCP Apps)

Research notes, 2026-12-22, for the next-steps item "Embedded media in LLM clients" and "Clip links for media"
(`docs/next-steps.md`). Nothing here is implemented yet.

## Mechanism: MCP Apps

The official MCP extension **MCP Apps** (stable spec 2026-01-26) lets a tool show HTML next to its answer:

- the server serves a `ui://...` resource with mime type `text/html;profile=mcp-app` (`resources/read`);
- the tool points to it with `_meta.ui.resourceUri`;
- the host renders the HTML in a sandboxed iframe; the view talks to the host over `postMessage`
  (tool results, display mode, open link), no separate web server;
- the view's network access is declared in `_meta.ui.csp`: `connectDomains` (fetch), `resourceDomains`
  (scripts, styles, images, fonts, media), `frameDomains` (nested iframes, blocked without it);
- the extension is optional: a tool must keep a useful text result for hosts without it (Claude Code, the API,
  most agents). Ours already have text and `url`.

## Clients

| Client | Support |
| --- | --- |
| Claude | Web, Desktop, iOS/Android (native WebView). Display modes: inline (auto height, no nested scroll), side panel (web/Desktop), fullscreen. |
| ChatGPT | Implements the MCP Apps standard and prefers `_meta.ui.resourceUri`; `openai/outputTemplate` is a compatibility alias. Modes: inline, fullscreen, pip (pip may be fullscreen on mobile). Guidelines require desktop and mobile; surfaces and plans are not listed. |
| VS Code Copilot, Goose, M365 Copilot, Cursor | Support per secondary sources, not checked. |

## Ways to show media

### 1. Embed the kmedia player (preferred)

kmedia-mdb already has an embed render:

- `?embed=1` on a unit page (`/lessons/cu/{uid}` etc.) renders only the player, no header or sidebar
  (`src/components/Layout/Layout.jsx`, `SingleMediaPage.jsx`); `embed=2` renders the playlist. The server renders
  embed requests like bot requests (`server/renderer.js`).
- The player honours `sstart` / `send` (`src/components/Player/Controls/helper.js`, `startEndFromQuery`), so a clip
  is just a link: `https://kabbalahmedia.info/{lang}/lessons/cu/{uid}?embed=1&sstart=1h2m3s&send=1h5m0s`.
  Without `embed=1` the same link is the plain-text fallback.
- kabbalahmedia.info sends `Content-Security-Policy: ... frame-ancestors *` (checked 2026-12-22), so it can be
  framed by the hosts' sandboxes; no change on the kmedia side.
- It reuses the real player: HLS, languages, quality, subtitles, chronicles.

The view would be a thin HTML page with one iframe to that URL and `frameDomains: ["https://kabbalahmedia.info"]`.

Host restrictions on nested sites:

- **Claude**: a verified directory listing shows the origin only if the listing allows it; a community listing
  and local servers are blocked; a custom connector (added by URL) only after the user allows the origin in the
  conversation, and that is available to a limited set of organizations, not in every conversation. Origins are
  https, no path, no wildcard for custom connectors. In embedded sites `window.open`, `target=_blank` and downloads
  do not work, and `Element.requestFullscreen()` fails, so the player's fullscreen button
  (`ControlBtns.jsx`) is dead: use the host's fullscreen display mode instead.
- **ChatGPT**: allowed; for directory apps third-party iframes need a justification at submission and may get
  extra review ("limited to cases where the embedded experience is essential"); the app's own domain is treated
  more leniently.

To check in a prototype: the cookie banner inside the iframe, load time of the full SPA in a mobile WebView,
`autoPlay=1` inside the sandboxes.

### 2. Own `<video>` / `<audio>` in the view (fallback)

- Put the CDN origins (`*.kab.sh`, `*.kab.info`) in `resourceDomains`; Claude's docs say it covers media.
  ChatGPT does not say whether `media-src` follows `resource_domains`: test.
- Media URLs come from `get_units` with `include_files`; a clip is `currentTime = sstart` and stop at `send`
  (or a `#t=start,end` media fragment).
- The view can detect a refused `frameDomains` (`app.getHostCapabilities()?.sandbox?.csp?.frameDomains`) and fall
  back to this player, or to a link.
- Check on the CDN: Range requests (seeking), H.264 mp4 for iOS WebView.

### PDF

Neither Claude nor OpenAI document PDFs in views. Options: a link (open-link via the host), or pdf.js in the
view (CDN in `resourceDomains` and `connectDomains`, CORS on the CDN). A link is enough; texts are read through
`read_text` anyway.

## What our server needs

- `mcp/protocol.go` handles only `tools/*` and `prompts/*`: add the `resources` capability, `resources/list`,
  `resources/read`, the UI extension in `initialize`, and `_meta.ui.resourceUri` on the media tool.
- The view HTML is small; it can live in the binary (`embed` exists from Go 1.16) or as a string constant.
- A tool such as `play_media(uid, start?, end?, language)` returning the text link and the view.
- Test order: claude.ai custom connector on staging (web, Desktop, phone), then ChatGPT Developer mode; then
  decide whether the own-player fallback is needed.

## Sources

- [MCP Apps announcement](https://blog.modelcontextprotocol.io/posts/2026-01-26-mcp-apps/),
  [spec 2026-01-26](https://github.com/modelcontextprotocol/ext-apps/blob/main/specification/2026-01-26/apps.mdx),
  [CSP and CORS](https://apps.extensions.modelcontextprotocol.io/api/documents/csp-and-cors.html)
- Claude: [embedded sites](https://claude.com/docs/connectors/building/mcp-apps/embedded-sites),
  [design guidelines](https://claude.com/docs/connectors/building/mcp-apps/design-guidelines.md),
  [display modes](https://claude.com/docs/connectors/building/mcp-apps/display-modes.md)
- ChatGPT: [UI](https://developers.openai.com/apps-sdk/build/chatgpt-ui),
  [reference](https://developers.openai.com/apps-sdk/reference),
  [plugin guidelines](https://developers.openai.com/plugins/plugin-guidelines)
- Client overview: [mcp.so](https://mcp.so/blog/mcp-apps-guide)
