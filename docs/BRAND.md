# Brand Guide

The Concord mark is a gold "C" whose upper stroke sweeps forward like a paper plane: one core, sending everywhere. This page fixes how it is used in the documentation, the console, webmail, and the PWA.

## Logo files

| File | Use |
| :--- | :--- |
| [`assets/brand/concord-wordmark-dark.png`](../assets/brand/concord-wordmark-dark.png) | Mark + "Concord" wordmark on black. README header, slides, the console sign-in page |
| [`assets/brand/concord-icon-dark.png`](../assets/brand/concord-icon-dark.png) | Mark on black. Social avatars, app tiles |
| [`assets/brand/concord-icon-light.png`](../assets/brand/concord-icon-light.png) | Mark on white. Light documents, print |
| [`assets/brand/concord-icon-transparent.png`](../assets/brand/concord-icon-transparent.png) | Mark only, transparent background, tightly cropped. Favicons and anywhere the background is already set |

The `.webp` files beside them are the originals; the PNGs are derived from them. A vector (SVG) master does not exist yet: when one is made, add `concord-icon.svg` and use it for the favicon too.

## Colours

The mark uses a two-stop gradient from bottom-left to top-right. Text and backgrounds use black and white only.

| Token | Hex | Use |
| :--- | :--- | :--- |
| `brand-amber` | `#F59E0B` | Gradient start (bottom-left); primary accent, focus rings, primary buttons |
| `brand-yellow` | `#FDE047` | Gradient end (top-right); highlights, hover states on dark surfaces |
| `brand-black` | `#000000` | Backgrounds behind the mark, PWA `theme_color` and `background_color` |
| `brand-white` | `#FFFFFF` | Wordmark text on black; light-theme surfaces |

```css
:root {
  --brand-amber: #f59e0b;
  --brand-yellow: #fde047;
  --brand-black: #000000;
  --brand-white: #ffffff;
  --brand-gradient: linear-gradient(45deg, var(--brand-amber), var(--brand-yellow));
}
```

These are Tailwind's `amber-500` and `yellow-300`, so the web app can use the stock palette.

**Contrast:** amber and yellow on black pass WCAG AA for text and UI. On white they do **not** pass for text; on light surfaces use black text and keep gold for icons, borders, and large decorative areas only.

## App icons, favicon & PWA

Generated from the mark into [`assets/icons/`](../assets/icons/). When the web app is created, copy this folder to `web/public/icons/` and the favicon files to `web/public/`.

| File | Size | Purpose |
| :--- | :--- | :--- |
| `favicon.ico` | 16–256 px (multi-size) | Browser tab, legacy |
| `favicon-16x16.png`, `favicon-32x32.png` | 16, 32 | Browser tab |
| `apple-touch-icon.png` | 180 | iOS home screen |
| `icon-192.png`, `icon-512.png` | 192, 512 | PWA `purpose: any` |
| `icon-maskable-192.png`, `icon-maskable-512.png` | 192, 512 | PWA `purpose: maskable` (mark inside the 80% safe zone) |
| `og-icon-1200.png` | 1200 | Social preview card |
| `site.webmanifest` | — | PWA manifest (name, colours, icons) |

```html
<link rel="icon" href="/favicon.ico" sizes="any">
<link rel="icon" type="image/png" sizes="32x32" href="/icons/favicon-32x32.png">
<link rel="icon" type="image/png" sizes="16x16" href="/icons/favicon-16x16.png">
<link rel="apple-touch-icon" href="/icons/apple-touch-icon.png">
<link rel="manifest" href="/icons/site.webmanifest">
<meta name="theme-color" content="#000000">
```

## Usage rules

- Keep clear space around the mark of at least the width of the gap between its two strokes.
- Do not recolour, rotate, stretch, outline, or add effects to the mark. Do not place it on busy photos or on mid-tone backgrounds where the gold loses contrast.
- Minimum size: 16 px for the mark alone, 120 px wide for the wordmark.
- Write the name as **Concord**: capital C, no all-caps, no stylized spelling in running text.
