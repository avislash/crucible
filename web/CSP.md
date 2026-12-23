# Content Security Policy for the hub-served UI

When `crucible server api` serves the built UI (M4), it should send this header
on every HTML response:

```http
Content-Security-Policy: default-src 'self'; connect-src 'self'; img-src 'self' data:; style-src 'self'; script-src 'self'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'
```

Notes on each directive:

- `default-src 'self'` covers fonts, workers and anything not listed.
- `connect-src 'self'` allows the same-origin WebSocket (`/v1/...`) and HTTP
  calls; no third-party origins are used.
- `img-src 'self' data:` allows the favicon and any inline SVG data images.
- `style-src 'self'` allows the built CSS files and blocks inline `<style>`
  blocks and `style` attributes.
- `script-src 'self'` allows the built module script and blocks inline scripts
  and `eval`.
- `frame-ancestors 'none'` prevents framing.
- `base-uri 'none'` prevents `<base>` from changing relative URLs.
- `form-action 'self'` keeps forms (sign-in, pairing rename) on the hub origin.

## Inline styles

`dist/index.html` contains only a `<script type="module" src="/assets/...">`
and a `<link rel="stylesheet">`; it has no inline `<style>` block, no `style`
attribute and no inline script. The CSP above therefore needs no
`'unsafe-inline'` for the built entry document.

The React app does set dynamic `style` props in these files:

- `src/components/MeterBar.tsx` and `src/hardware/HardwareMeter.tsx` (bar width
  and colour)
- `src/components/StatusDot.tsx` (dot colour and size)
- `src/inspector/InspectorDetail.tsx` (node colour ring)
- `src/layout/DesktopShell.tsx` and `src/layout/NodePicker.tsx` (legend ring
  colour)
- `src/map/LiveMap.tsx` (node positions, pulse paths, ring colours, opacity)
- `src/phone/PhoneHome.tsx` and `src/phone/PhoneMachines.tsx` (dots, meter
  widths, colours)

React applies these through the CSSOM (`element.style.setProperty`), not by
emitting a `style` attribute into the document, so `style-src 'self'` does not
block them in the current client-rendered build. If the UI is ever
server-rendered, those props become inline `style` attributes and would need
`'unsafe-inline'` (or hashes). To avoid that:

1. Move finite values to classes or data attributes: status colours, meter
   widths (for example `data-level="42"` with CSS `width: calc(...)`), and
   selected/busy/error states.
2. Keep only continuous geometry (map `left`/`top`, `offset-path`, ring dash
   lengths) as CSS custom properties set with
   `element.style.setProperty('--x', value)` from a ref, or as SVG attributes
   (`cx`, `cy`, `stroke-dasharray`), which CSP does not restrict.
3. For the map, compute positions and pulse paths in `layout.ts` and expose
   them as CSS variables on the map canvas; individual nodes then use
   `var(--node-x)` in a stylesheet.

A test (`src/csp.test.ts`) checks the built `dist/index.html` for inline
scripts and style attributes, and checks that this file contains the header
above.
