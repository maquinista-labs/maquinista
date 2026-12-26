// Operator session helpers for the dashboard shell.
//
// The router owns the signed session cookie. The UI only asks it who the
// cookie belongs to (`/api/auth/session`) and asks it to drop the cookie on
// logout (`/api/auth/logout`). No session state lives in this slice.

export type DashboardSession = {
  username: string;
  /** RFC 3339 expiry minted into the signed cookie, when the router reports it. */
  expires_at: string | null;
};

export async function fetchDashboardSession(): Promise<DashboardSession | null> {
  try {
    const res = await fetch("/api/auth/session", { cache: "no-store" });
    if (!res.ok) return null;
    const body = (await res.json()) as {
      username?: string;
      expires_at?: string;
    };
    if (typeof body.username !== "string" || body.username === "") return null;
    return {
      username: body.username,
      expires_at:
        typeof body.expires_at === "string" ? body.expires_at : null,
    };
  } catch {
    return null;
  }
}

export async function logoutDashboardSession(): Promise<void> {
  const res = await fetch("/api/auth/logout", {
    method: "POST",
    cache: "no-store",
  });
  if (!res.ok) {
    const body = (await res.json().catch(() => ({}))) as { error?: string };
    throw new Error(body.error ?? `HTTP ${res.status}`);
  }
}
