import type { MetadataRoute } from "next";

// PWA manifest — mirrors the brisar frontend recipe (public/manifest.webmanifest
// there; Next's typed route convention here). This is what makes the browser
// offer "Install app" on the phone: name, icon set (any + maskable),
// standalone display and same-origin start_url.
//
// Colors match the app's dark background (oklch(0.145 0 0) == #0a0a0a) so the
// standalone splash does not flash white on dark devices.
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
    background_color: "#0a0a0a",
    theme_color: "#0a0a0a",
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
