// Server-side fetch helpers for Next.js Server Components.
//
// Server Components read through the same router API the browser uses,
// forwarding the operator session cookie. No direct database access and no
// database credential live in this slice.

import { cookies } from "next/headers";

import { routerBaseUrl } from "@/lib/router-proxy";

export async function serverFetch(
  path: string,
  init: RequestInit = {},
): Promise<Response> {
  const url = new URL(path, `${routerBaseUrl()}/`);
  const headers = new Headers(init.headers);
  const jar = await cookies();
  const cookie = jar
    .getAll()
    .map((c) => `${c.name}=${c.value}`)
    .join("; ");
  if (cookie && !headers.has("cookie")) headers.set("cookie", cookie);
  return fetch(url, {
    ...init,
    headers,
    cache: "no-store",
  });
}

export async function serverGetJSON<T>(path: string): Promise<T> {
  const res = await serverFetch(path);
  if (!res.ok) {
    const body = await res.text().catch(() => "");
    throw new Error(
      `GET ${path} ${res.status}${body ? `: ${body.slice(0, 200)}` : ""}`,
    );
  }
  return (await res.json()) as T;
}
