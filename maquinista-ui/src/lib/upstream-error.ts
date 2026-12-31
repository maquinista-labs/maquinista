// Classification of dashboard data-load failures, shared by server and
// client slices. Must stay free of server-only imports (next/headers etc.) —
// client components import the predicate to render the offline panel.

export class UpstreamUnavailableError extends Error {
  constructor(message: string) {
    super(message);
    this.name = "UpstreamUnavailableError";
  }
}

/** True when a thrown message describes an unreachable engine, not an app error. */
export function isUpstreamUnavailableMessage(message: string): boolean {
  return (
    message.includes("upstream unavailable") ||
    /^GET \S+ 50[234](\b|:)/.test(message)
  );
}
