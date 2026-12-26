"use client";

import { LogOut, Settings, UserRound } from "lucide-react";
import { useRouter } from "next/navigation";
import { useEffect, useState } from "react";

import { Button } from "@/components/ui/button";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuLabel,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import {
  fetchDashboardSession,
  logoutDashboardSession,
  type DashboardSession,
} from "@/lib/account";

export type AccountMenuMode = "none" | "password" | "telegram";

// Account chip + menu in the sticky header. It only exists when the
// dashboard is actually gated: `none` deployments keep the old header, so
// there is no dead control to explain.
export function AccountMenu({ mode }: { mode: AccountMenuMode }) {
  const router = useRouter();
  const [session, setSession] = useState<DashboardSession | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<string | null>(null);

  useEffect(() => {
    if (mode === "none") return;
    let cancelled = false;
    void fetchDashboardSession().then((next) => {
      if (!cancelled) setSession(next);
    });
    return () => {
      cancelled = true;
    };
  }, [mode]);

  if (mode === "none") return null;

  const label = session?.username ?? "Account";

  async function logout() {
    if (busy) return;
    setBusy(true);
    setError(null);
    try {
      await logoutDashboardSession();
      router.replace("/auth");
      router.refresh();
    } catch (err) {
      setError(err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
    }
  }

  function openSettings() {
    router.push("/settings");
  }

  return (
    <DropdownMenu data-testid="account-menu">
      <DropdownMenuTrigger asChild>
        <Button
          variant="ghost"
          size="sm"
          data-testid="account-menu-trigger"
          aria-label={`Account menu for ${label}`}
          className="h-11 max-w-[11rem] gap-1.5 px-2"
        >
          <UserRound className="h-4 w-4" aria-hidden />
          <span className="truncate">{label}</span>
        </Button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align="end" className="min-w-48">
        <DropdownMenuLabel data-testid="account-identity">
          Signed in as{" "}
          <span className="font-medium text-foreground">{label}</span>
        </DropdownMenuLabel>
        <DropdownMenuSeparator />
        <DropdownMenuItem
          data-testid="account-settings"
          className="min-h-11"
          onSelect={openSettings}
          disabled={busy}
        >
          <Settings className="h-4 w-4" aria-hidden />
          Settings
        </DropdownMenuItem>
        <DropdownMenuItem
          data-testid="account-logout"
          variant="destructive"
          className="min-h-11"
          onSelect={(event) => {
            // Keep the menu open while the request is in flight so a failed
            // logout surfaces its error in place instead of closing silently.
            event.preventDefault();
            void logout();
          }}
          disabled={busy}
        >
          <LogOut className="h-4 w-4" aria-hidden />
          {busy ? "Logging out…" : "Log out"}
        </DropdownMenuItem>
        {error && (
          <p
            data-testid="account-logout-error"
            role="alert"
            className="px-1.5 pb-1 text-xs text-destructive"
          >
            {error}
          </p>
        )}
      </DropdownMenuContent>
    </DropdownMenu>
  );
}
