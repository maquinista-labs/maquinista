"use client";

import { useEffect } from "react";

// Registers the installability service worker once per tab. Progressive on
// purpose: a failed registration (unsupported browser, blocked context)
// is a silent no-op — the dashboard is fully functional without it.
export function PwaRegister() {
  useEffect(() => {
    if (!("serviceWorker" in navigator)) return;
    navigator.serviceWorker.register("/sw.js", { scope: "/" }).catch(() => {});
  }, []);

  return null;
}
