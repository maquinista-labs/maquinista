// Server-side fetch helpers for Next.js Server Components.
//
// Server Components read through the same router API the browser uses,
// forwarding the operator session cookie. No direct database access and no
// database credential live in this slice.

import { cookies } from "next/headers";

import { routerBaseUrl } from "@/lib/router-proxy";

/** Router cannot reach the engine (502/503/504) or the fetch itself failed. */
export {
  UpstreamUnavailableError,
  isUpstreamUnavailableMessage,
} from "@/lib/upstream-error";

import {
  UpstreamUnavailableError as UpstreamUnavailableErrorClass,
} from "@/lib/upstream-error";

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
  try {
    return await fetch(url, {
      ...init,
      headers,
      cache: "no-store",
    });
  } catch (err) {
    const msg = err instanceof Error ? err.message : String(err);
    throw new UpstreamUnavailableErrorClass(
      `GET ${path} upstream unavailable: ${msg}`,
    );
  }
}

export async function serverGetJSON<T>(path: string): Promise<T> {
  const res = await serverFetch(path);
  if (!res.ok) {
    const body = await res.text().catch(() => "");
    const message = `GET ${path} ${res.status}${body ? `: ${body.slice(0, 200)}` : ""}`;
    if (res.status === 502 || res.status === 503 || res.status === 504) {
      throw new UpstreamUnavailableErrorClass(message);
    }
    throw new Error(message);
  }
  return (await res.json()) as T;
}
