package docsite

// stylesheetPath is where the shared stylesheet is written.
const stylesheetPath = "assets/site.css"

// stylesheet follows docs/BRAND.md: black and white surfaces, amber for
// accents and focus. Gold is never used for body text on white (it fails
// contrast), so light-theme links are a dark amber and gold only decorates.
const stylesheet = `:root {
  color-scheme: light dark;
  --brand-amber: #f59e0b;
  --brand-yellow: #fde047;
  --background: #ffffff;
  --surface: #f5f5f4;
  --text: #111111;
  --muted: #4b4b4b;
  --border: #d6d3d1;
  --link: #92400e;
  --code-background: #f5f5f4;
}
@media (prefers-color-scheme: dark) {
  :root {
    --background: #000000;
    --surface: #141414;
    --text: #f5f5f5;
    --muted: #b8b8b8;
    --border: #3a3a3a;
    --link: #fde047;
    --code-background: #1c1c1c;
  }
}
* { box-sizing: border-box; }
html { font-size: 100%; }
body {
  margin: 0;
  background: var(--background);
  color: var(--text);
  font: 1rem/1.6 system-ui, -apple-system, "Segoe UI", Roboto, sans-serif;
}
a { color: var(--link); text-underline-offset: 0.15em; }
a:focus-visible, summary:focus-visible, .skip-link:focus {
  outline: 3px solid var(--brand-amber);
  outline-offset: 2px;
}
.skip-link {
  position: absolute;
  left: -999px;
  top: 0;
  background: var(--background);
  padding: 0.5rem 1rem;
}
.skip-link:focus { left: 0; z-index: 10; }
.site-header {
  background: #000000;
  color: #ffffff;
  border-bottom: 4px solid var(--brand-amber);
}
.site-header nav {
  display: flex;
  flex-wrap: wrap;
  gap: 0.25rem 1.25rem;
  align-items: center;
  max-width: 72rem;
  margin: 0 auto;
  padding: 0.75rem 1rem;
}
.site-header a { color: #ffffff; }
.site-header a[aria-current="page"] { color: var(--brand-yellow); font-weight: 600; }
.site-header .brand { font-weight: 700; text-decoration: none; margin-right: 1rem; }
main { max-width: 72rem; margin: 0 auto; padding: 1.5rem 1rem 3rem; }
.site-footer {
  max-width: 72rem;
  margin: 0 auto;
  padding: 1rem;
  color: var(--muted);
  border-top: 1px solid var(--border);
  font-size: 0.875rem;
}
h1, h2, h3, h4 { line-height: 1.25; }
h2 { margin-top: 2.5rem; border-bottom: 1px solid var(--border); padding-bottom: 0.25rem; }
code, pre { font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace; font-size: 0.9em; }
code { background: var(--code-background); padding: 0.1em 0.3em; border-radius: 3px; }
pre {
  background: var(--code-background);
  border: 1px solid var(--border);
  padding: 0.75rem 1rem;
  overflow-x: auto;
}
pre code { background: none; padding: 0; }
.table-scroll { overflow-x: auto; margin: 1rem 0; }
table { border-collapse: collapse; width: 100%; }
caption { text-align: left; font-weight: 600; padding-bottom: 0.25rem; color: var(--muted); }
th, td { border: 1px solid var(--border); padding: 0.4rem 0.6rem; text-align: left; vertical-align: top; }
th { background: var(--surface); }
.operation, .tool, .rpc-method, .message {
  border: 1px solid var(--border);
  border-left: 4px solid var(--brand-amber);
  padding: 0.5rem 1rem 1rem;
  margin: 1.5rem 0;
  background: var(--surface);
}
.operation h3, .tool h3, .rpc-method h3, .message h3 { margin-top: 0.5rem; word-break: break-word; }
.method {
  display: inline-block;
  min-width: 4.5rem;
  padding: 0.05rem 0.5rem;
  margin-right: 0.5rem;
  border: 1px solid var(--text);
  border-radius: 3px;
  font-size: 0.8em;
  text-align: center;
}
.badge { border: 1px solid var(--text); border-radius: 3px; padding: 0.05rem 0.4rem; font-size: 0.8em; }
.meta { color: var(--muted); }
.card-list { list-style: none; padding: 0; display: grid; gap: 0.75rem; grid-template-columns: repeat(auto-fill, minmax(16rem, 1fr)); }
.card-list li { border: 1px solid var(--border); padding: 0.75rem 1rem; background: var(--surface); }
details { margin: 0.75rem 0; }
summary { cursor: pointer; }
blockquote { border-left: 4px solid var(--brand-amber); margin-left: 0; padding-left: 1rem; color: var(--muted); }
@media print { .site-header, .skip-link { display: none; } }
`
