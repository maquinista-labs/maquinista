import { Badge } from "@/components/ui/badge";
import { cn } from "@/lib/utils";
import type { VmInfo, VmInstanceState } from "@/lib/types";

// BackendBadge — the execution-substrate chip (MAQ-58). Every agent
// row carries one: `vm` (firecracker microVM, highlighted) or `tmux`
// (shared-host window, deliberately quiet). VM rows additionally show
// the instance state derived from the sandbox store when it knows it.
//
// stateClass: running green, adopted amber (VM up, row parked — the
// reconcile promotion window), hibernated blue, stopped gray, absent
// outline (nothing on disk — never booted here, or store cleaned).

export function vmStateLabel(state: VmInstanceState): string {
  switch (state) {
    case "running":
      return "running";
    case "adopted":
      return "adopted";
    case "hibernated":
      return "hibernated";
    case "stopped":
      return "stopped";
    case "absent":
      return "no instance";
  }
}

export function vmStateClass(state: VmInstanceState): string {
  switch (state) {
    case "running":
      return "border-emerald-500/40 bg-emerald-500/10 text-emerald-600 dark:text-emerald-400";
    case "adopted":
      return "border-amber-500/40 bg-amber-500/10 text-amber-600 dark:text-amber-400";
    case "hibernated":
      return "border-sky-500/40 bg-sky-500/10 text-sky-600 dark:text-sky-400";
    case "stopped":
      return "border-zinc-500/40 bg-zinc-500/10 text-zinc-600 dark:text-zinc-400";
    case "absent":
      return "";
  }
}

export function BackendBadge({
  runner,
  vm,
  size = "sm",
}: {
  runner: string;
  vm?: VmInfo | null;
  /** sm = list card, lg = detail header */
  size?: "sm" | "lg";
}) {
  const isVm = runner === "vm";
  return (
    <span className="inline-flex items-center gap-1">
      <Badge
        data-testid="agent-backend-badge"
        data-backend={isVm ? "vm" : "tmux"}
        variant={isVm ? "default" : "outline"}
        className={cn(
          size === "lg" ? "h-6 px-2.5 text-[13px]" : "",
          isVm &&
            "bg-purple-600/90 text-white dark:bg-purple-500/90",
        )}
      >
        {isVm ? "vm" : "tmux"}
      </Badge>
      {isVm && vm && (
        <Badge
          data-testid="agent-vm-state"
          data-vm-state={vm.state}
          variant="outline"
          className={cn(vmStateClass(vm.state))}
        >
          {vmStateLabel(vm.state)}
        </Badge>
      )}
    </span>
  );
}
