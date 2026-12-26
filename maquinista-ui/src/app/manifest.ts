import type { MetadataRoute } from "next";

import { THEME_COLORS } from "@/lib/design-tokens";

// PWA manifest — mirrors the brisar frontend recipe (public/manifest.webmanifest
// there; Next's typed route convention here). This is what makes the browser
// offer "Install app" on the phone: name, icon set (any + maskable),
// standalone display and same-origin start_url.
//
// Colors come from the shared token source (src/lib/design-tokens.ts), which
// mirrors tokens.css. The dark background is the owned default, so the
// standalone splash matches the app instead of flashing white.
export default function manifest(): MetadataRoute.Manifest {
  return {
    id: "/",
    name: "maquinista",
    short_name: "maquinista",
    description: "Maquinista agent-fleet dashboard",
    lang: "en",
    start_url: "/",
    scope: "/",
    display: "standalone",
    background_color: THEME_COLORS.dark.background,
    theme_color: THEME_COLORS.dark.theme,
    icons: [
      { src: "/icon-192.png", sizes: "192x192", type: "image/png", purpose: "any" },
      { src: "/icon-512.png", sizes: "512x512", type: "image/png", purpose: "any" },
      {
        src: "/icon-maskable-192.png",
        sizes: "192x192",
        type: "image/png",
        purpose: "maskable",
      },
      {
        src: "/icon-maskable-512.png",
        sizes: "512x512",
        type: "image/png",
        purpose: "maskable",
      },
    ],
  };
}
