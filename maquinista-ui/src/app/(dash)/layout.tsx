import { BottomNav } from "@/components/dash/bottom-nav";
import { DashHeader } from "@/components/dash/header";

// The (dash) route group wraps every operator-facing page with the
// sticky header + bottom nav. Non-dashboard surfaces (e.g. Phase 6
// /auth) live outside this group so they get a clean chromeless
// layout.

// Per-route title resolution is via a simple prop; Phase 3 can
// replace this with dynamic titles once agent detail lands.
export default function DashLayout({
  children,
}: {
  children: React.ReactNode;
}) {
  return (
    <div className="flex h-full flex-col">
      <a
        href="#dash-main"
        data-testid="skip-to-content"
        className="sr-only focus:not-sr-only focus:absolute focus:left-2 focus:top-2 focus:z-50 focus:rounded-md focus:bg-background focus:px-3 focus:py-2 focus:text-sm focus:font-medium focus:ring-2 focus:ring-ring"
      >
        Skip to content
      </a>
      <DashHeader title="maquinista" />
      <main
        id="dash-main"
        data-testid="dash-main"
        tabIndex={-1}
        className="flex-1 overflow-y-auto overscroll-contain outline-none"
      >
        {children}
      </main>
      <BottomNav />
    </div>
  );
}
