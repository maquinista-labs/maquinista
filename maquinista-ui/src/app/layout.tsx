import type { Metadata, Viewport } from "next";
import { Inter, JetBrains_Mono } from "next/font/google";
import { DashQueryClientProvider } from "@/lib/query-client";
import { ThemeProvider } from "@/components/theme-provider";
import { PwaRegister } from "@/components/pwa-register";
import { Toaster } from "@/components/ui/sonner";
import { DEFAULT_THEME, THEME_COLORS } from "@/lib/design-tokens";
import "./globals.css";

const inter = Inter({
  variable: "--font-inter",
  subsets: ["latin"],
});

const jetbrainsMono = JetBrains_Mono({
  variable: "--font-jetbrains-mono",
  subsets: ["latin"],
});

export const metadata: Metadata = {
  title: "maquinista",
  description: "Maquinista agent-fleet dashboard",
  // PWA install surface (brisar recipe): manifest + icons + iOS web-app meta.
  manifest: "/manifest.webmanifest",
  appleWebApp: {
    capable: true,
    title: "maquinista",
    statusBarStyle: "black",
  },
  icons: {
    icon: [
      { url: "/icon-192.png", sizes: "192x192", type: "image/png" },
      { url: "/icon-512.png", sizes: "512x512", type: "image/png" },
    ],
    apple: [{ url: "/apple-touch-icon.png", sizes: "180x180", type: "image/png" }],
  },
};

// viewport-fit=cover so the bottom nav can reach the notched edge.
// Zoom is deliberately unrestricted (WCAG 2.2 reflow/resize); mobile form
// controls use >=16px text so iOS focus-zoom does not fire.
// Theme colours come from the token source of truth (src/lib/design-tokens.ts)
// so the browser chrome and the PWA splash cannot drift from tokens.css. The
// canvas is dark-first, and viewport metadata is server-rendered before a ranged
// theme is known, so chrome is pinned to the owned dark default (matching the
// PWA manifest) instead of the OS preference.
export const viewport: Viewport = {
  width: "device-width",
  initialScale: 1,
  viewportFit: "cover",
  themeColor: THEME_COLORS.dark.theme,
};

export default function RootLayout({
  children,
}: Readonly<{
  children: React.ReactNode;
}>) {
  return (
    <html
      lang="en"
      suppressHydrationWarning
      className={`${inter.variable} ${jetbrainsMono.variable} h-full antialiased`}
    >
      <body className="h-full flex flex-col bg-background text-foreground">
        <ThemeProvider
          attribute="class"
          defaultTheme={DEFAULT_THEME}
          enableSystem
          disableTransitionOnChange
        >
          <DashQueryClientProvider>
            {children}
            <Toaster position="top-center" richColors />
            <PwaRegister />
          </DashQueryClientProvider>
        </ThemeProvider>
      </body>
    </html>
  );
}
