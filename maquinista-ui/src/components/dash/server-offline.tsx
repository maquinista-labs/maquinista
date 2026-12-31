"use client";

// Graceful failure for dashboard data loads. When the router cannot reach the
// engine ("upstream unavailable" 502/503/504, connect failures) pages used to
// print the raw JSON error. This notice renders a plain-language offline panel
// that retries itself via router.refresh() with a backoff, so the page
// recovers on its own once the engine is back. Any other error keeps the
// destructive banner.

import { RefreshCw } from "lucide-react";
import { useRouter } from "next/navigation";
import { useEffect, useRef, useState } from "react";

import { isUpstreamUnavailableMessage } from "@/lib/upstream-error";

import { Button } from "@/components/ui/button";

const BACKOFF_SECONDS = [5, 10, 20, 40, 60];

// Module-scoped so the backoff survives router.refresh() remounts: each mount
// of ServerOffline is one failed SSR attempt against a still-down engine.
let failedAttempts = 0;
let lastFailureAt = 0;

function nextBackoffSeconds(now: number): number {
  if (now - lastFailureAt > 120_000) failedAttempts = 0; // stale streak
  const idx = Math.min(failedAttempts, BACKOFF_SECONDS.length - 1);
  return BACKOFF_SECONDS[idx] ?? 60;
}

export function FetchErrorNotice({
  detail,
  testId,
}: {
  detail: string;
  testId: string;
}) {
  if (!isUpstreamUnavailableMessage(detail)) {
    return (
      <p
        data-testid={testId}
        className="rounded border border-destructive/60 bg-destructive/10 p-3 text-sm text-destructive"
      >
        {detail}
      </p>
    );
  }
  return <ServerOffline detail={detail} testId={testId} />;
}

export function ServerOffline({
  detail,
  testId = "server-offline",
}: {
  detail: string;
  testId?: string;
}) {
  const router = useRouter();
  const [delay] = useState(() => nextBackoffSeconds(Date.now()));
  const [secondsLeft, setSecondsLeft] = useState(delay);
  const [retrying, setRetrying] = useState(false);
  const deadlineRef = useRef(0);
  const firedRef = useRef(false);

  useEffect(() => {
    failedAttempts += 1;
    lastFailureAt = Date.now();
  }, []);

  useEffect(() => {
    deadlineRef.current = Date.now() + delay * 1000;
    const tick = setInterval(() => {
      if (document.visibilityState !== "visible") {
        deadlineRef.current += 1000; // hold the countdown in a hidden tab
        return;
      }
      const left = Math.max(
        0,
        Math.round((deadlineRef.current - Date.now()) / 1000),
      );
      setSecondsLeft(left);
      if (left === 0 && !firedRef.current) {
        firedRef.current = true;
        setRetrying(true);
        router.refresh();
      }
    }, 1000);
    return () => clearInterval(tick);
  }, [router, delay]);

  const retryNow = () => {
    if (firedRef.current) return;
    firedRef.current = true;
    setRetrying(true);
    setSecondsLeft(0);
    router.refresh();
  };

  return (
    <div
      data-testid={testId}
      className="rounded-lg border border-border bg-card p-4"
    >
      <p className="sr-only" role="status">
        The maquinista engine is unreachable. This page retries automatically
        until it comes back.
      </p>
      <div className="flex items-start gap-3">
        <RefreshCw
          aria-hidden="true"
          className="mt-0.5 h-5 w-5 shrink-0 text-status-warning"
        />
        <div className="min-w-0 flex-1">
          <p className="text-sm font-medium text-foreground">
            Can&apos;t reach the engine
          </p>
          <p className="mt-1 text-sm text-muted-foreground">
            The maquinista engine is not responding, so this page has no data
            right now. It may be restarting or offline.
          </p>
          <div className="mt-3 flex items-center gap-3">
            <Button
              type="button"
              variant="outline"
              size="sm"
              disabled={retrying}
              onClick={retryNow}
              data-testid="retry-now"
              className="min-h-11 px-4 sm:min-h-7 sm:px-2.5"
            >
              Retry now
            </Button>
            <span
              aria-hidden="true"
              data-testid="retry-countdown"
              className="text-xs text-muted-foreground"
            >
              {retrying
                ? "Retrying..."
                : `Retrying automatically in ${secondsLeft}s`}
            </span>
          </div>
          <details className="mt-3">
            <summary className="cursor-pointer text-xs text-muted-foreground">
              Technical details
            </summary>
            <pre className="mt-2 max-h-40 overflow-auto rounded bg-muted p-2 font-mono text-micro text-muted-foreground whitespace-pre-wrap break-words">
              {detail}
            </pre>
          </details>
        </div>
      </div>
    </div>
  );
}
