/**
 * Theme colors shared by the document shell and the PWA manifest (MAQ-453).
 *
 * CSS owns the full token set in `src/app/tokens.css`. These are the handful of
 * concrete colours needed outside CSS, kept here so `layout.tsx` and
 * `manifest.ts` cannot drift from the token artifact. `tests/unit/design-tokens`
 * asserts the values match `tokens.css`.
 */
export const THEME_COLORS = {
  light: {
    background: "#f7f9fb",
    theme: "#f7f9fb",
  },
  dark: {
    background: "#0b1117",
    theme: "#0b1117",
  },
} as const;

export const DEFAULT_THEME = "dark" as const;
