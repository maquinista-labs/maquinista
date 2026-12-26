// /settings — account + dashboard preferences. Deliberately small: the
// surfaces that actually own configuration are the router (operator session,
// deployment env) and the gateway (mqn_ tokens, managed from the agent CLI).
// This page reports them and offers the one client-side preference we have
// (theme), rather than inventing a parallel settings store.

import Link from "next/link";

import { ThemeToggle } from "@/components/dash/theme-toggle";
import {
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "@/components/ui/card";
import { authMode } from "@/lib/auth";
import { serverGetJSON } from "@/lib/server-api";

export const dynamic = "force-dynamic";
export const revalidate = 0;

type SessionInfo = { username?: string; expires_at?: string };

function modeLabel(mode: string): string {
  if (mode === "password") return "Operator password";
  if (mode === "telegram") return "Telegram magic link";
  return "Off (loopback deployments)";
}

function utcStamp(value: string | undefined): string {
  if (!value) return "Unknown";
  const date = new Date(value);
  if (Number.isNaN(date.getTime())) return value;
  return `${date.toISOString().replace("T", " ").slice(0, 19)} UTC`;
}

export default async function SettingsPage() {
  const mode = authMode();
  const gated = mode !== "none";

  let session: SessionInfo | null = null;
  let sessionError: string | null = null;
  if (gated) {
    try {
      session = await serverGetJSON<SessionInfo>("/api/auth/session");
    } catch (err) {
      sessionError = err instanceof Error ? err.message : String(err);
    }
  }

  return (
    <section
      data-testid="settings-page"
      className="mx-auto max-w-screen-sm px-4 py-6"
    >
      <h2 className="text-xl font-semibold">Settings</h2>
      <p className="mb-4 mt-1 text-sm text-muted-foreground">
        Account and dashboard preferences. Credentials stay in the router and
        gateway; this page never holds a secret.
      </p>

      <div className="flex flex-col gap-4">
        <Card data-testid="settings-appearance">
          <CardHeader>
            <CardTitle>Appearance</CardTitle>
            <CardDescription>
              Theme preference is stored in this browser. The cycle button
              moves through system, light, and dark.
            </CardDescription>
          </CardHeader>
          <CardContent className="flex items-center justify-between gap-3">
            <span className="text-sm font-medium">Theme</span>
            <ThemeToggle />
          </CardContent>
        </Card>

        <Card data-testid="settings-session">
          <CardHeader>
            <CardTitle>Session</CardTitle>
            <CardDescription>
              The router mints a signed cookie. It expires after 12 hours or when
              you log out.
            </CardDescription>
          </CardHeader>
          <CardContent>
            <dl className="grid grid-cols-[auto_1fr] gap-x-3 gap-y-2 text-sm">
              <dt className="text-muted-foreground">Auth mode</dt>
              <dd data-testid="settings-auth-mode" className="font-medium">
                {mode}
                <span className="ml-1 text-muted-foreground">
                  ({modeLabel(mode)})
                </span>
              </dd>
              <dt className="text-muted-foreground">Identity</dt>
              <dd data-testid="settings-identity">
                {gated ? (session?.username ?? "Not signed in") : "Not required"}
              </dd>
              <dt className="text-muted-foreground">Session expires</dt>
              <dd data-testid="settings-expiry">
                {gated ? utcStamp(session?.expires_at) : "Not applicable"}
              </dd>
            </dl>
            {sessionError && (
              <p
                data-testid="settings-session-error"
                className="mt-3 rounded border border-destructive/60 bg-destructive/10 p-2 text-xs text-destructive"
              >
                {sessionError}
              </p>
            )}
          </CardContent>
        </Card>

        <Card data-testid="settings-access">
          <CardHeader>
            <CardTitle>Access</CardTitle>
            <CardDescription>
              Gateway clients and scopes are managed by the agent CLI; there is
              no token editor in the dashboard.
            </CardDescription>
          </CardHeader>
          <CardContent className="flex flex-col gap-2 text-sm">
            <code className="rounded bg-muted px-2 py-1 text-xs">
              maquinista gateway token add|list|revoke
            </code>
            <p className="text-muted-foreground">
              Router operator credentials come from{" "}
              <code>ROUTER_OPERATORS</code>; the dashboard auth posture comes
              from <code>MAQUINISTA_DASHBOARD_AUTH</code>.
            </p>
            <Link
              href="/operator"
              className="inline-flex min-h-11 items-center text-primary underline-offset-4 hover:underline"
            >
              Open the operator queue
            </Link>
          </CardContent>
        </Card>
      </div>
    </section>
  );
}
